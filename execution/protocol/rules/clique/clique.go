// Copyright 2017 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

// Package clique implements the BKC proof-of-authority consensus engine.
// Ported from erigon v1 (github.com/ledgerwatch/erigon) to v3 (github.com/erigontech/erigon).
// Sync-only mode: sealing and signing are not supported.
package clique

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/rand" //nolint:gosec
	"sort"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/arc/v2"
	"github.com/holiman/uint256"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/common/hexutil"
	"github.com/erigontech/erigon/db/config3"
	"github.com/erigontech/erigon/db/kv"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol"
	"github.com/erigontech/erigon/execution/protocol/misc"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/protocol/rules"
	"github.com/erigontech/erigon/execution/protocol/rules/clique/hardfork"
	"github.com/erigontech/erigon/execution/protocol/rules/clique/hardfork/basel"
	"github.com/erigontech/erigon/execution/protocol/rules/clique/hardfork/lausanne"
	"github.com/erigontech/erigon/execution/protocol/rules/clique/hardfork/london"
	"github.com/erigontech/erigon/execution/rlp"
	"github.com/erigontech/erigon/execution/state"
	"github.com/erigontech/erigon/execution/tracing"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm"
	"github.com/erigontech/erigon/execution/vm/evmtypes"
	"github.com/erigontech/erigon/rpc"

	log "github.com/erigontech/erigon/common/log/v3"
)

const (
	checkpointInterval   = 1024                   // Number of blocks after which to save the vote snapshot to the database
	epochLength          = uint64(30000)          // Default number of blocks after which to checkpoint and reset pending votes
	ExtraVanity          = 32                     // Fixed number of extra-data prefix bytes reserved for signer vanity
	ExtraSeal            = crypto.SignatureLength // Fixed number of extra-data suffix bytes reserved for signer seal
	warmupCacheSnapshots = 20

	validatorBytesLength = 40 // Validator has 20 bytes for an address and 20 for a power
	contractBytesLength  = 60 // Bytes length of 3 PoS contracts (20 each)
	totalPosContracts    = 3  // Number of PoS contracts checked when retrieving from the validator set contract

	DiffInTurn = uint64(2) // Block difficulty value for in-turn signatures
	DiffNoTurn = uint64(1) // Block difficulty value for out-of-turn signatures
)

// Clique proof-of-authority protocol constants.
var (
	NonceAuthVote = hexutil.MustDecode("0xffffffffffffffff") // Magic nonce number to vote on adding a new signer
	nonceDropVote = hexutil.MustDecode("0x0000000000000000") // Magic nonce number to vote on removing a signer.

	uncleHash = types.CalcUncleHash(nil) // Always Keccak256(RLP([])) as uncles are meaningless outside of PoW.

	diffInTurn = *uint256.NewInt(2) // Block difficulty for in-turn signatures
	diffNoTurn = *uint256.NewInt(1) // Block difficulty for out-of-turn signatures
)

// Various error messages to mark blocks invalid.
var (
	errUnknownBlock                 = errors.New("unknown block")
	errInvalidCheckpointBeneficiary = errors.New("beneficiary in checkpoint block non-zero")
	errInvalidVote                  = errors.New("vote nonce not 0x00..0 or 0xff..f")
	errInvalidCheckpointVote        = errors.New("vote nonce in checkpoint block non-zero")
	errMissingVanity                = errors.New("extra-data 32 byte vanity prefix missing")
	errMissingSignature             = errors.New("extra-data 65 byte signature suffix missing")
	errExtraSigners                 = errors.New("non-checkpoint block contains extra signer list")
	errInvalidCheckpointSigners     = errors.New("invalid signer list on checkpoint block")
	errMismatchingCheckpointSigners = errors.New("mismatching signer list on checkpoint block")
	errMismatchingSpanValidators    = errors.New("mismatching validator list on span block")
	errInvalidMixDigest             = errors.New("non-zero mix digest")
	errInvalidUncleHash             = errors.New("non empty uncle hash")
	errInvalidDifficulty            = errors.New("invalid difficulty")
	errWrongDifficulty              = errors.New("wrong difficulty")
	errInvalidTimestamp             = errors.New("invalid timestamp")
	errInvalidVotingChain           = errors.New("invalid voting chain")
	ErrUnauthorizedSigner           = errors.New("unauthorized signer")
	ErrRecentlySigned               = errors.New("recently signed")
	errGetSnapshotFailed            = errors.New("fail to get the snapshot")

	// errCoinbaseNotSigner is returned if a Zurich PoSA header names an account
	// other than its signer as the coinbase.
	errCoinbaseNotSigner = errors.New("coinbase is not the signer")
)

// ecrecover extracts the Ethereum account address from a signed header.
func ecrecover(header *types.Header, sigcache *lru.ARCCache[common.Hash, common.Address]) (common.Address, error) {
	hash := header.Hash()
	if address, known := sigcache.Peek(hash); known {
		return address, nil
	}
	if len(header.Extra) < ExtraSeal {
		return common.Address{}, errMissingSignature
	}
	signature := header.Extra[len(header.Extra)-ExtraSeal:]

	sealHash := SealHash(header)
	pubkey, err := crypto.Ecrecover(sealHash.Bytes(), signature)
	if err != nil {
		return common.Address{}, err
	}
	var signer common.Address
	copy(signer[:], crypto.Keccak256(pubkey[1:])[12:])
	sigcache.Add(hash, signer)
	return signer, nil
}

// Clique is the BKC proof-of-authority consensus engine (sync-only mode).
type Clique struct {
	ChainConfig *chain.Config
	config      *chain.CliqueConfig // Consensus engine configuration parameters
	DB          kv.RwDB             // Database to store and retrieve snapshot checkpoints

	signatures *lru.ARCCache[common.Hash, common.Address] // Signatures of recent blocks to speed up sync
	recents    *lru.ARCCache[common.Hash, *Snapshot]      // Snapshots for recent blocks to speed up reorgs

	lock            sync.RWMutex
	exitCh          chan struct{}
	logger          log.Logger
	currentCoinbase common.Address // coinbase of the block currently being executed
	currentBlockNum uint64         // number of the block currently being executed

	// Mining fields — nil when running in sync-only mode.
	val      common.Address // validator address for block sealing
	signFn   SignerFn       // header signing callback
	signTxFn SignerTxFn     // transaction signing callback

	// Basel hardfork: cached result from Initialize so FinalizeAndAssemble can call initialSuperNode.
	baselValidatorId   uint64
	baselSuperNodeAddr common.Address

	// KIP-1559 parameters read in Initialize(B), keyed by B's hash; see kip1559.go.
	kip1559ParamsCache *lru.ARCCache[common.Hash, kip1559Read]

	FakeDiff bool // Skip difficulty verifications

	proposals map[common.Address]bool // pending governance votes
}

