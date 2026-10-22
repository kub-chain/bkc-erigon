// Copyright 2021 The go-ethereum Authors
// (original work)
// Copyright 2024 The Erigon Authors
// (modifications)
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

package misc

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/holiman/uint256"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/db/kv"
	"github.com/erigontech/erigon/db/rawdb"
	"github.com/erigontech/erigon/db/services"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/polygon/bor/borcfg"
)

// BaseFeeParams are the inputs of the EIP-1559 base fee computation that some
// chains make configurable. Ethereum uses fixed values; BKC's KIP-1559 reads them
// from its StakeManager contract every block.
type BaseFeeParams struct {
	// ElasticityMultiplier is in per-mille: gas target = gasLimit * 1000 / elasticity.
	ElasticityMultiplier     uint64
	BaseFeeChangeDenominator uint64
	// InitialBaseFee is the base fee of the first EIP-1559 block.
	InitialBaseFee *uint256.Int
	// MinBaseFee is the floor the base fee never falls below. nil means no floor.
	MinBaseFee *uint256.Int
}

// UsesKIP1559 reports whether the chain prices blocks with BKC's KIP-1559 rules
// instead of Ethereum's. Every BKC network carries a Chaophraya block; no other
// clique chain does.
func UsesKIP1559(config *chain.Config) bool {
	return config.Clique != nil && config.ChaophrayaBlock != nil
}

// DefaultBaseFeeParams returns the base fee parameters a chain uses when nothing
// overrides them. For BKC these are the values the London fork seeds on chain, so
// they are exact until governance changes them.
func DefaultBaseFeeParams(config *chain.Config, parentNumber uint64) BaseFeeParams {
	if UsesKIP1559(config) {
		return BaseFeeParams{
			ElasticityMultiplier:     params.ElasticityMultiplier,
			BaseFeeChangeDenominator: params.BaseFeeChangeDenominator,
			InitialBaseFee:           uint256.NewInt(params.InitialBaseFee),
			MinBaseFee:               uint256.NewInt(params.InitialBaseFee),
		}
	}
	return BaseFeeParams{
		ElasticityMultiplier:     params.ElasticityMultiplier,
		BaseFeeChangeDenominator: getBaseFeeChangeDenominator(config.Bor, parentNumber),
		InitialBaseFee:           uint256.NewInt(params.InitialBaseFee),
	}
}

// VerifyEip1559Header verifies some header attributes which were changed in EIP-1559,
// - gas limit check
// - basefee check
func VerifyEip1559Header(config *chain.Config, parent, header *types.Header, skipGasLimit bool) error {
	return VerifyEip1559HeaderWithParams(config, parent, header, DefaultBaseFeeParams(config, parent.Number.Uint64()), skipGasLimit)
}

// VerifyEip1559HeaderWithParams is VerifyEip1559Header with explicit base fee parameters.
func VerifyEip1559HeaderWithParams(config *chain.Config, parent, header *types.Header, p BaseFeeParams, skipGasLimit bool) error {
	if !skipGasLimit {
		// Verify that the gas limit remains within allowed bounds.
		//
		// Neither the fork nor a governance change of the elasticity rescales the
		// gas limit: only the gas target (gasLimit * 1000 / elasticity) moves.
		// Upstream multiplies the parent's limit by the elasticity at the fork to
		// keep the target continuous; on BKC that would grow block capacity by the
		// elasticity instead, 25% at 1250.
		if err := VerifyGaslimit(parent.GasLimit, header.GasLimit); err != nil {
			return err
		}
	}
	// Verify the header is not malformed
	if header.BaseFee == nil {
		return errors.New("header is missing baseFee")
	}
	// Verify the baseFee is correct based on the parent header.
	expectedBaseFee := CalcBaseFeeWithParams(config, parent, p)
	if header.BaseFee.Cmp(expectedBaseFee) != 0 {
		return fmt.Errorf("invalid baseFee: have %s, want %s, parentBaseFee %s, parentGasUsed %d",
			header.BaseFee, expectedBaseFee, parent.BaseFee, parent.GasUsed)
	}
	return nil
}

