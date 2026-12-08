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

package shards

import (
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/node/gointerfaces"
	"github.com/erigontech/erigon/node/gointerfaces/remoteproto"
)

func TestRecentReceipts(t *testing.T) {
	t.Parallel()
	t.Run("Evict", func(t *testing.T) {
		e := NewRecentReceipts(3)
		e.Add(types.Receipts{{BlockNumber: uint256.NewInt(1)}}, []types.Transaction{}, nil)
		e.Add(types.Receipts{{BlockNumber: uint256.NewInt(11)}}, []types.Transaction{}, nil)
		e.Add(types.Receipts{{BlockNumber: uint256.NewInt(21)}}, []types.Transaction{}, nil)
		require.Len(t, e.receipts, 3)

		e.Add(types.Receipts{{BlockNumber: uint256.NewInt(31)}}, []types.Transaction{}, nil)
		require.Len(t, e.receipts, 1)
	})
	t.Run("Nil", func(t *testing.T) {
		e := NewRecentReceipts(3)
		e.Add(types.Receipts{nil, {BlockNumber: uint256.NewInt(1)}}, []types.Transaction{}, nil)
		e.Add(types.Receipts{{BlockNumber: uint256.NewInt(21)}, nil}, []types.Transaction{}, nil)
		e.Add(types.Receipts{nil, nil, {BlockNumber: uint256.NewInt(31)}}, []types.Transaction{}, nil)
		require.Len(t, e.receipts, 3)
	})
	t.Run("Order", func(t *testing.T) {
		e := NewRecentReceipts(3)
		e.Add(types.Receipts{{BlockNumber: uint256.NewInt(1)}}, []types.Transaction{}, nil)
		e.Add(types.Receipts{{BlockNumber: uint256.NewInt(11)}}, []types.Transaction{}, nil)
		e.Add(types.Receipts{{BlockNumber: uint256.NewInt(1)}}, []types.Transaction{}, nil)
		require.Len(t, e.receipts, 2)
		e.Add(types.Receipts{{BlockNumber: uint256.NewInt(11)}}, []types.Transaction{}, nil)
		require.Len(t, e.receipts, 2)
	})
}

// A 1-block reorg where the same tx lands in sibling blocks A and B at the same
// height (seen on KUB: Chainlink submit txs). Subscribers must get A's log as
// removed (with A's hash) and then B's log as not removed (with B's hash).
// Before the fix they got only B's log, flagged removed=true.
func TestRecentReceiptsReorgLogs(t *testing.T) {
	t.Parallel()
	const n = 100
	hashA, hashB := common.Hash{0xaa}, common.Hash{0xbb}
	txHash := common.Hash{0x01}
	receipt := func(blockHash common.Hash) types.Receipts {
		return types.Receipts{{
			BlockNumber: uint256.NewInt(n),
			BlockHash:   blockHash,
			TxHash:      txHash,
			Logs:        []*types.Log{{Address: common.Address{0x54}, Topics: []common.Hash{{0x01, 0x09}}, Index: 0}},
		}}
	}

	ev := NewEvents()
	ch, unsub := ev.AddLogsSubscription()
	defer unsub()
	ev.EmptyLogSubscription(false)

	r := NewRecentReceipts(16)
	r.Add(receipt(hashA), nil, nil)
	r.NotifyLogs(ev, n, n+1)
	first := recvLogs(t, ch)
	require.Len(t, first, 1)
	require.False(t, first[0].Removed)
	require.Equal(t, hashA, common.Hash(gointerfaces.ConvertH256ToHash(first[0].BlockHash)))

	// reorg: unwind to n-1, then block B executes at the same height
	r.Unwind(n - 1)
	r.Add(receipt(hashB), nil, nil)
	r.NotifyLogs(ev, n, n+1)

	batch := recvLogs(t, ch)
	require.Len(t, batch, 2)
	require.True(t, batch[0].Removed)
	require.Equal(t, hashA, common.Hash(gointerfaces.ConvertH256ToHash(batch[0].BlockHash)))
	require.False(t, batch[1].Removed)
	require.Equal(t, hashB, common.Hash(gointerfaces.ConvertH256ToHash(batch[1].BlockHash)))

	// pending removals are sent once only
	r.NotifyLogs(ev, n, n+1)
	again := recvLogs(t, ch)
	require.Len(t, again, 1)
	require.False(t, again[0].Removed)

	// a failed cycle restores the cache: no removed logs for a rolled-back unwind
	restore := r.Snapshot()
	r.Unwind(n - 1)
	restore()
	r.NotifyLogs(ev, n, n+1)
	afterRestore := recvLogs(t, ch)
	require.Len(t, afterRestore, 1)
	require.False(t, afterRestore[0].Removed)
	require.Equal(t, hashB, common.Hash(gointerfaces.ConvertH256ToHash(afterRestore[0].BlockHash)))
}

func recvLogs(t *testing.T, ch chan []*remoteproto.SubscribeLogsReply) []*remoteproto.SubscribeLogsReply {
	t.Helper()
	select {
	case l := <-ch:
		return l
	case <-time.After(time.Second):
		t.Fatal("no logs notification")
		return nil
	}
}
