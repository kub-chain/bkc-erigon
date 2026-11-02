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
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/rpc"
	"github.com/erigontech/erigon/rpc/gasprice/gaspricecfg"
)

// systemTxBackend is a chain whose only block, head, holds a user transfer
// tipping 5 gwei over the 30 gwei base fee and a system transaction the
// coinbase sends at gas price 0, as BKC's distributeIncoming.
type systemTxBackend struct {
	config *chain.Config
	head   uint64
}

const (
	userGas   = 21000
	systemGas = 200000
)

var feeHistoryCoinbase = common.Address{0xc0}

func (b *systemTxBackend) HeaderByNumber(_ context.Context, number rpc.BlockNumber) (*types.Header, error) {
	if number >= 0 && uint64(number) != b.head {
		return nil, nil
	}
	return &types.Header{
		Number:   *uint256.NewInt(b.head),
		Coinbase: feeHistoryCoinbase,
		BaseFee:  bkcPrice.Clone(),
		GasLimit: 30_000_000,
		GasUsed:  userGas + systemGas,
	}, nil
}

func (b *systemTxBackend) BlockByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Block, error) {
	header, err := b.HeaderByNumber(ctx, number)
	if header == nil || err != nil {
		return nil, err
	}
	user := types.NewEIP1559Transaction(*uint256.MustFromBig(b.config.ChainID), 0, common.Address{0xde}, uint256.NewInt(1), userGas,
		nil, uint256.NewInt(5*common.GWei), uint256.NewInt(35*common.GWei), nil)
	user.SetSender(accounts.InternAddress(common.Address{0xaa}))
	system := types.NewTransaction(0, common.Address{0xf0}, uint256.NewInt(0), systemGas, uint256.NewInt(0), nil)
	system.SetSender(accounts.InternAddress(feeHistoryCoinbase))
	return types.NewBlock(header, []types.Transaction{user, system}, nil, nil, nil), nil
}

func (b *systemTxBackend) ChainConfig() *chain.Config            { return b.config }
func (b *systemTxBackend) GetLatestBlockNumber() (uint64, error) { return b.head, nil }
func (b *systemTxBackend) GetReceiptsGasUsed(context.Context, *types.Block) (types.Receipts, error) {
	return types.Receipts{{GasUsed: userGas}, {GasUsed: systemGas}}, nil
}
func (b *systemTxBackend) PendingBlockAndReceipts() (*types.Block, types.Receipts) { return nil, nil }
func (b *systemTxBackend) Fork(context.Context) (OracleBackend, func(), error)     { return nil, nil, nil }

// TestFeeHistoryRewardSkipsSystemTxs checks that the reward percentiles of
// eth_feeHistory leave out BKC system transactions. They pay no tip and here use
// most of the block's gas, so counting them reports a tip of 0 at every
// percentile although the only user paid 5 gwei.
func TestFeeHistoryRewardSkipsSystemTxs(t *testing.T) {
	chaophraya := uint64(0)
	bkc := &chain.Config{
		ChainID:         big.NewInt(25925),
		LondonBlock:     big.NewInt(0),
		ChaophrayaBlock: &chaophraya,
		Clique:          &chain.CliqueConfig{Period: 3, Epoch: 30000},
	}
	// The same chain without Clique: a transaction from the coinbase is an
	// ordinary one there, and counts.
	other := &chain.Config{ChainID: bkc.ChainID, LondonBlock: bkc.LondonBlock}

	gpo := gaspricecfg.Config{
		Blocks:           20,
		Percentile:       60,
		MaxPrice:         gaspricecfg.DefaultMaxPrice,
		IgnorePrice:      gaspricecfg.DefaultIgnorePrice,
		MaxHeaderHistory: 1024,
		MaxBlockHistory:  1024,
	}
	for _, tc := range []struct {
		name   string
		config *chain.Config
		want   uint64
	}{
		{"BKC", bkc, 5 * common.GWei},
		{"not Clique", other, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &systemTxBackend{config: tc.config, head: 1500}
			oracle := NewOracle(backend, gpo, &testCache{}, nil, log.New())
			_, reward, _, _, _, _, err := oracle.FeeHistory(context.Background(), 1, rpc.LatestBlockNumber, []float64{10, 60, 90})
			if err != nil {
				t.Fatal(err)
			}
			if len(reward) != 1 {
				t.Fatalf("got %d blocks of rewards, want 1", len(reward))
			}
			for i, r := range reward[0] {
				if r.Uint64() != tc.want {
					t.Errorf("reward %d is %d wei, want %d", i, r.Uint64(), tc.want)
				}
			}
		})
	}
}
