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
	"math"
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
	if p.ElasticityMultiplier != 1250 || p.BaseFeeChangeDenominator != 100 ||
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

// TestKIP1559GasTarget checks the per-mille gas target, including the
// elasticities a header's vanity can carry that the contract would never allow.
// Same cases as geth's TestGasTarget.
func TestKIP1559GasTarget(t *testing.T) {
	tests := []struct {
		gasLimit, elasticity, want uint64
	}{
		{90_000_000, 1000, 90_000_000},         // 1: target = limit
		{90_000_000, 1250, 72_000_000},         // 1.25: 80%
		{90_000_000, 2000, 45_000_000},         // 2: half
		{90_000_000, 3000, 30_000_000},         // 3: a third
		{90_000_000, 0, 72_000_000},            // zero takes the default
		{10, 3000, 3},                          // rounds down
		{1, 1_000_000, 1},                      // never zero
		{math.MaxUint64, 1000, math.MaxUint64}, // no overflow in the product
		{math.MaxUint64, 1, math.MaxUint64},    // saturates
		{math.MaxUint64 / 1000, 1, math.MaxUint64 / 1000 * 1000},
	}
	for i, tc := range tests {
		if have := GasTarget(tc.gasLimit, tc.elasticity); have != tc.want {
			t.Errorf("test %d: GasTarget(%d, %d) = %d, want %d", i, tc.gasLimit, tc.elasticity, have, tc.want)
		}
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
		// Fork block: KIP-1559 does not rescale the limit by the elasticity.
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
		// 1000 (1): target = limit, so the base fee never rises.
		{1000, params.InitialBaseFee, 20000000, 20000000, params.InitialBaseFee}, // usage == target
		{1000, params.InitialBaseFee, 20000000, 10000000, params.InitialBaseFee}, // below target, held at the floor
		// 1250 (1.25): target = 80% of the limit, 16M; full block: 30 gwei * 4M/16M / 100.
		{1250, params.InitialBaseFee, 20000000, 16000000, params.InitialBaseFee}, // usage == target
		{1250, params.InitialBaseFee, 20000000, 10000000, params.InitialBaseFee}, // below target, held at the floor
		{1250, params.InitialBaseFee, 20000000, 20000000, 30075000000},           // full block
		// 2000 (2): target = half the limit.
		{2000, params.InitialBaseFee, 20000000, 10000000, params.InitialBaseFee}, // usage == target
		{2000, params.InitialBaseFee, 20000000, 9000000, params.InitialBaseFee},  // below target, held at the floor
		{2000, params.InitialBaseFee, 20000000, 11000000, 30030000000},           // above target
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
// on-chain elasticity of 4: the chain carried a base fee of 30,865,945,702. That
// devnet predates the per-mille elasticity and stored a plain 4; the same
// elasticity is 4000 today.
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
	if got := CalcBaseFeeWithParams(cfg, parent, kipParams(4000)); got.Uint64() != observedFee {
		t.Fatalf("elasticity 4000: got %d, chain carried %d", got, observedFee)
	}
	header := &types.Header{
		Number:   *uint256.NewInt(parentNumber + 1),
		GasLimit: childGasLimit,
		GasUsed:  parentGasUsed,
		BaseFee:  uint256.NewInt(observedFee),
	}
	if err := VerifyEip1559HeaderWithParams(cfg, parent, header, kipParams(4000), false); err != nil {
		t.Fatalf("the chain's own header failed verification: %v", err)
	}
	// The default elasticity prices the same block differently: guessing splits the chain.
	if err := VerifyEip1559Header(cfg, parent, header, false); err == nil {
		t.Fatal("default parameters accepted a header priced with elasticity 4000")
	}
}

// TestKIP1559ElasticityChangeKeepsGasLimit checks that an elasticity set by
// governance after the fork does not rescale the gas limit: whatever the
// elasticity, a block keeps the usual per-block bound around its parent's.
func TestKIP1559ElasticityChangeKeepsGasLimit(t *testing.T) {
	cfg := bkcConfig(5)
	parent := &types.Header{
		Number:   *uint256.NewInt(10),
		GasLimit: 60_000_000,
		GasUsed:  30_000_000,
		BaseFee:  uint256.NewInt(params.InitialBaseFee),
	}
	for _, elasticity := range []uint64{1000, 1250, 2000, 4000} {
		p := kipParams(elasticity)
		for _, tc := range []struct {
			gasLimit uint64
			ok       bool
		}{
			{60_000_000, true},
			{60_058_592, true},  // Upper limit
			{60_058_593, false}, // Upper limit +1
			{59_941_408, true},  // Lower limit
			{59_941_407, false}, // Lower limit -1
			{60_000_000 * 2, false},
			{60_000_000 / 2, false},
		} {
			header := &types.Header{Number: *uint256.NewInt(11), GasLimit: tc.gasLimit}
			header.BaseFee = CalcBaseFeeWithParams(cfg, parent, p)
			err := VerifyEip1559HeaderWithParams(cfg, parent, header, p, false)
			if tc.ok && err != nil {
				t.Errorf("elasticity %d, gas limit %d: expected valid header: %v", elasticity, tc.gasLimit, err)
			}
			if !tc.ok && err == nil {
				t.Errorf("elasticity %d, gas limit %d: expected invalid header", elasticity, tc.gasLimit)
			}
		}
	}
}

// TestKIP1559FloorChangeTakesEffectAtOnce checks that the block carrying a new
// base fee floor starts from that floor, whichever way it moved, and that the
// following blocks move from it at 1/denominator again. Same cases as geth's
// TestFloorChangeTakesEffectAtOnce.
func TestKIP1559FloorChangeTakesEffectAtOnce(t *testing.T) {
	gwei := func(n uint64) *uint256.Int { return uint256.NewInt(n * 1_000_000_000) }
	vanity := func(floor *uint256.Int) []byte {
		extra := make([]byte, 32+65)
		b := floor.Bytes32()
		copy(extra[:16], b[16:])
		return extra
	}
	tests := []struct {
		parentFloor, floor, parentBaseFee *uint256.Int
		parentGasUsed                     uint64
		want                              *uint256.Int
	}{
		{gwei(90), gwei(30), gwei(90), 0, gwei(30)},                                // floor lowered: drop to it at once
		{gwei(30), gwei(90), gwei(35), 0, gwei(90)},                                // floor raised
		{gwei(30), gwei(40), gwei(80), 20_000_000, gwei(40)},                       // floor raised below a loaded base fee
		{gwei(30), gwei(30), gwei(90), 0, uint256.NewInt(89_100_000_000)},          // unchanged floor: -1% (D=100)
		{gwei(30), gwei(30), gwei(90), 20_000_000, uint256.NewInt(90_900_000_000)}, // unchanged floor: +1%
	}
	cfg := bkcConfig(5)
	for i, tc := range tests {
		p := kipParams(2000)
		p.BaseFeeChangeDenominator = 100
		p.MinBaseFee = tc.floor
		parent := &types.Header{
			Number:   *uint256.NewInt(32),
			GasLimit: 20_000_000,
			GasUsed:  tc.parentGasUsed,
			BaseFee:  tc.parentBaseFee,
			Extra:    vanity(tc.parentFloor),
		}
		if have := CalcBaseFeeWithParams(cfg, parent, p); !have.Eq(tc.want) {
			t.Errorf("test %d: have %v want %v", i, have, tc.want)
		}
	}
	// A parent without the floor in its vanity (zero) takes the usual path.
	p := kipParams(2000)
	p.MinBaseFee = gwei(30)
	parent := &types.Header{Number: *uint256.NewInt(32), GasLimit: 20_000_000, BaseFee: gwei(90), Extra: make([]byte, 32+65)}
	if have, want := CalcBaseFeeWithParams(cfg, parent, p), uint256.NewInt(89_100_000_000); !have.Eq(want) {
		t.Errorf("zero vanity: have %v want %v", have, want)
	}
}