// New creates a Clique proof-of-authority consensus engine.
func New(cfg *chain.Config, cliqueDB kv.RwDB, logger log.Logger) *Clique {
	config := cfg.Clique

	conf := *config
	if conf.Epoch == 0 {
		conf.Epoch = epochLength
	}

	recents, _ := lru.NewARC[common.Hash, *Snapshot](128)
	signatures, _ := lru.NewARC[common.Hash, common.Address](4096)
	kip1559ParamsCache, _ := lru.NewARC[common.Hash, kip1559Read](1024)

	exitCh := make(chan struct{})

	c := &Clique{
		ChainConfig:        cfg,
		config:             &conf,
		DB:                 cliqueDB,
		recents:            recents,
		signatures:         signatures,
		kip1559ParamsCache: kip1559ParamsCache,
		exitCh:             exitCh,
		logger:             logger,
		proposals:          make(map[common.Address]bool),
	}

	// Warm the cache
	snapNum, err := lastSnapshot(cliqueDB, logger)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			logger.Error("on Clique init while getting latest snapshot", "err", err)
		}
	} else {
		snaps, err := c.snapshots(snapNum, warmupCacheSnapshots)
		if err != nil {
			logger.Error("on Clique init", "err", err)
		}
		for _, sn := range snaps {
			c.recents.Add(sn.Hash, sn.copy())
		}
	}

	return c
}

// Type returns underlying consensus engine name.
func (c *Clique) Type() chain.RulesName {
	return chain.CliqueRules
}

// Author implements rules.EngineReader, returning the Ethereum address recovered
// from the signature in the header's extra-data section.
func (c *Clique) Author(header *types.Header) (accounts.Address, error) {
	addr, err := ecrecover(header, c.signatures)
	if err != nil {
		return accounts.NilAddress, err
	}
	return accounts.InternAddress(addr), nil
}

// TxDependencies implements rules.EngineReader (no dependencies for Clique).
func (c *Clique) TxDependencies(header *types.Header) [][]int {
	return nil
}

// IsServiceTransaction implements rules.EngineReader.
// BKC system transactions (initialSuperNode, commitSpan, distributeIncoming) are sent
// from the block coinbase with gas=MaxUint64/2 and gasPrice=0. Mark them free so they
// bypass the block gas limit check.
// The rule only exists from Chaophraya onward, so it is gated on the block being
// executed and not merely on the fork being configured: geth's counterpart
// (Clique.IsSystemTransaction, reached only after Finalize's IsChaophraya guard)
// classifies nothing before the fork, and treating a pre-fork zero-gas-price
// coinbase transaction as free here would charge gas differently than geth and
// diverge the receipt root.
//
// This variant reads the block from state set by Initialize, so it is only right
// while that block is the one being executed. Callers that know the block should
// use IsServiceTransactionInBlock instead.
func (c *Clique) IsServiceTransaction(sender accounts.Address, syscall rules.SystemCall) bool {
	c.lock.RLock()
	coinbase := c.currentCoinbase
	blockNum := c.currentBlockNum
	c.lock.RUnlock()
	isService, _ := c.IsServiceTransactionInBlock(sender, accounts.InternAddress(coinbase), blockNum)
	return isService
}

// IsServiceTransactionInBlock implements rules.BlockServiceTxReader: the same rule
// as IsServiceTransaction, evaluated for the given block. Receipt regeneration
// re-executes historical blocks without calling Initialize; reading
// currentCoinbase there compared the sender with the coinbase of whatever block
// sync executed last, so a system txn (gas=MaxUint64/2) was not marked free and
// failed the block gas pool with "gas limit reached".
func (c *Clique) IsServiceTransactionInBlock(sender, coinbase accounts.Address, blockNum uint64) (bool, bool) {
	if !c.ChainConfig.IsChaophraya(blockNum) {
		return false, true
	}
	return sender == coinbase, true
}

// CalculateRewards implements rules.EngineReader. Clique has no block rewards.
func (c *Clique) CalculateRewards(config *chain.Config, header *types.Header, uncles []*types.Header, syscall rules.SystemCall) ([]rules.Reward, error) {
	return []rules.Reward{}, nil
}

// GetTransferFunc implements rules.EngineReader.
func (c *Clique) GetTransferFunc() evmtypes.TransferFunc {
	return misc.Transfer
}

// GetPostApplyMessageFunc implements rules.EngineReader.
func (c *Clique) GetPostApplyMessageFunc() evmtypes.PostApplyMessageFunc {
	return nil
}

// Close implements rules.EngineReader.
func (c *Clique) Close() error {
	common.SafeClose(c.exitCh)
	return nil
}

// VerifyHeader checks whether a header conforms to the consensus rules.
func (c *Clique) VerifyHeader(chain rules.ChainHeaderReader, header *types.Header, seal bool) error {
	return c.verifyHeader(chain, header, nil)
}

// VerifyUncles implements rules.EngineWriter. Clique does not allow uncles.
func (c *Clique) VerifyUncles(chain rules.ChainReader, header *types.Header, uncles []*types.Header) error {
	if len(uncles) > 0 {
		return errors.New("uncles not allowed")
	}
	return nil
}

