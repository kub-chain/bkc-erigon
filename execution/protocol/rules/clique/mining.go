// Copyright 2024 The Erigon Authors
// This file is part of Erigon.
//
// Erigon is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Erigon is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Erigon. If not, see <http://www.gnu.org/licenses/>.

package clique

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"time"

	"github.com/holiman/uint256"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/protocol/rules"
	"github.com/erigontech/erigon/execution/rlp"
	"github.com/erigontech/erigon/execution/state"
	"github.com/erigontech/erigon/execution/tracing"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm"
)

// SignerFn is a signer callback function to request a header to be signed by
// a backing account.
type SignerFn func(signer common.Address, mimeType string, message []byte) ([]byte, error)

// SignerTxFn is a signer callback function that produces a signed transaction.
type SignerTxFn func(addr common.Address, tx *types.LegacyTx, chainID *big.Int) (types.Transaction, error)

// MinimalVal is the minimal representation of a validator for RLP encoding into
// the commitSpan transaction payload.
type MinimalVal struct {
	Signer      common.Address
	VotingPower uint64
}

const mimetypeClique = "application/x-clique-header"
const wiggleTime = 100 * time.Millisecond

const (
	// inturnLateMargin is the head start a late in-turn block needs over the
	// backup's release to still reach the backup and make it stand down. From
	// Zurich an in-turn block that would go out later than that is held back
	// until the backup block shows up (see Seal).
	inturnLateMargin = 300 * time.Millisecond
	// inturnLatePoll is how often a held-back in-turn signer checks the chain
	// for the backup block.
	inturnLatePoll = 20 * time.Millisecond
)

// ABI method selectors used for system transaction calls.
var (
	selDistributeReward  = crypto.Keccak256([]byte("distributeReward()"))[:4]
	selCommitSpan        = crypto.Keccak256([]byte("commitSpan(bytes)"))[:4]
	selSlash             = crypto.Keccak256([]byte("slash(address,uint256)"))[:4]
	selInitialSuperNode  = crypto.Keccak256([]byte("initialSuperNode(uint256,address)"))[:4]
	selCurrentSpanNumber = crypto.Keccak256([]byte("currentSpanNumber()"))[:4]
	selIsSignerSlashed   = crypto.Keccak256([]byte("isSignerSlashed(address,uint256)"))[:4]
	selGetEligibleVals   = crypto.Keccak256([]byte("getEligibleValidators()"))[:4]
	selGetValidators     = crypto.Keccak256([]byte("getValidators(uint256)"))[:4]
	selStakeMgrStorage   = crypto.Keccak256([]byte("stakeManagerStorage()"))[:4]
	selSuperNode         = crypto.Keccak256([]byte("superNode()"))[:4]
)

// Authorize injects the validator key and signing functions into the engine.
func (c *Clique) Authorize(val common.Address, signFn SignerFn, signTxFn SignerTxFn) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.val = val
	c.signFn = signFn
	c.signTxFn = signTxFn
}

// isSpanFirstBlock returns true when number is the first block of a PoSA span.
func isSpanFirstBlock(config *chain.Config, number uint64) bool {
	if !config.IsChaophraya(number) {
		return false
	}
	return number%config.Clique.Span == 0
}

// isSpanCommitmentBlock returns true when number is the mid-span commitment block.
func isSpanCommitmentBlock(config *chain.Config, number uint64) bool {
	if !config.IsChaophraya(number) {
		return false
	}
	span := config.Clique.Span
	return number%span == span/2+1
}

// calcMiningDifficulty returns diffInTurn if signer is in-turn for header.Number, else diffNoTurn.
func calcMiningDifficulty(snap *Snapshot, number uint64, signer common.Address) uint256.Int {
	if snap.inturn(number, signer) {
		return diffInTurn
	}
	return diffNoTurn
}

