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

package gasprice

import (
	"context"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/log/v3"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/rpc"
	"github.com/erigontech/erigon/rpc/gasprice/gaspricecfg"
)

// bkcBackend is a BKC-like chain: London at londonBlock with the KIP-1559 base
// fee at its 30 gwei floor. Every txEvery-th block carries three legacy
// transactions; before London they pay 30 gwei, the price wallets use on BKC,
// after it afterPrice (none when nil). The other blocks are empty.
type bkcBackend struct {
	config      *chain.Config
	head        uint64
	londonBlock uint64
	txEvery     uint64
	afterPrice  *uint256.Int
}

var bkcPrice = uint256.NewInt(30 * common.GWei)

func (b *bkcBackend) header(n uint64) *types.Header {
	h := &types.Header{Number: *uint256.NewInt(n), Coinbase: common.Address{0xc0}}
	if n >= b.londonBlock {
		h.BaseFee = bkcPrice.Clone()
	}
	return h
}

func (b *bkcBackend) resolve(number rpc.BlockNumber) uint64 {
	if number < 0 {
		return b.head
	}
	return uint64(number)
}

func (b *bkcBackend) HeaderByNumber(_ context.Context, number rpc.BlockNumber) (*types.Header, error) {
	return b.header(b.resolve(number)), nil
}

func (b *bkcBackend) BlockByNumber(_ context.Context, number rpc.BlockNumber) (*types.Block, error) {
	n := b.resolve(number)
	price := bkcPrice
	if n >= b.londonBlock {
		price = b.afterPrice
	}
	var txs []types.Transaction
	if price != nil && n%b.txEvery == 0 {
		for i := range 3 {
			txs = append(txs, types.NewTransaction(uint64(i), common.Address{0xde}, uint256.NewInt(1), 21000, price, nil))
		}
	}
	return types.NewBlock(b.header(n), txs, nil, nil, nil), nil
}

func (b *bkcBackend) ChainConfig() *chain.Config            { return b.config }
func (b *bkcBackend) GetLatestBlockNumber() (uint64, error) { return b.head, nil }
func (b *bkcBackend) GetReceiptsGasUsed(context.Context, *types.Block) (types.Receipts, error) {
	return nil, nil
}
func (b *bkcBackend) PendingBlockAndReceipts() (*types.Block, types.Receipts) { return nil, nil }
func (b *bkcBackend) Fork(context.Context) (OracleBackend, func(), error)     { return nil, nil, nil }

type testCache struct {
	hash  common.Hash
	price *uint256.Int
}

func (c *testCache) GetLatest() (common.Hash, *uint256.Int)  { return c.hash, c.price }
func (c *testCache) SetLatest(h common.Hash, p *uint256.Int) { c.hash, c.price = h, p }

// TestSuggestTipCapBKC checks the tip suggested on BKC around London.
//
// After London most transactions pay just the base fee, so they have no tip.
// The oracle must not walk back past London, where a transaction has no base
// fee to subtract and its whole 30 gwei counts as tip: eth_gasPrice would then
// suggest 60 gwei, twice what go-ethereum suggests. Before London the gas price
// is the tip, so empty blocks must not pull the suggestion down to 0.
func TestSuggestTipCapBKC(t *testing.T) {
	chaophraya := uint64(0)
	config := &chain.Config{
		ChainID:         big.NewInt(25925),
		LondonBlock:     big.NewInt(1000),
		ChaophrayaBlock: &chaophraya,
		Clique:          &chain.CliqueConfig{Period: 3, Epoch: 30000},
	}
	gpo := gaspricecfg.Config{
		Blocks:      20,
		Percentile:  60,
		Default:     uint256.NewInt(0),
		MaxPrice:    gaspricecfg.DefaultMaxPrice,
		IgnorePrice: gaspricecfg.DefaultIgnorePrice,
	}
	for _, tc := range []struct {
		name       string
		head       uint64
		txEvery    uint64       // blocks between blocks with transactions
		afterPrice *uint256.Int // legacy price after London, nil for empty blocks
		cached     *uint256.Int // price a previous call left in the cache
		want       *uint256.Int
	}{
		{"empty blocks after London", 1500, 1, nil, uint256.NewInt(0), uint256.NewInt(0)},
		{"base-fee-only transactions after London", 1500, 1, bkcPrice, uint256.NewInt(0), uint256.NewInt(0)},
		// As go-ethereum, the sample reaches back past London for a few blocks
		// after the fork, where the whole gas price counts as tip.
		{"just after London", 1005, 1, bkcPrice, uint256.NewInt(0), bkcPrice},
		{"stale cached price", 1500, 1, nil, bkcPrice, uint256.NewInt(0)},
		{"free transactions (gas price 0)", 1500, 1, uint256.NewInt(0), uint256.NewInt(0), uint256.NewInt(0)},
		{"transactions paying a tip", 1500, 1, uint256.NewInt(32 * common.GWei), uint256.NewInt(0), uint256.NewInt(2 * common.GWei)},
		{"quiet chain before London", 505, 10, nil, uint256.NewInt(0), bkcPrice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &bkcBackend{config: config, head: tc.head, londonBlock: 1000, txEvery: tc.txEvery, afterPrice: tc.afterPrice}
			oracle := NewOracle(backend, gpo, &testCache{price: tc.cached}, nil, log.New())
			tip, err := oracle.SuggestTipCap(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !tip.Eq(tc.want) {
				t.Fatalf("suggested tip %d wei, want %d", tip.Uint64(), tc.want.Uint64())
			}
		})
	}
}