// Prepare implements rules.EngineWriter. Sets up the consensus fields of the header.
func (c *Clique) Prepare(chain rules.ChainHeaderReader, header *types.Header, ibs *state.IntraBlockState) error {
	number := header.Number.Uint64()

	// Post-Chaophraya: coinbase = validator address; pre-Chaophraya: clear coinbase for votes.
	if c.ChainConfig.IsChaophraya(number) {
		c.lock.RLock()
		header.Coinbase = c.val
		c.lock.RUnlock()
	} else if !c.ChainConfig.IsErawan(number) {
		header.Coinbase = common.Address{}
	}
	header.Nonce = types.BlockNonce{}
	if !c.ChainConfig.IsErawan(number) {
		header.MixDigest = common.Hash{}
	}

	snap, err := c.Snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return err
	}

	c.lock.RLock()
	signer := c.val
	c.lock.RUnlock()
	header.Difficulty = calcMiningDifficulty(snap, number, signer)

	// Build extra data: vanity prefix.
	if len(header.Extra) < ExtraVanity {
		header.Extra = append(header.Extra, make([]byte, ExtraVanity-len(header.Extra))...)
	}
	header.Extra = header.Extra[:ExtraVanity]

	// From London on, the vanity carries the KIP-1559 parameters the block is
	// priced with, which verifyKIP1559Header checks the base fee against.
	if misc.UsesKIP1559(c.ChainConfig) && c.ChainConfig.IsLondon(number) {
		parent := chain.GetHeader(header.ParentHash, number-1)
		if parent == nil {
			return errors.New("prepare: unknown parent")
		}
		if err := putKIP1559Vanity(header.Extra, c.nextKIP1559Params(parent)); err != nil {
			return err
		}
	}

	makeSyscall := func() rules.SystemCall {
		return func(contract accounts.Address, data []byte) ([]byte, error) {
			parent := chain.GetHeader(header.ParentHash, number-1)
			if parent == nil {
				return nil, errors.New("prepare syscall: unknown parent")
			}
			return protocol.SysCallContract(contract, data, c.ChainConfig, ibs, parent, c, true, vm.Config{})
		}
	}

	// Embed validator list at span boundaries.
	if isNextBlockPoS(c.ChainConfig, number) && needToUpdateValidatorList(c.ChainConfig, number) {
		parent := chain.GetHeader(header.ParentHash, number-1)
		if parent == nil {
			return errors.New("prepare: unknown parent")
		}
		spanBytes, err := c.spanExtraBytes(c.spanReadCall(ibs, parent), number)
		if err != nil {
			return fmt.Errorf("Prepare: getValidators: %w", err)
		}
		header.Extra = append(header.Extra, spanBytes...)
	} else if isOnEpochStart(c.ChainConfig, number) && !c.ChainConfig.IsChaophraya(number) {
		// Pre-Chaophraya epoch boundary: embed sorted signer list.
		signerList := make([]common.Address, 0, len(snap.Signers))
		for s := range snap.Signers {
			signerList = append(signerList, s)
		}
		sort.Sort(SignersAscending(signerList))
		for _, s := range signerList {
			header.Extra = append(header.Extra, s[:]...)
		}
	}

	// Basel+1: embed new contract addresses.
	if c.ChainConfig.BaselBlock != nil && c.ChainConfig.BaselBlock.Block != nil &&
		number == *c.ChainConfig.BaselBlock.Block+1 {
		syscall := makeSyscall()
		_, sc, err := c.getValidatorsAndContractsView(syscall, accounts.InternAddress(c.ChainConfig.Clique.ValidatorContract), number+1)
		if err == nil && sc != nil {
			header.Extra = append(header.Extra, sc.StakeManager.Bytes()...)
			header.Extra = append(header.Extra, sc.SlashManager.Bytes()...)
			header.Extra = append(header.Extra, sc.SuperNode.Bytes()...)
		}
	}

	header.Extra = append(header.Extra, make([]byte, ExtraSeal)...)

	// Set timestamp.
	parent := chain.GetHeader(header.ParentHash, number-1)
	if parent == nil {
		return errors.New("prepare: unknown parent")
	}
	period := c.ChainConfig.CliqueBlockPeriod(number)
	header.Time = parent.Time + period

	// Add a 2s delay if the previous block was a not-in-turn supernode block that wasn't
	// slashed yet, at every block period.
	if c.ChainConfig.IsZurich(number) {
		if c.penaltyAfterBackupBlock(chain, snap, parent) {
			header.Time += 2
		}
	} else if c.ChainConfig.IsBasel(number) && !isSpanFirstBlock(c.ChainConfig, number) &&
		parent.Coinbase == snap.SystemContracts.SuperNode && isNoturnDifficulty(parent.Difficulty) {
		syscall := makeSyscall()
		prevInturnSigner := snap.getInturnSigner(number - 1)
		if currentSpan, err := getCurrentSpanView(syscall, accounts.InternAddress(snap.SystemContracts.SlashManager)); err == nil {
			if slashed, err := isSlashedView(syscall, accounts.InternAddress(snap.SystemContracts.SlashManager), prevInturnSigner, currentSpan); err == nil && !slashed {
				header.Time += 2
			}
		}
	}

	now := uint64(time.Now().Unix())
	if header.Time < now {
		header.Time = now
	}

	// Post-Shanghai: set WithdrawalsHash to non-nil for format compatibility.
	if c.ChainConfig.IsShanghai(header.Number.Uint64(), header.Time) {
		empty := common.Hash{}
		header.WithdrawalsHash = &empty
	}
	return nil
}

// Initialize implements rules.EngineWriter. Applies hardforks at the appropriate block numbers.
func (c *Clique) Initialize(config *chain.Config, chain rules.ChainHeaderReader, header *types.Header,
	st *state.IntraBlockState, syscall rules.SysCallCustom, logger log.Logger, tracer *tracing.Hooks) error {

	// Track coinbase and number so IsServiceTransaction can recognise system txns
	// in this block. Both are written together under one lock: the fork gate and
	// the sender comparison must describe the same block or the rule can be
	// applied to a block it does not belong to.
	c.lock.Lock()
	c.currentCoinbase = header.Coinbase
	c.currentBlockNum = header.Number.Uint64()
	c.lock.Unlock()

	number := header.Number.Uint64()

	// Header fields taken from state can only be checked here, against the
	// parent's post-state, which st is before any transaction of this block ran
	// and before the hard-fork storage rewrites below: the validator set of a
	// span-boundary header and the KIP-1559 parameters in a London vanity. Header
	// verification could not check them (see verify_state.go).
	// A node executing a block holds its headers; only block generation in tests
	// runs with a reader that does not, and it builds the header it verifies.
	if number > 0 && chain != nil {
		if parent := chain.GetHeader(header.ParentHash, number-1); parent != nil {
			if err := c.verifyKIP1559Vanity(chain, header, parent, st, syscall); err != nil {
				return err
			}
			if err := c.verifySpanExtra(header, c.spanReadCall(st, parent)); err != nil {
				return err
			}
		} else {
			logger.Debug("[Clique] parent header not found, skipping state checks of the header", "number", number)
		}
	}

	// Lausanne hardfork: storage rewrite at exactly the fork block
	if config.LausanneBlock != nil && config.IsLausanne(number) && number == *config.LausanneBlock {
		if err := c.applyLausanneHardfork(chain, header, st, syscall); err != nil {
			return fmt.Errorf("Lausanne hardfork: %w", err)
		}
	}

	// Basel hardfork: storage rewrite at exactly the fork block
	if config.BaselBlock != nil && config.BaselBlock.Block != nil &&
		config.IsBasel(number) && number == *config.BaselBlock.Block {
		validatorId, superNodeAddr, err := c.applyBaselHardfork(chain, header, st, syscall)
		if err != nil {
			return fmt.Errorf("Basel hardfork: %w", err)
		}
		c.lock.Lock()
		c.baselValidatorId = validatorId
		c.baselSuperNodeAddr = superNodeAddr
		c.lock.Unlock()
	}

	// Zurich (KIP-1559) hardfork: StakeManagerV4 + StakeManagerStorageV4 at exactly
	// the fork block. geth installs them in Finalize, after the user transactions and
	// before the system transactions; installing at block begin, as Lausanne and
	// Basel do here, only differs if a user transaction in the fork block itself
	// calls either contract. The initKIP1559 system transaction that seeds the
	// parameters is part of the block body and needs no engine support on import.
	if config.ZurichBlock != nil && config.ZurichBlock.Block != nil &&
		config.IsChaophraya(number) && number == *config.ZurichBlock.Block {
		if err := c.applyZurichHardfork(chain, header, st, syscall); err != nil {
			return fmt.Errorf("Zurich hardfork: %w", err)
		}
	}

	// Prague (EIP-2935): install the history contract on the boundary block, then
	// store the parent hash every Prague block. Both at block begin, before any
	// transaction, as geth's state_processor does: the first write happens on the
	// fork block itself.
	if err := c.applyPrague(config, chain, header, st); err != nil {
		return fmt.Errorf("Prague: %w", err)
	}

	return nil
}