// applySystemTx signs and executes a system transaction, appending it to txs/receipts.
func (c *Clique) applySystemTx(
	contract common.Address,
	calldata []byte,
	value *uint256.Int,
	ibs *state.IntraBlockState,
	header *types.Header,
	txs *types.Transactions,
	receipts *types.Receipts,
	gasUsed *protocol.GasUsed,
	chain rules.ChainReader,
) error {
	nonce, err := ibs.GetNonce(accounts.InternAddress(c.val))
	if err != nil {
		return fmt.Errorf("get nonce: %w", err)
	}

	var txValue uint256.Int
	if value != nil {
		txValue = *value
	}

	rawTx := &types.LegacyTx{
		CommonTx: types.CommonTx{
			Nonce:    nonce,
			To:       &contract,
			GasLimit: math_maxuint64_half,
			Value:    &txValue,
			Data:     calldata,
		},
	}

	signedTx, err := c.signTxFn(c.val, rawTx, c.ChainConfig.ChainID)
	if err != nil {
		return fmt.Errorf("sign system tx: %w", err)
	}

	txIndex := len(*txs)
	ibs.SetTxContext(header.Number.Uint64(), txIndex)

	blockHashFn := protocol.GetHashFn(header, func(hash common.Hash, number uint64) (*types.Header, error) {
		return chain.GetHeader(hash, number), nil
	})

	gp := protocol.NewGasPool(math_maxuint64_half, 0)
	receipt, err := protocol.ApplyTransaction(
		c.ChainConfig,
		blockHashFn,
		c,
		accounts.InternAddress(header.Coinbase),
		gp,
		ibs,
		state.NewNoopWriter(),
		header,
		signedTx,
		gasUsed,
		vm.Config{},
	)
	if err != nil {
		return fmt.Errorf("apply system tx to %s: %w", contract.Hex(), err)
	}

	*txs = append(*txs, signedTx)
	*receipts = append(*receipts, receipt)
	return nil
}

const math_maxuint64_half = ^uint64(0) >> 1

// distributeIncomingTx drains SystemAddress fees to coinbase and calls distributeReward.
func (c *Clique) distributeIncomingTx(
	ibs *state.IntraBlockState,
	header *types.Header,
	snap *Snapshot,
	txs *types.Transactions,
	receipts *types.Receipts,
	gasUsed *protocol.GasUsed,
	chain rules.ChainReader,
) error {
	balance, err := ibs.GetBalance(params.SystemAddress)
	if err != nil {
		return fmt.Errorf("get system balance: %w", err)
	}
	if balance.IsZero() {
		return nil
	}

	zero := uint256.NewInt(0)
	if err := ibs.SetBalance(params.SystemAddress, *zero, tracing.BalanceChangeUnspecified); err != nil {
		return fmt.Errorf("clear system balance: %w", err)
	}
	if err := ibs.AddBalance(accounts.InternAddress(header.Coinbase), balance, tracing.BalanceChangeUnspecified); err != nil {
		return fmt.Errorf("add coinbase balance: %w", err)
	}

	return c.applySystemTx(
		snap.SystemContracts.StakeManager,
		selDistributeReward,
		&balance,
		ibs, header, txs, receipts, gasUsed, chain,
	)
}

