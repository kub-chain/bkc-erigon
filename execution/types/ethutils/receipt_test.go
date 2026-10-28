// Copyright 2025 The Erigon Authors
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

package ethutils

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/hexutil"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/types"
)

func TestEffectiveGasPrice(t *testing.T) {
	baseFee := uint256.NewInt(100)
	legacy := func(gasPrice uint64) types.Transaction {
		return &types.LegacyTx{GasPrice: uint256.NewInt(gasPrice)}
	}
	dynamic := func(tipCap, feeCap uint64) types.Transaction {
		return &types.DynamicFeeTransaction{TipCap: uint256.NewInt(tipCap), FeeCap: uint256.NewInt(feeCap)}
	}

	cases := []struct {
		name    string
		txn     types.Transaction
		baseFee *uint256.Int
		want    uint64
	}{
		// geth: LegacyTx.effectiveGasPrice returns GasPrice unchanged.
		{"legacy above base fee", legacy(150), baseFee, 150},
		{"legacy at base fee", legacy(100), baseFee, 100},
		{"legacy free (BKC system txn)", legacy(0), baseFee, 0},
		{"legacy no base fee", legacy(150), nil, 150},
		// geth: baseFee + min(tipCap, feeCap-baseFee) == min(feeCap, baseFee+tipCap).
		{"dynamic tip fits", dynamic(10, 200), baseFee, 110},
		{"dynamic tip capped by fee cap", dynamic(50, 120), baseFee, 120},
		{"dynamic free (fee cap 0)", dynamic(0, 0), baseFee, 0},
		{"dynamic fee cap below base fee", dynamic(5, 80), baseFee, 80},
		{"dynamic no base fee", dynamic(10, 200), nil, 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, EffectiveGasPrice(tc.txn, tc.baseFee).Uint64())
		})
	}
}

// A free (gasPrice 0) legacy transaction in a London block must report
// effectiveGasPrice 0, like geth, not the block base fee.
func TestMarshalReceiptFreeTxnEffectiveGasPrice(t *testing.T) {
	cfg := &chain.Config{ChainID: big.NewInt(1), LondonBlock: big.NewInt(0)}
	header := &types.Header{Number: *uint256.NewInt(10), BaseFee: uint256.NewInt(7_000_000_000)}
	to := common.HexToAddress("0x0000000000000000000000000000000000001000")

	free := &types.LegacyTx{CommonTx: types.CommonTx{To: &to, GasLimit: 21000, Value: uint256.NewInt(0)}, GasPrice: uint256.NewInt(0)}
	paid := &types.LegacyTx{CommonTx: types.CommonTx{To: &to, GasLimit: 21000, Value: uint256.NewInt(0)}, GasPrice: uint256.NewInt(8_000_000_000)}

	for _, tc := range []struct {
		name string
		txn  types.Transaction
		want uint64
	}{
		{"free", free, 0},
		{"paid", paid, 8_000_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := &types.Receipt{BlockNumber: header.Number.Clone(), GasUsed: 21000, CumulativeGasUsed: 21000, Status: 1}
			fields := MarshalReceipt(receipt, tc.txn, cfg, header, tc.txn.Hash(), true, false)
			got := fields["effectiveGasPrice"].(*hexutil.Big)
			require.Equal(t, tc.want, (*big.Int)(got).Uint64())
		})
	}
}
