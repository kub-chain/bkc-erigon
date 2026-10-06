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

package txpool

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/db/datadir"
	"github.com/erigontech/erigon/db/kv"
	"github.com/erigontech/erigon/db/kv/temporal/temporaltest"
	"github.com/erigontech/erigon/db/rawdb"
	"github.com/erigontech/erigon/txnprovider/txpool/txpoolcfg"
)

func setTestHead(t *testing.T, db kv.TemporalRwDB, number uint64) {
	t.Helper()
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		hash := common.BigToHash(common.Big1)
		hash[0] = byte(number)
		hash[1] = byte(number >> 8)
		if err := rawdb.WriteHeaderNumber(tx, hash, number); err != nil {
			return err
		}
		return rawdb.WriteHeadHeaderHash(tx, hash)
	}))
}

// TestTimeForksWaitForLondon: Shanghai and later only start once the head block
// is a London block, as in go-ethereum's pool (head rules, IsShanghai and friends
// require London). BKC sets the fork times to 0 long before its London block.
func TestTimeForksWaitForLondon(t *testing.T) {
	db := temporaltest.NewTestDB(t, datadir.New(t.TempDir()))
	london, zero := uint64(100), uint64(0)
	p := &TxPool{_chainDB: db, londonBlock: &london, shanghaiTime: &zero, cancunTime: &zero, pragueTime: &zero, osakaTime: &zero}

	setTestHead(t, db, 99)
	require.False(t, p.isShanghai(), "head 99: before London")
	require.False(t, p.isCancun())
	require.False(t, p.isPrague(), "no SetCode before London")
	require.False(t, p.isOsaka())
	require.False(t, p.isPostShanghai.Load(), "a gated check must not latch")

	setTestHead(t, db, 100)
	require.True(t, p.isShanghai(), "head 100: the London block")
	require.True(t, p.isCancun())
	require.True(t, p.isPrague())
	require.True(t, p.isOsaka())

	// Without London the chain never enables Shanghai and later, nor does the pool.
	noLondon := &TxPool{_chainDB: db, shanghaiTime: &zero, pragueTime: &zero}
	require.False(t, noLondon.isShanghai())
	require.False(t, noLondon.isPrague())

	// London at genesis: unchanged behaviour, time only.
	atGenesis := &TxPool{_chainDB: db, londonBlock: &zero, shanghaiTime: &zero}
	require.True(t, atGenesis.isShanghai())
}

// TestTxnTypesFollowGeth: typed transactions need Berlin, dynamic-fee ones London,
// at the head block, as go-ethereum's pool requires; legacy ones are always fine.
func TestTxnTypesFollowGeth(t *testing.T) {
	db := temporaltest.NewTestDB(t, datadir.New(t.TempDir()))
	berlin, london := uint64(100), uint64(200)
	p := &TxPool{_chainDB: db, berlinBlock: &berlin, londonBlock: &london}

	setTestHead(t, db, 99)
	require.Equal(t, txpoolcfg.TypeNotActivated, p.validateTx(&TxnSlot{Type: AccessListTxnType}, true, nil), "type 1 before Berlin")
	require.Equal(t, txpoolcfg.TypeNotActivated, p.validateTx(&TxnSlot{Type: DynamicFeeTxnType}, true, nil), "type 2 before Berlin")

	setTestHead(t, db, 100)
	require.NotEqual(t, txpoolcfg.TypeNotActivated, validateTypeOnly(t, p, AccessListTxnType), "type 1 from Berlin")
	require.Equal(t, txpoolcfg.TypeNotActivated, p.validateTx(&TxnSlot{Type: DynamicFeeTxnType}, true, nil), "type 2 before London")

	setTestHead(t, db, 200)
	require.NotEqual(t, txpoolcfg.TypeNotActivated, validateTypeOnly(t, p, DynamicFeeTxnType), "type 2 from London")
}

// validateTypeOnly runs validateTx until it needs sender state, which these tests
// do not set up; reaching that point means the type gate let the tx through.
func validateTypeOnly(t *testing.T, p *TxPool, typ byte) (reason txpoolcfg.DiscardReason) {
	t.Helper()
	defer func() {
		if recover() != nil {
			reason = txpoolcfg.Success
		}
	}()
	return p.validateTx(&TxnSlot{Type: typ, Gas: 21_000}, true, nil)
}
