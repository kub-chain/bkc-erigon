// Copyright 2022 The go-ethereum Authors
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
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/types"
)

func TestFakeExponential(t *testing.T) {
	var tests = []struct {
		factor, num, denom uint64
		want               uint64
	}{
		// When num==0 the return value should always equal the value of factor
		{1, 0, 1, 1},
		{38493, 0, 1000, 38493},
		{0, 1234, 2345, 0}, // should be 0
		{1, 2, 1, 6},       // approximate 7.389
		{1, 4, 2, 6},
		{1, 3, 1, 16}, // approximate 20.09
		{1, 6, 2, 18},
		{1, 4, 1, 49}, // approximate 54.60
		{1, 8, 2, 50},
		{10, 8, 2, 542}, // approximate 540.598
		{11, 8, 2, 596}, // approximate 600.58
		{1, 5, 1, 136},  // approximate 148.4
		{1, 5, 2, 11},   // approximate 12.18
		{2, 5, 2, 23},   // approximate 24.36
	}

	for _, tt := range tests {
		factor := uint256.NewInt(tt.factor)
		denom := uint256.NewInt(tt.denom)
		result, err := FakeExponential(factor, denom, tt.num)
		if err != nil {
			t.Error(err)
		}
		//t.Logf("%v*e^(%v/%v): %v", factor, num, denom, result)
		if tt.want != result.ToBig().Uint64() {
			t.Errorf("got %v want %v", result, tt.want)
		}
	}
}

// TestCalcExcessBlobGasNoBlobs covers a chain that disables blobs with max=0
// (BKC): the EIP-7918 branch post-Osaka must not divide by the zero max.
func TestCalcExcessBlobGasNoBlobs(t *testing.T) {
	cfg := copyConfig(chain.TestChainConfig)
	cfg.LondonBlock = big.NewInt(0)
	cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime, cfg.OsakaTime = big.NewInt(0), big.NewInt(0), big.NewInt(0), big.NewInt(0)
	noBlobs := &params.BlobConfig{Target: 0, Max: 0, BaseFeeUpdateFraction: 5007716}
	cfg.BlobSchedule = map[string]*params.BlobConfig{"cancun": noBlobs, "prague": noBlobs, "osaka": noBlobs}

	zero := uint64(0)
	parent := &types.Header{
		Number:        *uint256.NewInt(140),
		Time:          1000,
		BaseFee:       uint256.NewInt(params.InitialBaseFee),
		ExcessBlobGas: &zero,
		BlobGasUsed:   &zero,
	}
	if got := CalcExcessBlobGas(cfg, parent, parent.Time+1); got != 0 {
		t.Fatalf("excess blob gas with blobs disabled: have %d, want 0", got)
	}
}