// Finalize implements rules.EngineWriter. Sync-only: ensures UncleHash is correct
// and records the KIP-1559 parameters the next block is verified with.
func (c *Clique) Finalize(config *chain.Config, header *types.Header, st *state.IntraBlockState,
	uncles []*types.Header, receipts types.Receipts, withdrawals []*types.Withdrawal,
	chain rules.ChainReader, syscall rules.SystemCall, skipReceiptsEval bool, logger log.Logger,
) (types.FlatRequests, error) {
	header.UncleHash = types.CalcUncleHash(nil)
	// Every transaction of the block, system transactions included, has run: st is
	// the post-state geth's eth_call sees when it verifies the next block.
	if chain != nil {
		if err := c.verifyBlockSystemTxs(chain, header, receipts); err != nil {
			return nil, err
		}
		c.recordKIP1559ParamsAtEnd(chain, header, st)
	}
	return nil, nil
}

// verifyBlockSystemTxs runs verifySystemTxs on the body of header, with the
// parent's snapshot as FinalizeAndAssemble sees it (super node from the chain
// config on the block after Basel).
func (c *Clique) verifyBlockSystemTxs(chain rules.ChainReader, header *types.Header, receipts types.Receipts) error {
	number := header.Number.Uint64()
	if !c.ChainConfig.IsChaophraya(number) {
		return nil
	}
	block := chain.GetBlock(header.Hash(), number)
	if block == nil {
		return fmt.Errorf("finalize: body of block %d %x not found", number, header.Hash())
	}
	snap, err := c.Snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return fmt.Errorf("finalize: snapshot: %w", err)
	}
	snap = c.snapshotAfterBasel(snap, number)
	return c.verifySystemTxs(header, block.Transactions(), receipts, snap)
}

// snapshotAfterBasel returns snap as the block after Basel sees it: the official
// node replaced by the super node Basel registered, which the chain config
// names. snap is the parent's cached snapshot and is not changed.
func (c *Clique) snapshotAfterBasel(snap *Snapshot, number uint64) *Snapshot {
	if c.ChainConfig.BaselBlock == nil || c.ChainConfig.BaselBlock.Block == nil || !c.ChainConfig.IsBasel(number) || number != *c.ChainConfig.BaselBlock.Block+1 {
		return snap
	}
	cpy := *snap
	cpy.SystemContracts.OfficialNode = common.Address{}
	cpy.SystemContracts.SuperNode = c.ChainConfig.BaselBlock.SuperNode
	return &cpy
}

// FinalizeAndAssemble implements rules.EngineWriter. Injects system transactions when mining.
func (c *Clique) FinalizeAndAssemble(config *chain.Config, header *types.Header, st *state.IntraBlockState,
	txs types.Transactions, uncles []*types.Header, receipts types.Receipts, withdrawals []*types.Withdrawal,
	chain rules.ChainReader, syscall rules.SystemCall, call rules.Call, logger log.Logger,
) (*types.Block, types.FlatRequests, error) {
	header.UncleHash = types.CalcUncleHash(nil)

	c.lock.RLock()
	isMining := c.signTxFn != nil
	c.lock.RUnlock()

	if !isMining || !c.ChainConfig.IsChaophraya(header.Number.Uint64()) {
		return types.NewBlock(header, txs, nil, receipts, withdrawals), nil, nil
	}

	number := header.Number.Uint64()
	snap, err := c.Snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("FinalizeAndAssemble snapshot: %w", err)
	}

	// Seed gasUsed from the user txn totals so system receipt CumulativeGasUsed continues correctly.
	gasUsed := &protocol.GasUsed{
		Receipt: header.GasUsed,
		Block:   header.GasUsed,
	}

	if c.ChainConfig.IsBasel(number) && number == *c.ChainConfig.BaselBlock.Block {
		c.lock.RLock()
		validatorId := c.baselValidatorId
		superNodeAddress := c.baselSuperNodeAddr
		c.lock.RUnlock()
		if err := c.initialSuperNodeTx(validatorId, superNodeAddress, st, header, snap, &txs, &receipts, gasUsed, chain); err != nil {
			return nil, nil, fmt.Errorf("FinalizeAndAssemble: initialSuperNode: %w", err)
		}
	}

	if isSpanCommitmentBlock(c.ChainConfig, number) {
		if err := c.commitSpanTx(st, header, snap, syscall, &txs, &receipts, gasUsed, chain); err != nil {
			return nil, nil, fmt.Errorf("FinalizeAndAssemble: commitSpan: %w", err)
		}
	}

	if isNoturnDifficulty(header.Difficulty) &&
		(header.Coinbase == snap.SystemContracts.OfficialNode || header.Coinbase == snap.SystemContracts.SuperNode) {
		inturnSigner := snap.getInturnSigner(number)
		if err := c.slashTx(inturnSigner, st, header, snap, syscall, &txs, &receipts, gasUsed, chain); err != nil {
			return nil, nil, fmt.Errorf("FinalizeAndAssemble: slash: %w", err)
		}
	}

	if err := c.distributeIncomingTx(st, header, snap, &txs, &receipts, gasUsed, chain); err != nil {
		return nil, nil, fmt.Errorf("FinalizeAndAssemble: distributeIncoming: %w", err)
	}

	protocol.SetGasUsed(header, gasUsed)

	return types.NewBlock(header, txs, nil, receipts, withdrawals), nil, nil
}