// commitSpanTx selects the next validator set and commits it via the validatorContract.
func (c *Clique) commitSpanTx(
	ibs *state.IntraBlockState,
	header *types.Header,
	snap *Snapshot,
	syscall rules.SystemCall,
	txs *types.Transactions,
	receipts *types.Receipts,
	gasUsed *protocol.GasUsed,
	chain rules.ChainReader,
) error {
	number := header.Number.Uint64()
	parent := chain.GetHeader(header.ParentHash, number-1)
	if parent == nil {
		return errors.New("commitSpan: parent header not found")
	}

	confirmNumber := parent.Number.Uint64()
	if confirmNumber < 5 {
		return errors.New("commitSpan: not enough ancestors")
	}
	confirmHeader := chain.GetHeaderByNumber(confirmNumber - 5)
	if confirmHeader == nil {
		return fmt.Errorf("commitSpan: confirm block %d not found", confirmNumber-5)
	}

	newValidators, err := c.selectNextValidatorSet(confirmHeader, number, syscall)
	if err != nil {
		return fmt.Errorf("commitSpan: select validators: %w", err)
	}

	validatorBytes, err := rlp.EncodeToBytes(newValidators)
	if err != nil {
		return fmt.Errorf("commitSpan: rlp encode: %w", err)
	}

	encoded := abiEncodeBytes(validatorBytes)
	calldata := make([]byte, 4+len(encoded))
	copy(calldata[:4], selCommitSpan)
	copy(calldata[4:], encoded)

	validatorContract := c.ChainConfig.Clique.ValidatorContract
	if c.ChainConfig.IsChaophrayaBangkok(header.Number.Uint64()) {
		validatorContract = c.ChainConfig.Clique.ValidatorContractV2
	}
	return c.applySystemTx(
		validatorContract,
		calldata,
		nil,
		ibs, header, txs, receipts, gasUsed, chain,
	)
}

// slashTx slashes the in-turn validator who missed their slot.
func (c *Clique) slashTx(
	spoiledVal common.Address,
	ibs *state.IntraBlockState,
	header *types.Header,
	snap *Snapshot,
	syscall rules.SystemCall,
	txs *types.Transactions,
	receipts *types.Receipts,
	gasUsed *protocol.GasUsed,
	chain rules.ChainReader,
) error {
	currentSpan, err := getCurrentSpanView(syscall, accounts.InternAddress(snap.SystemContracts.SlashManager))
	if err != nil {
		return fmt.Errorf("slash: get current span: %w", err)
	}
	if isSpanFirstBlock(c.ChainConfig, header.Number.Uint64()) {
		currentSpan = new(big.Int).Add(currentSpan, big.NewInt(1))
	}

	slashed, err := isSlashedView(syscall, accounts.InternAddress(snap.SystemContracts.SlashManager), spoiledVal, currentSpan)
	if err != nil {
		return fmt.Errorf("slash: check slashed: %w", err)
	}
	if slashed {
		return nil
	}

	calldata := make([]byte, 68)
	copy(calldata[:4], selSlash)
	copy(calldata[4:36], abiPadAddress(spoiledVal))
	copy(calldata[36:], abiPadUint256(currentSpan))

	return c.applySystemTx(
		snap.SystemContracts.SlashManager,
		calldata,
		nil,
		ibs, header, txs, receipts, gasUsed, chain,
	)
}

// initialSuperNodeTx calls initialSuperNode on the stakeManager contract.
func (c *Clique) initialSuperNodeTx(
	validatorId uint64,
	superNodeAddr common.Address,
	ibs *state.IntraBlockState,
	header *types.Header,
	snap *Snapshot,
	txs *types.Transactions,
	receipts *types.Receipts,
	gasUsed *protocol.GasUsed,
	chain rules.ChainReader,
) error {
	validatorIdBig := new(big.Int).SetUint64(validatorId)
	calldata := make([]byte, 68)
	copy(calldata[:4], selInitialSuperNode)
	copy(calldata[4:36], abiPadUint256(validatorIdBig))
	copy(calldata[36:], abiPadAddress(superNodeAddr))

	return c.applySystemTx(
		snap.SystemContracts.StakeManager,
		calldata,
		nil,
		ibs, header, txs, receipts, gasUsed, chain,
	)
}

// getCurrentSpanView calls currentSpanNumber() and decodes the uint256 result.
func getCurrentSpanView(syscall rules.SystemCall, contract accounts.Address) (*big.Int, error) {
	result, err := syscall(contract, selCurrentSpanNumber)
	if err != nil {
		return nil, err
	}
	if len(result) < 32 {
		return nil, errors.New("currentSpanNumber: short result")
	}
	return new(big.Int).SetBytes(result[len(result)-32:]), nil
}

