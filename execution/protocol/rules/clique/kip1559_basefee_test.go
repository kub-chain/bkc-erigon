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
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/db/datadir"
	"github.com/erigontech/erigon/db/kv"
	"github.com/erigontech/erigon/db/kv/temporal/temporaltest"
	"github.com/erigontech/erigon/execution/protocol/misc"
	"github.com/erigontech/erigon/execution/stagedsync/stages"
	"github.com/erigontech/erigon/execution/types"
)

// TestNextBaseFeeParams covers pricing outside execution (txpool, RPC, block
// building): the Finalize record is used when present, and without a record or
// any state to read, the engine reports "unknown" so callers fall back to the
// chain defaults.
func TestNextBaseFeeParams(t *testing.T) {
	ctx := context.Background()
	c := newLondonTestEngine(t, 10)
	parent := &types.Header{
		Number:   *uint256.NewInt(20),
		GasLimit: 30_000_000,
		GasUsed:  10_000_000,
		BaseFee:  uint256.NewInt(50_000_000_000),
	}

	// Nothing recorded, no state to read: unknown.
	_, ok := c.NextBaseFeeParams(ctx, nil, nil, parent)
	require.False(t, ok)
	// ...so CalcBaseFeeFor prices with the defaults: elasticity 1250, denominator
	// 100, floor 30 gwei. Target 24M, used 10M: 50 gwei - 50*(14/24)/100 gwei.
	require.Equal(t, uint64(49_708_333_334), misc.CalcBaseFeeFor(ctx, c.ChainConfig, c, nil, nil, parent).Uint64())

	// Governance raised the floor to 60 gwei and lowered the denominator to 10:
	// the record Finalize(parent) made is what the child is priced with.
	c.kip1559ParamsCache.Add(parent.Hash(), kip1559Read{
		baseFee: big.NewInt(60_000_000_000),
		denom:   big.NewInt(10),
	})
	p, ok := c.NextBaseFeeParams(ctx, nil, nil, parent)
	require.True(t, ok)
	require.Equal(t, uint64(60_000_000_000), p.MinBaseFee.Uint64())
	require.Equal(t, uint64(10), p.BaseFeeChangeDenominator)
	// 50 - 50*(14/24)/10 = 47.08 gwei, lifted to the 60 gwei floor.
	require.Equal(t, uint64(60_000_000_000), misc.CalcBaseFeeFor(ctx, c.ChainConfig, c, nil, nil, parent).Uint64())
	// CalcBaseFee alone still uses the defaults: the reason callers need CalcBaseFeeFor.
	require.Equal(t, uint64(49_708_333_334), misc.CalcBaseFee(c.ChainConfig, parent).Uint64())
}

// TestNextBaseFeeParamsNonKIPChain: a clique chain without KIP-1559 has no
// on-chain parameters, so the engine never overrides the defaults.
func TestNextBaseFeeParamsNonKIPChain(t *testing.T) {
	c := newLondonTestEngine(t, 10)
	c.ChainConfig.ChaophrayaBlock = nil // not a BKC chain
	parent := &types.Header{Number: *uint256.NewInt(20), GasLimit: 30_000_000, BaseFee: uint256.NewInt(1)}
	c.kip1559ParamsCache.Add(parent.Hash(), kip1559Read{baseFee: big.NewInt(60_000_000_000)})
	_, ok := c.NextBaseFeeParams(context.Background(), nil, nil, parent)
	require.False(t, ok)
}

// TestCalcBaseFeeForOtherEngines: engines that are not a BaseFeeParamsSource, and
// a nil engine, price exactly like CalcBaseFee.
func TestCalcBaseFeeForOtherEngines(t *testing.T) {
	c := newLondonTestEngine(t, 10)
	parent := &types.Header{Number: *uint256.NewInt(20), GasLimit: 30_000_000, GasUsed: 10_000_000, BaseFee: uint256.NewInt(50_000_000_000)}
	want := misc.CalcBaseFee(c.ChainConfig, parent).Uint64()
	require.Equal(t, want, misc.CalcBaseFeeFor(context.Background(), c.ChainConfig, nil, nil, nil, parent).Uint64())
	require.Equal(t, want, misc.CalcBaseFeeFor(context.Background(), c.ChainConfig, struct{}{}, nil, nil, parent).Uint64())
}

// TestReadKIP1559ParamsAtNeedsExecutedBlock: while the header stage runs ahead of
// execution, the post-state of the head header does not exist yet. The on-demand
// read must refuse rather than record the latest executed state under that header,
// which would reject the next valid header and stay cached.
func TestReadKIP1559ParamsAtNeedsExecutedBlock(t *testing.T) {
	ctx := context.Background()
	c := newLondonTestEngine(t, 10)
	db := temporaltest.NewTestDB(t, datadir.New(t.TempDir()))
	require.NoError(t, db.Update(ctx, func(tx kv.RwTx) error {
		return stages.SaveStageProgress(tx, stages.Execution, 19)
	}))
	tx, err := db.BeginTemporalRo(ctx)
	require.NoError(t, err)
	defer tx.Rollback()

	parent := &types.Header{Number: *uint256.NewInt(20), GasLimit: 30_000_000, BaseFee: uint256.NewInt(1)}
	require.ErrorContains(t, c.readKIP1559ParamsAt(ctx, tx, nil, parent), "not executed yet")
	_, ok := c.kip1559ParamsCache.Peek(parent.Hash())
	require.False(t, ok, "nothing recorded for an unexecuted block")
}