var Eip1559FeeCalculator eip1559Calculator

// NewEip1559FeeCalculator returns a txpool fee calculator that prices the pending
// block with the engine's on-chain parameters when it has any (see
// BaseFeeParamsSource). engine and blockReader may be nil.
func NewEip1559FeeCalculator(engine any, blockReader services.FullBlockReader) eip1559Calculator {
	return eip1559Calculator{engine: engine, blockReader: blockReader}
}

type eip1559Calculator struct {
	engine      any
	blockReader services.FullBlockReader
}

func (f eip1559Calculator) CurrentFees(chainConfig *chain.Config, db kv.Getter) (baseFee, blobFee, minBlobGasPrice, blockGasLimit uint64, err error) {
	hash := rawdb.ReadHeadHeaderHash(db)

	if hash == (common.Hash{}) {
		return 0, 0, 0, 0, errors.New("can't get head header hash")
	}

	currentHeader, err := rawdb.ReadHeaderByHash(db, hash)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if currentHeader == nil {
		return 0, 0, 0, 0, nil
	}

	if chainConfig != nil {
		if currentHeader.BaseFee != nil {
			tx, _ := db.(kv.TemporalTx) // nil: the engine only uses what it already recorded
			baseFee = CalcBaseFeeFor(context.Background(), chainConfig, f.engine, tx, f.blockReader, currentHeader).Uint64()
		}

		if currentHeader.ExcessBlobGas != nil {
			nextBlockTime := currentHeader.Time + chainConfig.SecondsPerSlot()
			excessBlobGas := CalcExcessBlobGas(chainConfig, currentHeader, nextBlockTime)
			b, err := GetBlobGasPrice(chainConfig, excessBlobGas, nextBlockTime)
			if err != nil {
				return 0, 0, 0, 0, err
			}
			blobFee = b.Uint64()
		}
	}

	minBlobGasPrice = chainConfig.GetMinBlobGasPrice()

	return baseFee, blobFee, minBlobGasPrice, currentHeader.GasLimit, nil
}

// BaseFeeParamsSource is implemented by engines whose EIP-1559 parameters live in
// contract state and can change on chain (BKC clique, KIP-1559). Callers pricing a
// block outside execution (txpool, RPC, block building) use it through
// CalcBaseFeeFor instead of the chain defaults.
type BaseFeeParamsSource interface {
	// NextBaseFeeParams returns the parameters the child of parent is priced with.
	// tx and blockReader let the engine read contract state when it has no record
	// of its own; either may be nil. ok is false when the parameters are unknown,
	// and the chain defaults apply.
	NextBaseFeeParams(ctx context.Context, tx kv.TemporalTx, blockReader services.FullBlockReader, parent *types.Header) (p BaseFeeParams, ok bool)
}

// CalcBaseFeeFor is CalcBaseFee priced with the engine's on-chain parameters when
// the engine provides them (see BaseFeeParamsSource), else the chain defaults.
func CalcBaseFeeFor(ctx context.Context, config *chain.Config, engine any, tx kv.TemporalTx, blockReader services.FullBlockReader, parent *types.Header) *uint256.Int {
	if src, ok := engine.(BaseFeeParamsSource); ok && src != nil {
		if p, ok := src.NextBaseFeeParams(ctx, tx, blockReader, parent); ok {
			return CalcBaseFeeWithParams(config, parent, p)
		}
	}
	return CalcBaseFee(config, parent)
}

// CalcBaseFee calculates the basefee of the header.
func CalcBaseFee(config *chain.Config, parent *types.Header) *uint256.Int {
	return CalcBaseFeeWithParams(config, parent, DefaultBaseFeeParams(config, parent.Number.Uint64()))
}