// isSlashedView calls isSignerSlashed(address,uint256) and decodes the bool result.
func isSlashedView(syscall rules.SystemCall, slashManager accounts.Address, signer common.Address, span *big.Int) (bool, error) {
	calldata := make([]byte, 68)
	copy(calldata[:4], selIsSignerSlashed)
	copy(calldata[4:36], abiPadAddress(signer))
	copy(calldata[36:], abiPadUint256(span))

	result, err := syscall(slashManager, calldata)
	if err != nil {
		return false, err
	}
	if len(result) < 32 {
		return false, errors.New("isSignerSlashed: short result")
	}
	return result[len(result)-1] != 0, nil
}

// getEligibleValidatorsView calls getEligibleValidators() and decodes the tuple[] result.
// Returns validators with VotingPower in units (divided by 1e18).
func getEligibleValidatorsView(syscall rules.SystemCall, validatorContract accounts.Address) ([]*Validator, error) {
	result, err := syscall(validatorContract, selGetEligibleVals)
	if err != nil {
		return nil, err
	}
	// ABI: tuple[] return is offset(32) + count(32) + N*(address_padded(32) + uint256(32))
	if len(result) < 64 {
		return nil, errors.New("getEligibleValidators: result too short")
	}
	count := new(big.Int).SetBytes(result[32:64]).Uint64()
	if count == 0 {
		return nil, nil
	}
	if len(result) < int(64+count*64) {
		return nil, errors.New("getEligibleValidators: result truncated")
	}
	validators := make([]*Validator, count)
	e18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	for i := uint64(0); i < count; i++ {
		offset := 64 + i*64
		addrBytes := result[offset+12 : offset+32]
		powerBytes := result[offset+32 : offset+64]
		powerWei := new(big.Int).SetBytes(powerBytes)
		power := new(big.Int).Div(powerWei, e18)
		validators[i] = &Validator{
			Address:     common.BytesToAddress(addrBytes),
			VotingPower: power,
		}
	}
	return validators, nil
}