// Seal implements rules.EngineWriter. Signs and emits the sealed block with correct timing.
func (c *Clique) Seal(chain rules.ChainHeaderReader, bwr *types.BlockWithReceipts, results chan<- *types.BlockWithReceipts, stop <-chan struct{}) error {
	header := bwr.Block.Header()
	number := header.Number.Uint64()
	if number == 0 {
		return errUnknownBlock
	}

	c.lock.RLock()
	signer, signFn := c.val, c.signFn
	c.lock.RUnlock()
	if signFn == nil {
		return errors.New("clique: signer not authorized")
	}

	snap, err := c.Snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return err
	}

	if c.ChainConfig.IsChaophraya(number) {
		if _, authorized := snap.Signers[signer]; !authorized &&
			signer != snap.SystemContracts.OfficialNode && signer != snap.SystemContracts.SuperNode {
			return ErrUnauthorizedSigner
		}
	} else {
		if _, authorized := snap.Signers[signer]; !authorized {
			return ErrUnauthorizedSigner
		}
		for seen, recent := range snap.Recents {
			if recent == signer {
				if limit := uint64(len(snap.Signers)/2 + 1); number < limit || seen > number-limit {
					return nil
				}
			}
		}
	}

	delay := time.Until(time.Unix(int64(header.Time), 0))
	slashed := false
	var backupRelease time.Time // zero unless the late in-turn rule applies

	if c.ChainConfig.IsChaophraya(number) {
		if isNoturnDifficulty(header.Difficulty) {
			delay += time.Duration(rand.Int63n(int64(wiggleTime))) //nolint:gosec
		}

		_ = snap.getInturnSigner(number)
		// From Zurich the backup releases its block one period after the slot;
		// the slot is derived from the parent rather than header.Time because
		// Prepare floors header.Time to the wall clock once the node is behind.
		if c.ChainConfig.IsZurich(number) && isInturnDifficulty(header.Difficulty) {
			parent := chain.GetHeader(header.ParentHash, number-1)
			if parent == nil {
				return errors.New("seal: unknown parent")
			}
			period := c.ChainConfig.CliqueBlockPeriod(number)
			slot := parent.Time + period
			if c.penaltyAfterBackupBlock(chain, snap, parent) {
				slot += 2
			}
			backupRelease = time.Unix(int64(slot+period), 0)
		}
	} else {
		if isNoturnDifficulty(header.Difficulty) {
			wiggle := time.Duration(len(snap.Signers)/2+1) * wiggleTime
			delay += time.Duration(rand.Int63n(int64(wiggle))) //nolint:gosec
		}
	}

	sighash, err := signFn(signer, mimetypeClique, SealHash(header).Bytes())
	if err != nil {
		return err
	}
	copy(header.Extra[len(header.Extra)-ExtraSeal:], sighash)

	go func() {
		select {
		case <-stop:
			return
		case <-time.After(delay):
		}
		// From Zurich a late in-turn signer does not publish over the backup block:
		// an in-turn block that goes out later than the backup's release less
		// inturnLateMargin cannot stop the backup, and once both exist the in-turn
		// block wins the fork choice on difficulty and reorgs every node. Wait for
		// the backup block instead and drop this one when it lands; if nothing
		// arrives within a period the backup is down and the block goes out anyway.
		if !backupRelease.IsZero() && !time.Now().Before(backupRelease.Add(-inturnLateMargin)) {
			until := backupRelease
			if now := time.Now(); now.After(until) {
				until = now
			}
			until = until.Add(time.Duration(c.ChainConfig.CliqueBlockPeriod(number)) * time.Second)
			c.logger.Warn("In-turn block is late, waiting for the backup block before publishing", "number", number,
				"late", time.Since(backupRelease), "until", time.Until(until))
			found, stopped := waitForCompetingBlock(chain, number, until, inturnLatePoll, stop)
			if stopped {
				return
			}
			if found {
				c.logger.Warn("Backup block already at this height, dropping the late in-turn block", "number", number)
				return
			}
			c.logger.Warn("No backup block arrived, publishing the late in-turn block", "number", number)
		}
		if c.ChainConfig.IsChaophraya(number) && (!isInturnDifficulty(header.Difficulty) || slashed) {
			waitTime := 2 * time.Second
			if slashed {
				waitTime = 0
			}
			select {
			case <-stop:
				return
			case <-time.After(waitTime):
				if signer != snap.SystemContracts.OfficialNode && signer != snap.SystemContracts.SuperNode {
					<-stop
					return
				}
			}
		}
		select {
		case results <- &types.BlockWithReceipts{Block: bwr.Block.WithSeal(header), Receipts: bwr.Receipts}:
		default:
			c.logger.Warn("Sealing result not read by miner", "sealhash", SealHash(header))
		}
	}()
	return nil
}

// SealHash returns the hash of a block prior to it being sealed.
func (c *Clique) SealHash(header *types.Header) common.Hash {
	return SealHash(header)
}

// CalcDifficulty returns the in-turn or out-of-turn difficulty based on the snapshot.
func (c *Clique) CalcDifficulty(chain rules.ChainHeaderReader, blockTime, parentTime uint64, parentDifficulty uint256.Int, parentNumber uint64, parentHash, parentUncleHash common.Hash, parentAuRaStep uint64) uint256.Int {
	c.lock.RLock()
	signer := c.val
	c.lock.RUnlock()
	if signer == (common.Address{}) {
		return diffNoTurn
	}
	snap, err := c.Snapshot(chain, parentNumber, parentHash, nil)
	if err != nil {
		return diffNoTurn
	}
	return calcMiningDifficulty(snap, parentNumber+1, signer)
}

// APIs implements rules.EngineWriter.
func (c *Clique) APIs(chain rules.ChainHeaderReader) []rpc.API {
	return []rpc.API{}
}

// Snapshot retrieves the authorization snapshot at a given point in time.
func (c *Clique) Snapshot(chain rules.ChainHeaderReader, number uint64, hash common.Hash, parents []*types.Header) (*Snapshot, error) {
	var (
		headers []*types.Header
		snap    *Snapshot
	)
	for snap == nil { //nolint:govet
		if s, ok := c.recents.Get(hash); ok {
			snap = s
			break
		}
		if number%checkpointInterval == 0 {
			if s, err := loadSnapshot(c.ChainConfig, c.DB, number, hash); err == nil {
				c.logger.Trace("Loaded voting snapshot from disk", "number", number, "hash", hash)
				snap = s
				break
			}
		}
		// The epoch-header checkpoint bootstrap is only sound pre-Chaophraya: after the
		// fork, epoch headers no longer embed the signer list in Extra (see Prepare), so
		// building a snapshot from them yields a bogus signer set and every subsequent
		// header fails with "unauthorized signer". Post-Chaophraya the walk must continue
		// until it reaches a stored snapshot (or a pre-fork epoch checkpoint).
		if number == 0 || (isOnEpochStart(c.ChainConfig, number) && !c.ChainConfig.IsChaophraya(number) && (len(headers) > config3.FullImmutabilityThreshold || chain.GetHeaderByNumber(number-1) == nil)) {
			checkpoint := chain.GetHeaderByNumber(number)
			if checkpoint != nil {
				hash := checkpoint.Hash()
				signers := make([]common.Address, (len(checkpoint.Extra)-ExtraVanity-ExtraSeal)/20)
				for i := 0; i < len(signers); i++ {
					copy(signers[i][:], checkpoint.Extra[ExtraVanity+i*20:])
				}
				snap = newSnapshot(c.ChainConfig, number, hash, signers)
				if err := snap.store(c.DB); err != nil {
					return nil, err
				}
				c.logger.Info("[Clique] Stored checkpoint snapshot to disk", "number", number, "hash", hash)
				break
			}
		}
		var header *types.Header
		if len(parents) > 0 {
			header = parents[len(parents)-1]
			if header.Hash() != hash || header.Number.Uint64() != number {
				return nil, rules.ErrUnknownAncestor
			}
			parents = parents[:len(parents)-1]
		} else {
			header = chain.GetHeader(hash, number)
			if header == nil {
				return nil, rules.ErrUnknownAncestor
			}
		}
		headers = append(headers, header)
		number, hash = number-1, header.ParentHash
	}
	// Previous snapshot found, apply any pending headers on top of it
	for i := 0; i < len(headers)/2; i++ {
		headers[i], headers[len(headers)-1-i] = headers[len(headers)-1-i], headers[i]
	}
	snap, err := snap.apply(c.signatures, c.logger, headers...)
	if err != nil {
		return nil, err
	}
	c.recents.Add(snap.Hash, snap)

	// Save checkpoint snapshots to disk
	if snap.Number%checkpointInterval == 0 && len(headers) > 0 {
		if err = snap.store(c.DB); err != nil {
			return nil, err
		}
		c.logger.Trace("Stored voting snapshot to disk", "number", snap.Number, "hash", snap.Hash)
	}
	return snap, err
}