// CalcBaseFeeWithParams is CalcBaseFee with explicit base fee parameters.
func CalcBaseFeeWithParams(config *chain.Config, parent *types.Header, p BaseFeeParams) *uint256.Int {
	// If the current block is the first EIP-1559 block, return the InitialBaseFee.
	if !config.IsLondon(parent.Number.Uint64()) {
		return new(uint256.Int).Set(p.InitialBaseFee)
	}
	// KIP-1559: when governance changes the base fee floor, the block that first
	// carries the new floor starts from it directly instead of moving towards it
	// at 1/denominator per block. The parent's floor is in its extra-data vanity
	// [0:16] (see clique Prepare).
	if UsesKIP1559(config) && p.MinBaseFee != nil && len(parent.Extra) >= 16 {
		if parentFloor := new(uint256.Int).SetBytes(parent.Extra[:16]); !parentFloor.IsZero() && !parentFloor.Eq(p.MinBaseFee) {
			return new(uint256.Int).Set(p.MinBaseFee)
		}
	}

	var (
		parentGasTarget          = GasTarget(parent.GasLimit, p.ElasticityMultiplier)
		parentGasTargetU256      = uint256.NewInt(parentGasTarget)
		baseFeeChangeDenominator = uint256.NewInt(p.BaseFeeChangeDenominator)
	)
	// If the parent gasUsed is the same as the target, the baseFee remains unchanged.
	if parent.GasUsed == parentGasTarget {
		return new(uint256.Int).Set(parent.BaseFee)
	}
	if parent.GasUsed > parentGasTarget {
		// If the parent block used more gas than its target, the baseFee should increase.
		gasUsedDelta := uint256.NewInt(parent.GasUsed - parentGasTarget)
		x := new(uint256.Int).Mul(parent.BaseFee, gasUsedDelta)
		y := x.Div(x, parentGasTargetU256)
		baseFeeDelta := x.Div(y, baseFeeChangeDenominator)
		if baseFeeDelta.IsZero() {
			baseFeeDelta.SetUint64(1)
		}
		return applyMinBaseFee(x.Add(parent.BaseFee, baseFeeDelta), p.MinBaseFee)
	} else {
		// Otherwise if the parent block used less gas than its target, the baseFee should decrease.
		gasUsedDelta := uint256.NewInt(parentGasTarget - parent.GasUsed)
		x := new(uint256.Int).Mul(parent.BaseFee, gasUsedDelta)
		y := x.Div(x, parentGasTargetU256)
		baseFeeDelta := x.Div(y, baseFeeChangeDenominator)

		x, overflow := x.SubOverflow(parent.BaseFee, baseFeeDelta)
		if overflow {
			return applyMinBaseFee(new(uint256.Int), p.MinBaseFee)
		}
		return applyMinBaseFee(x, p.MinBaseFee)
	}
}

// GasTarget returns the gas target of a block with the given gas limit, for an
// elasticity in per-mille: gasLimit * 1000 / elasticity, rounded down.
//
// The elasticity comes from a header's vanity or from the contract, so it is
// not trusted to be in range. A zero elasticity takes the default, a target
// that does not fit in a uint64 saturates, and the target is never below 1:
// CalcBaseFee divides by it.
func GasTarget(gasLimit, elasticity uint64) uint64 {
	if elasticity == 0 {
		elasticity = params.ElasticityMultiplier
	}
	target := new(uint256.Int).SetUint64(gasLimit)
	target.Mul(target, uint256.NewInt(params.ElasticityMultiplierDenominator))
	target.Div(target, uint256.NewInt(elasticity))
	if !target.IsUint64() {
		return math.MaxUint64
	}
	return max(target.Uint64(), 1)
}

// applyMinBaseFee raises baseFee to floor when a floor is set.
func applyMinBaseFee(baseFee, floor *uint256.Int) *uint256.Int {
	if floor != nil && baseFee.Lt(floor) {
		return new(uint256.Int).Set(floor)
	}
	return baseFee
}

func getBaseFeeChangeDenominator(borConfig chain.BorConfig, number uint64) uint64 {
	// If we're running bor based chain post delhi hardfork, return the new value
	if borConfig, ok := borConfig.(*borcfg.BorConfig); ok {
		switch {
		case borConfig.IsBhilai(number):
			return params.BaseFeeChangeDenominatorPostBhilai
		case borConfig.IsDelhi(number):
			return params.BaseFeeChangeDenominatorPostDelhi
		}
	}

	// Return the original once for other chains and pre-fork cases
	return params.BaseFeeChangeDenominator
}
