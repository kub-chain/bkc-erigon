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
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/log/v3"
	"github.com/erigontech/erigon/db/kv/dbcfg"
	"github.com/erigontech/erigon/db/kv/memdb"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/protocol/rules"
	"github.com/erigontech/erigon/execution/state"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
)

// headerChain serves GetHeader from a map; every other method panics via the nil embed.
type headerChain struct {
	rules.ChainHeaderReader
	headers map[common.Hash]*types.Header
}

func (h headerChain) GetHeader(hash common.Hash, _ uint64) *types.Header { return h.headers[hash] }

func historySlot(t *testing.T, st *state.IntraBlockState, num uint64) common.Hash {
	t.Helper()
	slot := common.BytesToHash(uint256.NewInt(num % params.BlockHashHistoryServeWindow).Bytes())
	v, err := st.GetState(params.HistoryStorageAddress, accounts.InternKey(slot))
	require.NoError(t, err)
	return common.Hash(v.Bytes32())
}

func TestApplyPragueBoundary(t *testing.T) {
	const pragueTime = 1000
	cfg := &chain.Config{
		ChainID:     big.NewInt(96),
		LondonBlock: big.NewInt(0),
		PragueTime:  big.NewInt(pragueTime),
		Clique:      &chain.CliqueConfig{Period: 1, Epoch: 300},
	}
	c := New(cfg, memdb.NewTestDB(t, dbcfg.ChainDB), log.New())

	// The period jumps straight over the fork time: 998 -> 1001.
	grand := &types.Header{Number: *uint256.NewInt(8), Time: 997}
	pre := &types.Header{Number: *uint256.NewInt(9), Time: 998, ParentHash: grand.Hash()}
	fork := &types.Header{Number: *uint256.NewInt(10), Time: 1001, ParentHash: pre.Hash()}
	next := &types.Header{Number: *uint256.NewInt(11), Time: 1002, ParentHash: fork.Hash()}
	hc := headerChain{headers: map[common.Hash]*types.Header{grand.Hash(): grand, pre.Hash(): pre, fork.Hash(): fork}}

	st := state.New(state.NewNoopReader())

	// Pre-fork block: nothing happens.
	require.NoError(t, c.applyPrague(cfg, hc, pre, st))
	size, err := st.GetCodeSize(params.HistoryStorageAddress)
	require.NoError(t, err)
	require.Zero(t, size)

	// Boundary block: installs, then writes its parent hash on the same block.
	require.NoError(t, c.applyPrague(cfg, hc, fork, st))
	code, err := st.GetCode(params.HistoryStorageAddress)
	require.NoError(t, err)
	require.Equal(t, params.HistoryStorageCode, code)
	nonce, err := st.GetNonce(params.HistoryStorageAddress)
	require.NoError(t, err)
	require.Equal(t, uint64(1), nonce)
	require.Equal(t, pre.Hash(), historySlot(t, st, 9))

	// Following block: no reinstall, keeps writing.
	require.NoError(t, st.SetNonce(params.HistoryStorageAddress, 7))
	require.NoError(t, c.applyPrague(cfg, hc, next, st))
	nonce, err = st.GetNonce(params.HistoryStorageAddress)
	require.NoError(t, err)
	require.Equal(t, uint64(7), nonce, "only the boundary block installs")
	require.Equal(t, fork.Hash(), historySlot(t, st, 10))
}

func TestApplyPragueRequiresLondon(t *testing.T) {
	cfg := &chain.Config{
		ChainID:    big.NewInt(96),
		PragueTime: big.NewInt(0),
		Clique:     &chain.CliqueConfig{Period: 1, Epoch: 300},
	}
	c := New(cfg, memdb.NewTestDB(t, dbcfg.ChainDB), log.New())
	st := state.New(state.NewNoopReader())
	h := &types.Header{Number: *uint256.NewInt(5), Time: 10}
	// geth's IsPrague requires London; without it nothing is installed or read.
	require.NoError(t, c.applyPrague(cfg, headerChain{}, h, st))
	size, err := st.GetCodeSize(params.HistoryStorageAddress)
	require.NoError(t, err)
	require.Zero(t, size)
}
