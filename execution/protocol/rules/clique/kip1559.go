// Copyright 2026 The Erigon Authors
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
	"context"
	"fmt"
	"math/big"

	"github.com/holiman/uint256"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/db/consensuschain"
	"github.com/erigontech/erigon/db/kv"
	"github.com/erigontech/erigon/db/services"
	"github.com/erigontech/erigon/execution/protocol"
	"github.com/erigontech/erigon/execution/protocol/misc"
	"github.com/erigontech/erigon/execution/protocol/rules"
	"github.com/erigontech/erigon/execution/stagedsync/stages"
	"github.com/erigontech/erigon/execution/state"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm"
)

// KIP-1559 view selectors on StakeManagerV4.
var (
	selGetActiveElasticityMultiplier     = crypto.Keccak256([]byte("getActiveElasticityMultiplier()"))[:4]
	selGetActiveBaseFee                  = crypto.Keccak256([]byte("getActiveBaseFee()"))[:4]
	selGetActiveBaseFeeChangeDenominator = crypto.Keccak256([]byte("getActiveBaseFeeChangeDenominator()"))[:4]
)

// kip1559Read holds the raw KIP-1559 values StakeManager returned. A nil field
// means the call failed or returned zero, which geth treats as "use the default"
// for the current block but as "unknown" when it is the previous elasticity.
type kip1559Read struct {
	elasticity *big.Int
	baseFee    *big.Int
	denom      *big.Int
}

// Which state geth prices a block with.
//
// geth's verifyCascadingFields calls GetActive*(ctx, header, ...) for block N,
// and the contract client runs that eth_call at header.ParentHash -- so at the
// post-state of N-1, with N-1 as the EVM block context. The previous
// elasticity comes from GetActive*(ctx, parent), i.e. the post-state of N-2.
// Block building (EIP1559Config) reads the same state for the block it builds.
//
// A header verifier here has no state at all, but Finalize of block B runs on
// the post-state of B. So Finalize(B) performs exactly the reads geth will use
// to verify B+1, and records them under B's hash. Verifying N then looks up the
// read recorded under N-1 and the previous elasticity under N-2.
//
// The record only exists for blocks this node executed. After a restart, or
// while the header stage runs ahead of execution during bulk sync, it is
// missing, and the verifier falls back to the state-free checks rather than
// guess: guessing is what geth's 6a5682b58 shows splits the chain.
//
// StakeManager is taken from snapshot(B), which is the snapshot geth uses when
// verifying B+1. The previous elasticity recorded under N-2 used snapshot(N-2)
// where geth uses snapshot(N-1); the two only differ if header N-1 announces a
// new StakeManager address.

// recordKIP1559Params performs the KIP-1559 reads for the block after header and
// stores them under header's hash. st must be the post-state of header, read with
// header as the EVM block context, as geth's eth_call at header's hash does.
func (c *Clique) recordKIP1559Params(chain rules.ChainHeaderReader, header *types.Header, st *state.IntraBlockState, syscall rules.SysCallCustom) {
	number := header.Number.Uint64()
	// Only BKC chains, and only blocks whose record a London header will consume:
	// verifying N reads the records under N-1 and N-2.
	if !misc.UsesKIP1559(c.ChainConfig) || c.ChainConfig.LondonBlock == nil || number+2 < c.ChainConfig.LondonBlock.Uint64() || number == 0 {
		return
	}
	hash := header.Hash()
	if _, ok := c.kip1559ParamsCache.Peek(hash); ok {
		return
	}
	snap, err := c.Snapshot(chain, number, hash, []*types.Header{header})
	if err != nil {
		c.logger.Debug("[Clique] KIP-1559: snapshot failed, not recording", "number", number, "err", err)
		return
	}

	var read kip1559Read
	if stakeManager := snap.SystemContracts.StakeManager; stakeManager != (common.Address{}) {
		read.elasticity = readPositive(syscall, stakeManager, selGetActiveElasticityMultiplier, st, header)
		read.baseFee = readPositive(syscall, stakeManager, selGetActiveBaseFee, st, header)
		read.denom = readPositive(syscall, stakeManager, selGetActiveBaseFeeChangeDenominator, st, header)
	}
	// From the London block on, StakeManager always has the KIP-1559 params, so a
	// missing value is a read that failed, not a default. Caching it would make the
	// verifier price the next block with the chain defaults and reject a valid
	// header until restart; leave the record out so the check falls back to the
	// state-free one, and a later read can fill it in.
	if number >= c.ChainConfig.LondonBlock.Uint64() && (read.elasticity == nil || read.baseFee == nil || read.denom == nil) {
		c.logger.Warn("[Clique] KIP-1559: params read failed, not recording", "number", number,
			"elasticity", read.elasticity, "baseFee", read.baseFee, "denom", read.denom)
		return
	}
	c.kip1559ParamsCache.Add(hash, read)
}

// recordKIP1559ParamsAtEnd records the reads for the child of header from the
// block's post-state. Finalize calls it once every transaction of header, system
// transactions included, has been applied. The reads are const calls, so they leave
// st as they found it.
func (c *Clique) recordKIP1559ParamsAtEnd(chain rules.ChainHeaderReader, header *types.Header, st *state.IntraBlockState) {
	syscall := func(contract accounts.Address, data []byte, ibs *state.IntraBlockState, h *types.Header, constCall bool) ([]byte, error) {
		return protocol.SysCallContract(contract, data, c.ChainConfig, ibs, h, c, true, vm.Config{})
	}
	c.recordKIP1559Params(chain, header, st, syscall)
}