// getValidatorsAndContractsView calls getValidators(uint256) and returns the validator list
// and system contracts. For Basel it also resolves stakeManagerStorage and superNode.
func (c *Clique) getValidatorsAndContractsView(
	syscall rules.SystemCall,
	validatorContract accounts.Address,
	blockNumber uint64,
) ([]*Validator, *SystemContracts, error) {
	blockNumBig := new(big.Int).SetUint64(blockNumber)
	calldata := make([]byte, 36)
	copy(calldata[:4], selGetValidators)
	copy(calldata[4:], abiPadUint256(blockNumBig))

	result, err := syscall(validatorContract, calldata)
	if err != nil {
		return nil, nil, fmt.Errorf("getValidators: %w", err)
	}
	// ABI: (address[], uint256[], address[3])
	// First 96 bytes: [offsetAddr(32), offsetPow(32), contracts[3] inline (3*32)]
	if len(result) < 96 {
		return nil, nil, errors.New("getValidators: result too short")
	}

	// Decode contracts[3] — inline array at offset 64
	// Each address is right-aligned in a 32-byte word
	var contracts [3]common.Address
	for i := 0; i < 3; i++ {
		base := 64 + i*32
		if len(result) < base+32 {
			return nil, nil, errors.New("getValidators: contracts truncated")
		}
		contracts[i] = common.BytesToAddress(result[base+12 : base+32])
	}

	// Decode address[] using the offset in result[0:32]
	addrOffset := new(big.Int).SetBytes(result[0:32]).Uint64()
	if len(result) < int(addrOffset)+32 {
		return nil, nil, errors.New("getValidators: addr array out of bounds")
	}
	addrCount := new(big.Int).SetBytes(result[addrOffset : addrOffset+32]).Uint64()
	if len(result) < int(addrOffset)+32+int(addrCount)*32 {
		return nil, nil, errors.New("getValidators: addr array truncated")
	}

	// Decode uint256[] using the offset in result[32:64]
	powOffset := new(big.Int).SetBytes(result[32:64]).Uint64()
	if len(result) < int(powOffset)+32 {
		return nil, nil, errors.New("getValidators: pow array out of bounds")
	}
	powCount := new(big.Int).SetBytes(result[powOffset : powOffset+32]).Uint64()
	if powCount != addrCount {
		return nil, nil, errors.New("getValidators: addr/pow count mismatch")
	}
	if len(result) < int(powOffset)+32+int(powCount)*32 {
		return nil, nil, errors.New("getValidators: pow array truncated")
	}

	validators := make([]*Validator, addrCount)
	for i := uint64(0); i < addrCount; i++ {
		addrBase := addrOffset + 32 + i*32
		addr := common.BytesToAddress(result[addrBase+12 : addrBase+32])
		powBase := powOffset + 32 + i*32
		power := new(big.Int).SetBytes(result[powBase : powBase+32])
		validators[i] = &Validator{Address: addr, VotingPower: power}
	}

	sc := &SystemContracts{
		StakeManager: contracts[0],
		SlashManager: contracts[1],
		OfficialNode: contracts[2],
	}

	// From Zurich the super node is the one getValidators returns. The
	// contract switches it two blocks before the valid block of a change,
	// which is the state the header closing the span is built on, so the
	// snapshot adopts the new super node in the span SlashManager starts to
	// accept it. superNode() below returns the new one right after the
	// change: with a valid block two spans ahead that left one span in which
	// neither super node could seal a backup block.
	if blockNumber > 0 && c.ChainConfig.IsZurich(blockNumber-1) {
		sc.SuperNode = contracts[2]
		return validators, sc, nil
	}

	if c.ChainConfig.IsBasel(blockNumber) {
		// Get stakeManagerStorage address, then call superNode() on it.
		smStorageResult, err := syscall(validatorContract, selStakeMgrStorage)
		if err != nil {
			return nil, nil, fmt.Errorf("stakeManagerStorage: %w", err)
		}
		if len(smStorageResult) < 32 {
			return nil, nil, errors.New("stakeManagerStorage: short result")
		}
		smStorageAddr := accounts.InternAddress(common.BytesToAddress(smStorageResult[12:32]))

		superNodeResult, err := syscall(smStorageAddr, selSuperNode)
		if err != nil {
			return nil, nil, fmt.Errorf("superNode: %w", err)
		}
		if len(superNodeResult) < 32 {
			return nil, nil, errors.New("superNode: short result")
		}
		sc.SuperNode = common.BytesToAddress(superNodeResult[12:32])
	}

	return validators, sc, nil
}

// selectNextValidatorSet uses weighted-random selection seeded by the confirm
// block hash to produce a MinimalVal list of length span.
func (c *Clique) selectNextValidatorSet(confirmHeader *types.Header, blockNumber uint64, syscall rules.SystemCall) ([]MinimalVal, error) {
	seedBytes := confirmHeader.Hash().Bytes()
	seed := int64(binary.BigEndian.Uint64(seedBytes[:8]))
	r := rand.New(rand.NewSource(seed)) //nolint:gosec

	validatorContractAddr := c.ChainConfig.Clique.ValidatorContract
	if c.ChainConfig.IsChaophrayaBangkok(blockNumber) {
		validatorContractAddr = c.ChainConfig.Clique.ValidatorContractV2
	}
	validatorContract := accounts.InternAddress(validatorContractAddr)
	validators, err := getEligibleValidatorsView(syscall, validatorContract)
	if err != nil {
		return nil, fmt.Errorf("getEligibleValidators: %w", err)
	}

	votingPower := make([]uint64, len(validators))
	for i, v := range validators {
		votingPower[i] = v.VotingPower.Uint64()
	}
	weightedRanges, totalVotingPower := createWeightedRanges(votingPower)

	span := c.ChainConfig.Clique.Span
	selected := make([]MinimalVal, span)
	for i := uint64(0); i < span; i++ {
		targetWeight := randomRangeInclusive(1, totalVotingPower, r)
		idx := binarySearch(weightedRanges, targetWeight)
		selected[i] = MinimalVal{
			Signer:      validators[idx].Address,
			VotingPower: validators[idx].VotingPower.Uint64(),
		}
	}
	return selected, nil
}