// snapshots retrieves the most recent N snapshots from the database.
func (c *Clique) snapshots(latest uint64, total int) ([]*Snapshot, error) {
	if total <= 0 {
		return nil, nil
	}

	blockEncoded := EncodeBlockNumber(latest)

	tx, err := c.DB.BeginRo(context.Background())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	cur, err := tx.Cursor(kv.CliqueSeparate)
	if err != nil {
		return nil, err
	}
	defer cur.Close()

	res := make([]*Snapshot, 0, total)
	for k, v, err := cur.Seek(blockEncoded); k != nil; k, v, err = cur.Prev() {
		if err != nil {
			return nil, err
		}
		s := new(Snapshot)
		if err = json.Unmarshal(v, s); err != nil {
			return nil, err
		}
		s.config = c.ChainConfig
		res = append(res, s)
		total--
		if total == 0 {
			break
		}
	}
	return res, nil
}

// applyLausanneHardfork applies the Lausanne storage rewrite hardfork.
// Reads contract parameters via syscall view calls, then rewrites storage and bytecodes.
func (c *Clique) applyLausanneHardfork(chain rules.ChainHeaderReader, header *types.Header, st *state.IntraBlockState, syscall rules.SysCallCustom) error {
	number := header.Number.Uint64()

	snap, err := c.Snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return fmt.Errorf("Lausanne: get parent snapshot: %w", err)
	}
	stakeManager := snap.SystemContracts.StakeManager
	slashManager := snap.SystemContracts.SlashManager
	// Match geth's getValidatorContract: post-ChaophrayaBangkok the active validator set is
	// ValidatorContractV2. stakeManagerStorage() must be read from it, else the Lausanne slot
	// rewrite targets the wrong storage-manager address and diverges the state root.
	validatorContract := c.config.ValidatorContract
	if c.ChainConfig.IsChaophrayaBangkok(number) {
		validatorContract = c.config.ValidatorContractV2
	}

	// The parameter view-calls below are constant calls (constCall=true), so each EVM
	// execution self-reverts its own state changes on return (RestoreState). No committed
	// residue survives, so no outer snapshot/revert wrapper is needed here.
	selStakeManagerStorage := crypto.Keccak256([]byte("stakeManagerStorage()"))[:4]
	selStakeManagerVault := crypto.Keccak256([]byte("stakeManagerVault()"))[:4]
	selNftContract := crypto.Keccak256([]byte("nftContract()"))[:4]
	selKKub := crypto.Keccak256([]byte("kkub()"))[:4]
	selThreshold := crypto.Keccak256([]byte("threshold()"))[:4]
	selMaxEpochSize := crypto.Keccak256([]byte("maxEpochSize()"))[:4]
	selSoloSlashRate := crypto.Keccak256([]byte("soloSlashRate()"))[:4]

	stakeManagerStorage, err := cliqueReadAddr(syscall, validatorContract, selStakeManagerStorage, st, header)
	if err != nil {
		return fmt.Errorf("Lausanne: stakeManagerStorage: %w", err)
	}
	stakeManagerVault, err := cliqueReadAddr(syscall, stakeManager, selStakeManagerVault, st, header)
	if err != nil {
		return fmt.Errorf("Lausanne: stakeManagerVault: %w", err)
	}
	nftContract, err := cliqueReadAddr(syscall, stakeManager, selNftContract, st, header)
	if err != nil {
		return fmt.Errorf("Lausanne: nftContract: %w", err)
	}
	kkub, err := cliqueReadAddr(syscall, stakeManager, selKKub, st, header)
	if err != nil {
		return fmt.Errorf("Lausanne: kkub: %w", err)
	}
	slashThreshold, err := cliqueReadBigInt(syscall, slashManager, selThreshold, st, header)
	if err != nil {
		return fmt.Errorf("Lausanne: slashThreshold: %w", err)
	}
	slashEpochSize, err := cliqueReadBigInt(syscall, slashManager, selMaxEpochSize, st, header)
	if err != nil {
		return fmt.Errorf("Lausanne: slashEpochSize: %w", err)
	}
	soloSlashRate, err := cliqueReadBigInt(syscall, stakeManagerStorage, selSoloSlashRate, st, header)
	if err != nil {
		return fmt.Errorf("Lausanne: soloSlashRate: %w", err)
	}

	params := lausanne.LausanneParams{
		StakeManagerV2:        stakeManager,
		StakeManagerStorageV2: stakeManagerStorage,
		StakeManagerVault:     stakeManagerVault,
		SlashManagerV2:        slashManager,
		NftContract:           nftContract,
		KKub:                  kkub,
		SlashThreshold:        slashThreshold,
		SlashEpochSize:        slashEpochSize,
		SoloSlashRate:         soloSlashRate,
	}
	instr, err := lausanne.New(params)
	if err != nil {
		return fmt.Errorf("Lausanne: build instruction: %w", err)
	}
	if err := hardfork.ApplyHardfork(st, instr); err != nil {
		return fmt.Errorf("Lausanne: apply: %w", err)
	}
	c.logger.Info("[Clique] Lausanne hardfork applied", "block", number,
		"stakeManager", stakeManager, "stakeManagerStorage", stakeManagerStorage,
		"nftContract", nftContract, "kkub", kkub,
		"slashThreshold", slashThreshold, "slashEpochSize", slashEpochSize, "soloSlashRate", soloSlashRate)
	return nil
}

