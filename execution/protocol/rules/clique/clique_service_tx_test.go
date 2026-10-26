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

package clique_test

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
	"github.com/erigontech/erigon/execution/protocol/rules/clique"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
)

// TestIsServiceTransaction_GatedOnChaophraya pins the free-gas rule for BKC
// system transactions to the Chaophraya fork.
//
// geth only classifies system transactions after its Finalize IsChaophraya
// guard, so before the fork it charges gas for a zero-gas-price coinbase
// transaction like any other. Treating one as free here would consume a
// different amount of block gas and diverge the receipt root.
//
// Initialize is what records the block being executed, so the test drives it
// per block exactly as block execution does. Lausanne and Basel are left unset
// in the config, so Initialize takes neither hardfork branch and never touches
// the state or chain arguments.
func TestIsServiceTransaction_GatedOnChaophraya(t *testing.T) {
	t.Parallel()

	chaophraya := uint64(100)
	cfg := &chain.Config{
		ChainID:         big.NewInt(96),
		ChaophrayaBlock: &chaophraya,
		Clique:          &chain.CliqueConfig{Period: 5, Epoch: 300, Span: 50},
	}
	engine := clique.New(cfg, memdb.NewTestDB(t, dbcfg.ChainDB), log.New())

	coinbaseAddr := common.HexToAddress("0x1111111111111111111111111111111111111111")
	coinbase := accounts.InternAddress(coinbaseAddr)
	stranger := accounts.InternAddress(common.HexToAddress("0x2222222222222222222222222222222222222222"))

	enter := func(blockNum uint64) {
		h := &types.Header{Number: *uint256.NewInt(blockNum), Coinbase: coinbaseAddr}
		require.NoError(t, engine.Initialize(cfg, nil, h, nil, nil, log.New(), nil))
	}

	// Before any block is entered nothing may be classified as free.
	require.False(t, engine.IsServiceTransaction(coinbase, nil),
		"gate must default closed before a block is initialized")

	enter(0)
	require.False(t, engine.IsServiceTransaction(coinbase, nil),
		"genesis-era coinbase txn must not be free: geth charges it")

	enter(chaophraya - 1)
	require.False(t, engine.IsServiceTransaction(coinbase, nil),
		"the block before the fork must still charge gas")

	enter(chaophraya)
	require.True(t, engine.IsServiceTransaction(coinbase, nil),
		"the rule activates at the fork block itself")

	enter(chaophraya + 1)
	require.True(t, engine.IsServiceTransaction(coinbase, nil))
	require.False(t, engine.IsServiceTransaction(stranger, nil),
		"only the block beneficiary sends system transactions")
}

// TestIsServiceTransaction_NoChaophrayaFork covers a Clique chain that never
// configures the fork at all, e.g. a plain dev chain.
func TestIsServiceTransaction_NoChaophrayaFork(t *testing.T) {
	t.Parallel()

	cfg := &chain.Config{
		ChainID: big.NewInt(1337),
		Clique:  &chain.CliqueConfig{Period: 5, Epoch: 300, Span: 50},
	}
	engine := clique.New(cfg, memdb.NewTestDB(t, dbcfg.ChainDB), log.New())

	coinbaseAddr := common.HexToAddress("0x3333333333333333333333333333333333333333")
	h := &types.Header{Number: *uint256.NewInt(1_000_000), Coinbase: coinbaseAddr}
	require.NoError(t, engine.Initialize(cfg, nil, h, nil, nil, log.New(), nil))

	require.False(t, engine.IsServiceTransaction(accounts.InternAddress(coinbaseAddr), nil),
		"without a Chaophraya block there are no system transactions")
}

// TestIsServiceTransactionInBlock_IgnoresEngineState covers receipt
// regeneration: an RPC call re-executes a historical block without calling
// Initialize, so the engine still remembers whatever block sync executed last.
// The block-aware rule must judge the txn by the block it is in, not by that
// leftover state. Before the fix, eth_getBlockReceipts on BKC testnet block
// 11366426 (4 blocks after Chaophraya) failed with "gas limit reached": its
// system txn (gas=MaxUint64/2) was not marked free because its sender is not the
// coinbase of the node's latest block.
func TestIsServiceTransactionInBlock_IgnoresEngineState(t *testing.T) {
	t.Parallel()

	chaophraya := uint64(100)
	cfg := &chain.Config{
		ChainID:         big.NewInt(25925),
		ChaophrayaBlock: &chaophraya,
		Clique:          &chain.CliqueConfig{Period: 5, Epoch: 300, Span: 50},
	}
	engine := clique.New(cfg, memdb.NewTestDB(t, dbcfg.ChainDB), log.New())

	latestCoinbase := common.HexToAddress("0x1111111111111111111111111111111111111111")
	oldCoinbase := accounts.InternAddress(common.HexToAddress("0x3333333333333333333333333333333333333333"))

	// Sync has executed a later block with a different validator.
	h := &types.Header{Number: *uint256.NewInt(500), Coinbase: latestCoinbase}
	require.NoError(t, engine.Initialize(cfg, nil, h, nil, nil, log.New(), nil))

	// The legacy, state-based rule gets the historical block wrong.
	require.False(t, engine.IsServiceTransaction(oldCoinbase, nil),
		"state-based rule compares against the latest block's coinbase")

	isService, ok := engine.IsServiceTransactionInBlock(oldCoinbase, oldCoinbase, chaophraya+4)
	require.True(t, ok)
	require.True(t, isService, "system txn from its own block's coinbase must be free")

	isService, ok = engine.IsServiceTransactionInBlock(oldCoinbase, accounts.InternAddress(latestCoinbase), chaophraya+4)
	require.True(t, ok)
	require.False(t, isService, "a sender that is not the block's coinbase is not a system txn")

	isService, ok = engine.IsServiceTransactionInBlock(oldCoinbase, oldCoinbase, chaophraya-1)
	require.True(t, ok)
	require.False(t, isService, "the rule does not exist before Chaophraya")
}