func createWeightedRanges(weights []uint64) ([]uint64, uint64) {
	ranges := make([]uint64, len(weights))
	total := uint64(0)
	for i, w := range weights {
		total += w
		ranges[i] = total
	}
	return ranges, total
}

func randomRangeInclusive(min, max uint64, r *rand.Rand) uint64 {
	if max <= min {
		return min
	}
	return min + uint64(r.Int63n(int64(max-min+1)))
}

func binarySearch(array []uint64, search uint64) int {
	left, right := 0, len(array)-1
	for left < right {
		mid := (left + right) / 2
		if array[mid] < search {
			left = mid + 1
		} else {
			right = mid
		}
	}
	return left
}

// ABI encoding helpers

func abiPadAddress(addr common.Address) []byte {
	b := make([]byte, 32)
	copy(b[12:], addr[:])
	return b
}

func abiPadUint256(n *big.Int) []byte {
	b := make([]byte, 32)
	nb := n.Bytes()
	copy(b[32-len(nb):], nb)
	return b
}

// abiEncodeBytes encodes a bytes parameter: offset(32) + length(32) + data padded to 32-byte boundary.
func abiEncodeBytes(data []byte) []byte {
	padLen := (len(data) + 31) / 32 * 32
	result := make([]byte, 32+32+padLen)
	result[31] = 32
	lb := new(big.Int).SetInt64(int64(len(data))).Bytes()
	copy(result[64-len(lb):64], lb)
	copy(result[64:], data)
	return result
}

// penaltyAfterBackupBlock reports whether the block after parent carries the 2s
// penalty from Zurich on: parent is an out-of-turn super-node block and its
// in-turn signer had not been slashed earlier in the same span, so parent is
// the block that carried the slash. The earlier slash is read from the headers
// of the span rather than from the state: Prepare only has the state after the
// parent, in which the mark set by the parent itself is already visible.
// Unlike before Zurich the first block of a span is penalised too; the parent's
// in-turn signer then comes from the snapshot before it, because the snapshot
// at a span end already holds the next span's validator set.
func (c *Clique) penaltyAfterBackupBlock(chain rules.ChainHeaderReader, snap *Snapshot, parent *types.Header) bool {
	if parent.Coinbase != snap.SystemContracts.SuperNode || !isNoturnDifficulty(parent.Difficulty) {
		return false
	}
	number := parent.Number.Uint64()
	inturnSnap := snap
	if isSpanFirstBlock(c.ChainConfig, number+1) {
		s, err := c.Snapshot(chain, number-1, parent.ParentHash, nil)
		if err != nil {
			return false
		}
		inturnSnap = s
	}
	signer := inturnSnap.getInturnSigner(number)
	spanStart := number - number%c.ChainConfig.Clique.Span
	h := parent
	for m := number; m > spanStart && m > 0; m-- {
		h = chain.GetHeader(h.ParentHash, m-1)
		if h == nil {
			return false
		}
		if h.Coinbase == snap.SystemContracts.SuperNode && isNoturnDifficulty(h.Difficulty) && inturnSnap.getInturnSigner(m-1) == signer {
			return false // slashed earlier in this span, parent carried no new slash
		}
	}
	return true
}

// waitForCompetingBlock polls the canonical chain for a block at number until one
// appears, until passes, or stop is closed. It reports whether a block was found
// and whether the wait was cut short by stop.
func waitForCompetingBlock(chain rules.ChainHeaderReader, number uint64, until time.Time, poll time.Duration, stop <-chan struct{}) (found bool, stopped bool) {
	deadline := time.NewTimer(time.Until(until))
	defer deadline.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if chain.GetHeaderByNumber(number) != nil {
			return true, false
		}
		select {
		case <-stop:
			return false, true
		case <-deadline.C:
			return chain.GetHeaderByNumber(number) != nil, false
		case <-ticker.C:
		}
	}
}