// applyBaselHardfork applies the Basel storage rewrite hardfork.
func (c *Clique) applyBaselHardfork(chain rules.ChainHeaderReader, header *types.Header, st *state.IntraBlockState, syscall rules.SysCallCustom) (uint64, common.Address, error) {
	config := c.ChainConfig
	if config.BaselBlock == nil {
		return 0, common.Address{}, errors.New("Basel: BaselBlock config is nil")
	}
	number := header.Number.Uint64()

	snap, err := c.Snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("Basel: get parent snapshot: %w", err)
	}
	stakeManager := snap.SystemContracts.StakeManager
	slashManager := snap.SystemContracts.SlashManager
	// Same ChaophrayaBangkok V1/V2 selection as Lausanne — read stakeManagerStorage() from the
	// active validator contract, not the hardcoded V1 address.
	validatorContract := c.config.ValidatorContract
	if c.ChainConfig.IsChaophrayaBangkok(number) {
		validatorContract = c.config.ValidatorContractV2
	}

	// The parameter view-calls below are constant calls (constCall=true), so each EVM
	// execution self-reverts its own state changes on return (RestoreState). No committed
	// residue survives, so no outer snapshot/revert wrapper is needed here.
	selStakeManagerStorage := crypto.Keccak256([]byte("stakeManagerStorage()"))[:4]
	selStakeManagerVault := crypto.Keccak256([]byte("stakeManagerVault()"))[:4]
	selNftContract := crypto.Keccak256([]byte("nftContract()"))[:4]

	stakeManagerStorage, err := cliqueReadAddr(syscall, validatorContract, selStakeManagerStorage, st, header)
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("Basel: stakeManagerStorage: %w", err)
	}
	stakeManagerVault, err := cliqueReadAddr(syscall, stakeManager, selStakeManagerVault, st, header)
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("Basel: stakeManagerVault: %w", err)
	}
	nftContract, err := cliqueReadAddr(syscall, stakeManager, selNftContract, st, header)
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("Basel: nftContract: %w", err)
	}

	// getValidatorInfoValidatorShareContractByIndex(uint256): index=0
	selGetValidatorShare := crypto.Keccak256([]byte("getValidatorInfoValidatorShareContractByIndex(uint256)"))[:4]
	callData := make([]byte, 36) // selector(4) + uint256(0)(32 zero bytes)
	copy(callData[:4], selGetValidatorShare)
	officialShareResult, err := syscall(accounts.InternAddress(stakeManagerStorage), callData, st, header, true)
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("Basel: officialNodeValidatorShare: %w", err)
	}
	if len(officialShareResult) < 32 {
		return 0, common.Address{}, fmt.Errorf("Basel: officialNodeValidatorShare: short result %d", len(officialShareResult))
	}
	var officialNodeValidatorShare common.Address
	copy(officialNodeValidatorShare[:], officialShareResult[12:32])

	params := basel.BaselParams{
		StakeManagerV3:             stakeManager,
		StakeManagerStorageV3:      stakeManagerStorage,
		BKCValidatorSetV3:          validatorContract,
		StakeManagerVaultV3:        stakeManagerVault,
		NftContractV3:              nftContract,
		OfficialNodeValidatorShare: officialNodeValidatorShare,
		SlashManagerV3:             slashManager,
		SuperNodeAddress:           config.BaselBlock.SuperNode,
		SuperNodeOwnerAddress:      config.BaselBlock.SuperNodeOwner,
		BaselBlock:                 config.BaselBlock.Block,
	}
	instr, nextValidatorId, superNodeAddr, err := basel.New(st, params)
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("Basel: build instruction: %w", err)
	}
	if err := hardfork.ApplyHardfork(st, instr); err != nil {
		return 0, common.Address{}, fmt.Errorf("Basel: apply: %w", err)
	}
	c.logger.Info("[Clique] Basel hardfork applied", "block", number,
		"nextValidatorId", nextValidatorId, "superNode", superNodeAddr.Hex())
	return nextValidatorId, superNodeAddr, nil
}

// isPrague mirrors geth's ChainConfig.IsPrague, which also requires London.
func isPrague(config *chain.Config, number, time uint64) bool {
	return config.IsPrague(number, time)
}

// applyPrague installs the EIP-2935 history contract on the first Prague block
// and writes the parent hash into it on every Prague block.
//
// genesis only carries the contract for a chain that starts on Prague. A BKC
// chain that was already running when Prague is scheduled gets it here, as geth's
// systemcontracts.ApplyUpgrades does. The boundary is "this block is Prague, its
// parent was not": at a 1s period the timestamp can jump over the fork time.
func (c *Clique) applyPrague(config *chain.Config, chain rules.ChainHeaderReader, header *types.Header, st *state.IntraBlockState) error {
	number := header.Number.Uint64()
	if config.PragueTime == nil || !isPrague(config, number, header.Time) {
		return nil
	}
	if number > 0 {
		parent := chain.GetHeader(header.ParentHash, number-1)
		if parent == nil {
			return fmt.Errorf("parent of block %d not found", number)
		}
		if !isPrague(config, number-1, parent.Time) {
			if err := st.SetCode(params.HistoryStorageAddress, params.HistoryStorageCode); err != nil {
				return fmt.Errorf("install history contract: %w", err)
			}
			nonce, err := st.GetNonce(params.HistoryStorageAddress)
			if err != nil {
				return err
			}
			// Genesis installs system contracts with nonce 1; match it.
			if nonce == 0 {
				if err := st.SetNonce(params.HistoryStorageAddress, 1); err != nil {
					return err
				}
			}
			c.logger.Info("[Clique] Prague: installed EIP-2935 history contract", "block", number)
		}
	}
	return misc.StoreBlockHashesEip2935(header, st)
}