// readPositive returns the view's result, or nil when the call failed or returned
// zero. A revert is deterministic -- before London the method does not exist --
// and geth's err == nil && Sign() > 0 guards treat both cases the same way.
func readPositive(syscall rules.SysCallCustom, contract common.Address, selector []byte, st *state.IntraBlockState, header *types.Header) *big.Int {
	v, err := cliqueReadBigInt(syscall, contract, selector, st, header)
	if err != nil || v.Sign() <= 0 {
		return nil
	}
	return v
}

// kip1559Params returns the parameters geth verifies the child of parent with, as
// Finalize(parent) recorded them.
// ok is false when this node did not record them. prevKnown is false when the
// previous elasticity is unknown, in which case the gas limit cannot be checked
// across a governance change of the elasticity.
func (c *Clique) kip1559Params(parent *types.Header) (p misc.BaseFeeParams, prevKnown bool, ok bool) {
	read, ok := c.kip1559ParamsCache.Get(parent.Hash())
	if !ok {
		return misc.BaseFeeParams{}, false, false
	}
	p = misc.DefaultBaseFeeParams(c.ChainConfig, parent.Number.Uint64())
	if read.elasticity != nil {
		p.ElasticityMultiplier = read.elasticity.Uint64()
	}
	if read.baseFee != nil {
		fee, overflow := uint256.FromBig(read.baseFee)
		if !overflow {
			// geth uses the one value both as the base fee of the fork block and as
			// the floor afterwards.
			p.InitialBaseFee = fee
			p.MinBaseFee = fee
		}
	}
	if read.denom != nil {
		p.BaseFeeChangeDenominator = read.denom.Uint64()
	}

	prev, prevKnown := c.kip1559ParamsCache.Get(parent.ParentHash)
	if prevKnown && prev.elasticity != nil {
		p.PrevElasticityMultiplier = prev.elasticity.Uint64()
	}
	return p, prevKnown, true
}

var _ misc.BaseFeeParamsSource = (*Clique)(nil)

// NextBaseFeeParams implements misc.BaseFeeParamsSource: the KIP-1559 parameters
// the child of parent is priced with, for pricing outside execution (txpool, RPC,
// block building). The parameters are contract state and change with governance,
// so they are never taken from the chain defaults when they can be read:
//
//   - the record Finalize(parent) made, when this node executed parent (cheap,
//     always present at the tip);
//   - otherwise the same reads made on demand against the post-state of parent, e.g. after a restart, in a standalone rpcdaemon, or for a block that
//     fell out of the record cache. The result is recorded for the next caller.
//
// ok is false only when neither is possible (no state given, or history pruned).
func (c *Clique) NextBaseFeeParams(ctx context.Context, tx kv.TemporalTx, blockReader services.FullBlockReader, parent *types.Header) (misc.BaseFeeParams, bool) {
	if !misc.UsesKIP1559(c.ChainConfig) {
		return misc.BaseFeeParams{}, false
	}
	if p, _, ok := c.kip1559Params(parent); ok {
		return p, true
	}
	if tx == nil || blockReader == nil {
		return misc.BaseFeeParams{}, false
	}
	if err := c.readKIP1559ParamsAt(ctx, tx, blockReader, parent); err != nil {
		c.logger.Debug("[Clique] KIP-1559: on-demand read failed, using defaults", "number", parent.Number.Uint64(), "err", err)
		return misc.BaseFeeParams{}, false
	}
	p, _, ok := c.kip1559Params(parent)
	return p, ok
}

// readKIP1559ParamsAt makes the reads Finalize(parent) would have made -- on the
// post-state of parent, which is the state right after parent's last txNum -- and
// records them under parent's hash.
func (c *Clique) readKIP1559ParamsAt(ctx context.Context, tx kv.TemporalTx, blockReader services.FullBlockReader, parent *types.Header) error {
	// The post-state of parent exists only once parent is executed. While the header
	// stage runs ahead of execution, the history reader would return the latest
	// executed state instead, and a record made from it would wrongly price the child
	// of parent and stay cached even after execution catches up.
	executed, err := stages.GetStageProgress(tx, stages.Execution)
	if err != nil {
		return err
	}
	if parent.Number.Uint64() > executed {
		return fmt.Errorf("block %d not executed yet, execution at %d", parent.Number.Uint64(), executed)
	}
	maxTxNum, err := blockReader.TxnumReader().Max(ctx, tx, parent.Number.Uint64())
	if err != nil {
		return err
	}
	if minHistory := state.StateHistoryStartTxNum(tx); maxTxNum+1 < minHistory {
		return state.PrunedError
	}
	st := state.New(state.NewHistoryReaderV3(tx, maxTxNum+1))
	syscall := func(contract accounts.Address, data []byte, ibs *state.IntraBlockState, h *types.Header, constCall bool) ([]byte, error) {
		return protocol.SysCallContract(contract, data, c.ChainConfig, ibs, h, c, constCall, vm.Config{})
	}
	chain := consensuschain.NewReader(c.ChainConfig, tx, blockReader, c.logger)
	c.recordKIP1559Params(chain, parent, st, syscall)
	return nil
}
