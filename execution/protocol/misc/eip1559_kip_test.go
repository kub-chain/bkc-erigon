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

package misc

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/types"
)

// Vectors below are ported from geth feat/london-hardfork
// (consensus/misc/eip1559/eip1559_test.go, consensus/clique/kip1559_fallback_test.go).

func bkcConfig(londonBlock int64) *chain.Config {
	config := copyConfig(chain.TestChainConfig)
	config.LondonBlock = big.NewInt(londonBlock)
	config.Clique = &chain.CliqueConfig{Period: 1, Epoch: 300}
	chaophraya := uint64(0)
	config.ChaophrayaBlock = &chaophraya
	return config
}

func kipParams(elasticity uint64) BaseFeeParams {
	p := DefaultBaseFeeParams(bkcConfig(5), 0)
	p.ElasticityMultiplier = elasticity
	return p
}

func TestKIP1559Defaults(t *testing.T) {
	p := DefaultBaseFeeParams(bkcConfig(5), 0)
	if p.ElasticityMultiplier != 1 || p.BaseFeeChangeDenominator != 100 ||
		p.InitialBaseFee.Uint64() != 30_000_000_000 || p.MinBaseFee.Uint64() != 30_000_000_000 {
		t.Fatalf("unexpected BKC defaults: %+v", p)
	}
	// Non-BKC chains keep Ethereum's values and no floor.
	up := DefaultBaseFeeParams(config(), 0)
	if up.ElasticityMultiplier != params.ElasticityMultiplier || up.BaseFeeChangeDenominator != params.BaseFeeChangeDenominator ||
		up.InitialBaseFee.Uint64() != params.InitialBaseFee || up.MinBaseFee != nil {
		t.Fatalf("unexpected upstream defaults: %+v", up)
	}
}

func TestKIP1559BlockGasLimits(t *testing.T) {
	initial := uint256.NewInt(params.InitialBaseFee)
	for i, tc := range []struct {
		pGasLimit uint64
		pNum      uint64
		gasLimit  uint64
		ok        bool
	}{
		// Fork block: elasticity 1 leaves the limit where it was.
		{10000000, 4, 10000000, true},
		{10000000, 4, 10009764, true},
		{10000000, 4, 10009765, false},
		{10000000, 4, 9990236, true},
		{10000000, 4, 9990235, false},
		// London to London
		{20000000, 5, 20000000, true},
		{20000000, 5, 20019530, true},
		{20000000, 5, 20019531, false},
		{20000000, 5, 19980470, true},
		{20000000, 5, 19980469, false},
		{40000000, 5, 40039061, true},
		{40000000, 5, 40039062, false},
		{40000000, 5, 39960939, true},
		{40000000, 5, 39960938, false},
	} {
		parent := &types.Header{
			GasUsed:  tc.pGasLimit / 2,
			GasLimit: tc.pGasLimit,
			BaseFee:  initial,
			Number:   *uint256.NewInt(tc.pNum),
		}
		header := &types.Header{
			GasUsed:  tc.gasLimit / 2,
			GasLimit: tc.gasLimit,
			BaseFee:  initial,
			Number:   *uint256.NewInt(tc.pNum + 1),
		}
		err := VerifyEip1559Header(bkcConfig(5), parent, header, false)
		if tc.ok && err != nil {
			t.Errorf("test %d: Expected valid header: %s", i, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("test %d: Expected invalid header", i)
		}
	}
}

func TestKIP1559CalcBaseFee(t *testing.T) {
	for i, test := range []struct {
		elasticity      uint64
		parentBaseFee   uint64
		parentGasLimit  uint64
		parentGasUsed   uint64
		expectedBaseFee uint64
	}{
		{1, params.InitialBaseFee, 20000000, 20000000, params.InitialBaseFee}, // usage == target
		{1, params.InitialBaseFee, 20000000, 10000000, params.InitialBaseFee}, // below target, held at the floor
		{2, params.InitialBaseFee, 20000000, 10000000, params.InitialBaseFee}, // usage == target
		{2, params.InitialBaseFee, 20000000, 9000000, params.InitialBaseFee},  // below target, held at the floor
		{2, params.InitialBaseFee, 20000000, 11000000, 30030000000},           // above target
	} {
		parent := &types.Header{
			Number:   *common.Num32,
			GasLimit: test.parentGasLimit,
			GasUsed:  test.parentGasUsed,
			BaseFee:  uint256.NewInt(test.parentBaseFee),
		}
		if have, want := CalcBaseFeeWithParams(bkcConfig(5), parent, kipParams(test.elasticity)), uint256.NewInt(test.expectedBaseFee); have.Cmp(want) != 0 {
			t.Errorf("test %d: have %d  want %d", i, have, want)
		}
	}
}

// TestKIP1559DevnetPair replays a real header pair from a geth devnet running an
// on-chain elasticity of 4: the chain carried a base fee of 30,865,945,702.
func TestKIP1559DevnetPair(t *testing.T) {
	const (
		parentNumber   = 33580536
		parentGasLimit = 223697019
		parentGasUsed  = 217348812
		childGasLimit  = 223478566
		observedFee    = 30865945702
		londonBlock    = 33577456
	)
	cfg := bkcConfig(londonBlock)
	parent := &types.Header{
		Number:   *uint256.NewInt(parentNumber),
		GasLimit: parentGasLimit,
		GasUsed:  parentGasUsed,
		BaseFee:  uint256.NewInt(params.InitialBaseFee),
	}
	if got := CalcBaseFeeWithParams(cfg, parent, kipParams(4)); got.Uint64() != observedFee {
		t.Fatalf("elasticity 4: got %d, chain carried %d", got, observedFee)
	}
	header := &types.Header{
		Number:   *uint256.NewInt(parentNumber + 1),
		GasLimit: childGasLimit,
		GasUsed:  parentGasUsed,
		BaseFee:  uint256.NewInt(observedFee),
	}
	if err := VerifyEip1559HeaderWithParams(cfg, parent, header, kipParams(4), false); err != nil {
		t.Fatalf("the chain's own header failed verification: %v", err)
	}
	// The default elasticity prices the same block differently: guessing splits the chain.
	if err := VerifyEip1559Header(cfg, parent, header, false); err == nil {
		t.Fatal("default parameters accepted a header priced with elasticity 4")
	}
}

// TestKIP1559ElasticityRescale checks the gas limit rescale when governance
// changes the elasticity after the fork.
func TestKIP1559ElasticityRescale(t *testing.T) {
	cfg := bkcConfig(5)
	parent := &types.Header{
		Number:   *uint256.NewInt(10),
		GasLimit: 10000000,
		GasUsed:  0,
		BaseFee:  uint256.NewInt(params.InitialBaseFee),
	}
	p := kipParams(2)
	p.PrevElasticityMultiplier = 1
	header := &types.Header{
		Number:   *uint256.NewInt(11),
		GasLimit: 20000000, // 1 -> 2 doubles the limit so the target stays put
		BaseFee:  uint256.NewInt(params.InitialBaseFee),
	}
	if err := VerifyEip1559HeaderWithParams(cfg, parent, header, p, false); err != nil {
		t.Fatalf("rescaled limit rejected: %v", err)
	}
	p.PrevElasticityMultiplier = 0 // unknown/unchanged: no rescale
	if err := VerifyEip1559HeaderWithParams(cfg, parent, header, p, false); err == nil {
		t.Fatal("doubled limit accepted without a rescale")
	}
}