// applyZurichHardfork installs the KIP-1559 contracts: StakeManagerV4 and
// StakeManagerStorageV4, both upgraded in place at their current addresses.
//
// The two are one unit -- StakeManagerStorageV4 appends the KIP-1559 slots and
// only StakeManagerV4 can write them -- so a missing address is an error rather
// than a skipped install, matching geth's zurichUpgradeContext. Unlike the older
// forks, Zurich writes the nonce: a contract this fork creates gets the genesis
// nonce of 1, one that already exists keeps the nonce it has reached.
func (c *Clique) applyZurichHardfork(chain rules.ChainHeaderReader, header *types.Header, st *state.IntraBlockState, syscall rules.SysCallCustom) error {
	number := header.Number.Uint64()

	snap, err := c.Snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return fmt.Errorf("Zurich: get parent snapshot: %w", err)
	}
	stakeManager := snap.SystemContracts.StakeManager
	// Same ChaophrayaBangkok V1/V2 selection as Lausanne and Basel.
	validatorContract := c.config.ValidatorContract
	if c.ChainConfig.IsChaophrayaBangkok(number) {
		validatorContract = c.config.ValidatorContractV2
	}
	selStakeManagerStorage := crypto.Keccak256([]byte("stakeManagerStorage()"))[:4]
	stakeManagerStorage, err := cliqueReadAddr(syscall, validatorContract, selStakeManagerStorage, st, header)
	if err != nil {
		return fmt.Errorf("Zurich: stakeManagerStorage: %w", err)
	}
	if stakeManager == (common.Address{}) {
		return fmt.Errorf("Zurich: StakeManager address is zero at block %d", number)
	}
	if stakeManagerStorage == (common.Address{}) {
		return fmt.Errorf("Zurich: StakeManagerStorage address is zero at block %d", number)
	}

	instr := hardfork.HardForkInstruction{
		Name:    "Zurich",
		Storage: map[common.Address]map[common.Hash]common.Hash{},
		Code: map[common.Address][]byte{
			stakeManager:        london.StakeManagerV4ByteCode,
			stakeManagerStorage: london.StakeManagerStorageV4ByteCode,
		},
	}
	if err := hardfork.ApplyHardfork(st, instr); err != nil {
		return fmt.Errorf("Zurich: apply: %w", err)
	}
	for _, addr := range []common.Address{stakeManager, stakeManagerStorage} {
		a := accounts.InternAddress(addr)
		nonce, err := st.GetNonce(a)
		if err != nil {
			return fmt.Errorf("Zurich: nonce of %s: %w", addr, err)
		}
		if nonce == 0 {
			if err := st.SetNonce(a, 1); err != nil {
				return fmt.Errorf("Zurich: set nonce of %s: %w", addr, err)
			}
		}
	}
	c.logger.Info("[Clique] Zurich hardfork applied", "block", number,
		"stakeManager", stakeManager, "stakeManagerStorage", stakeManagerStorage)
	return nil
}

// cliqueReadAddr calls a no-arg view function and returns the address result.
func cliqueReadAddr(syscall rules.SysCallCustom, contract common.Address, selector []byte, st *state.IntraBlockState, header *types.Header) (common.Address, error) {
	result, err := syscall(accounts.InternAddress(contract), selector, st, header, true)
	if err != nil {
		return common.Address{}, err
	}
	if len(result) < 32 {
		return common.Address{}, fmt.Errorf("short result: %d bytes", len(result))
	}
	var addr common.Address
	copy(addr[:], result[12:32])
	return addr, nil
}

// cliqueReadBigInt calls a no-arg view function and returns the uint256 result.
func cliqueReadBigInt(syscall rules.SysCallCustom, contract common.Address, selector []byte, st *state.IntraBlockState, header *types.Header) (*big.Int, error) {
	result, err := syscall(accounts.InternAddress(contract), selector, st, header, true)
	if err != nil {
		return nil, err
	}
	if len(result) < 32 {
		return nil, fmt.Errorf("short result: %d bytes", len(result))
	}
	return new(big.Int).SetBytes(result[:32]), nil
}

// SealHash returns the hash of a block prior to it being sealed.
func SealHash(header *types.Header) (hash common.Hash) {
	hasher := crypto.NewKeccakState()
	defer crypto.ReturnToPool(hasher)
	encodeSigHeader(hasher, header)
	hasher.Sum(hash[:0])
	return hash
}

// CliqueRLP returns the RLP-encoded header bytes that are signed.
func CliqueRLP(header *types.Header) []byte {
	b := new(bytes.Buffer)
	encodeSigHeader(b, header)
	return b.Bytes()
}

func encodeSigHeader(w io.Writer, header *types.Header) {
	enc := []interface{}{
		header.ParentHash,
		header.UncleHash,
		header.Coinbase,
		header.Root,
		header.TxHash,
		header.ReceiptHash,
		header.Bloom,
		header.Difficulty,
		header.Number,
		header.GasLimit,
		header.GasUsed,
		header.Time,
		header.Extra[:len(header.Extra)-crypto.SignatureLength],
		header.MixDigest,
		header.Nonce,
	}
	if header.BaseFee != nil {
		enc = append(enc, header.BaseFee)
	}
	// Post-Shanghai: include WithdrawalsHash (matches geth Clique SealHash behavior).
	if header.WithdrawalsHash != nil {
		enc = append(enc, header.WithdrawalsHash)
	}
	if header.BlobGasUsed != nil {
		enc = append(enc, header.BlobGasUsed)
	}
	if header.ExcessBlobGas != nil {
		enc = append(enc, header.ExcessBlobGas)
	}
	if header.ParentBeaconBlockRoot != nil {
		enc = append(enc, header.ParentBeaconBlockRoot)
	}
	if header.RequestsHash != nil {
		enc = append(enc, header.RequestsHash)
	}
	if err := rlp.Encode(w, enc); err != nil {
		panic("can't encode: " + err.Error())
	}
}

// isOnEpochStart checks whether the block number is an epoch start.
//
// A zero epoch means "unset". New applies epochLength to its own CliqueConfig
// copy, but this is reached with the raw chain config — header verification
// passes chain.Config() — which still holds the zero, so the default has to be
// applied here or the modulo divides by zero and panics.
func isOnEpochStart(config *chain.Config, number uint64) bool {
	epoch := config.Clique.Epoch
	if epoch == 0 {
		epoch = epochLength
	}
	return number%epoch == 0
}

// isNextBlockPoS checks whether the next block of the given number is in the PoS period.
func isNextBlockPoS(config *chain.Config, number uint64) bool {
	return config.IsChaophraya(number + 1)
}

// needToUpdateValidatorList checks whether the given block should include an updated validator list.
func needToUpdateValidatorList(config *chain.Config, number uint64) bool {
	return isNextBlockASpanFirstBlock(config, number) || isNextBlockExactChaophrayaBlock(config, number)
}

func isNextBlockASpanFirstBlock(config *chain.Config, number uint64) bool {
	if config.Clique.Span == 0 {
		return false
	}
	nextBlock := number + 1
	return config.IsChaophraya(nextBlock) && nextBlock%config.Clique.Span == 0
}

func isNextBlockExactChaophrayaBlock(config *chain.Config, number uint64) bool {
	nextBlock := number + 1
	return config.IsChaophraya(nextBlock) && config.ChaophrayaBlock != nil && *config.ChaophrayaBlock == nextBlock
}

// isInturnDifficulty checks whether the given difficulty is the in-turn difficulty.
func isInturnDifficulty(diff uint256.Int) bool {
	return diff.Eq(&diffInTurn)
}

// isNoturnDifficulty checks whether the given difficulty is the out-of-turn difficulty.
func isNoturnDifficulty(diff uint256.Int) bool {
	return diff.Eq(&diffNoTurn)
}

// _ is a compile-time assertion that Clique implements rules.Engine.
var _ rules.Engine = (*Clique)(nil)
