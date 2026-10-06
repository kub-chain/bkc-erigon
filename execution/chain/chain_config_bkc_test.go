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

package chain

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/execution/protocol/params"
)

func u64(v uint64) *uint64 { return &v }

func TestCliqueBlockPeriodPrecedence(t *testing.T) {
	c := &Config{
		Clique:      &CliqueConfig{Period: 5},
		BaselBlock:  &BaselConfig{Block: u64(100), Period: 3},
		ZurichBlock: &ZurichConfig{Block: u64(200), Period: 1},
	}
	require.Equal(t, uint64(5), c.CliqueBlockPeriod(99))
	require.Equal(t, uint64(3), c.CliqueBlockPeriod(100))
	require.Equal(t, uint64(3), c.CliqueBlockPeriod(199))
	require.Equal(t, uint64(1), c.CliqueBlockPeriod(200))
	require.False(t, c.IsZurich(199))
	require.True(t, c.IsZurich(200))

	// A zero Zurich period falls through to Basel.
	c.ZurichBlock.Period = 0
	require.Equal(t, uint64(3), c.CliqueBlockPeriod(200))

	// Unscheduled Zurich.
	c.ZurichBlock = &ZurichConfig{}
	require.False(t, c.IsZurich(1_000_000))
	c.ZurichBlock = nil
	require.False(t, c.IsZurich(1_000_000))
	require.Equal(t, uint64(3), c.CliqueBlockPeriod(1_000_000))
}

func TestZurichConfigJSON(t *testing.T) {
	var c Config
	require.NoError(t, json.Unmarshal([]byte(`{"chainId":96,"zurichBlock":{"block":1234,"period":1}}`), &c))
	require.NotNil(t, c.ZurichBlock)
	require.Equal(t, uint64(1234), *c.ZurichBlock.Block)
	require.Equal(t, uint64(1), c.ZurichBlock.Period)

	out, err := json.Marshal(&c)
	require.NoError(t, err)
	require.Contains(t, string(out), `"zurichBlock":{"block":1234,"period":1}`)
}

// bkcOrderConfig is a BKC-shaped config: BKC forks, then Berlin/London/Zurich on
// one block, then the timestamp forks.
func bkcOrderConfig() *Config {
	london := big.NewInt(34_120_288)
	zero := big.NewInt(0)
	return &Config{
		ChainID:        big.NewInt(25925),
		HomesteadBlock: zero, TangerineWhistleBlock: zero, SpuriousDragonBlock: zero, ByzantiumBlock: zero,
		ConstantinopleBlock: zero, PetersburgBlock: zero, IstanbulBlock: zero,
		ErawanBlock: u64(3_035_353), ChaophrayaBlock: u64(11_366_422), ChaophrayaBangkokBlock: u64(11_730_740),
		LausanneBlock: u64(22_835_041), BaselBlock: &BaselConfig{Block: u64(27_929_040), Period: 3},
		ZurichBlock: &ZurichConfig{Block: u64(34_120_288), Period: 1},
		BerlinBlock: london, LondonBlock: london,
		ShanghaiTime: zero, CancunTime: zero, PragueTime: zero, OsakaTime: zero,
		Clique: &CliqueConfig{Period: 5},
		BlobSchedule: map[string]*params.BlobConfig{
			"cancun": {Target: 0, Max: 0, BaseFeeUpdateFraction: 3338477},
			"prague": {Target: 0, Max: 0, BaseFeeUpdateFraction: 5007716},
			"osaka":  {Target: 0, Max: 0, BaseFeeUpdateFraction: 5007716},
		},
	}
}

func TestCheckConfigForkOrderBKC(t *testing.T) {
	require.NoError(t, bkcOrderConfig().CheckConfigForkOrder())

	c := bkcOrderConfig()
	c.LondonBlock, c.BerlinBlock = nil, nil
	require.ErrorContains(t, c.CheckConfigForkOrder(), "londonBlock not enabled, but shanghaiTime enabled", "timestamp forks need London set")

	c = bkcOrderConfig()
	c.LausanneBlock = u64(30_000_000) // after Basel
	require.ErrorContains(t, c.CheckConfigForkOrder(), "lausanneBlock enabled at block 30000000, but baselBlock enabled at block 27929040")

	c = bkcOrderConfig()
	c.ZurichBlock.Block = u64(34_200_000) // after London: go-ethereum orders Zurich before Berlin and London
	require.ErrorContains(t, c.CheckConfigForkOrder(), "zurichBlock enabled at block 34200000")

	c = bkcOrderConfig()
	c.CancunTime, c.PragueTime = big.NewInt(200), big.NewInt(100)
	require.ErrorContains(t, c.CheckConfigForkOrder(), "cancunTime enabled at timestamp 200, but pragueTime enabled at timestamp 100")

	c = bkcOrderConfig()
	c.ShanghaiTime = nil
	require.ErrorContains(t, c.CheckConfigForkOrder(), "shanghaiTime not enabled, but cancunTime enabled")
}

func TestCheckCompatibleBKCForks(t *testing.T) {
	stored := bkcOrderConfig()
	moved := bkcOrderConfig()
	moved.BaselBlock = &BaselConfig{Block: u64(27_929_041), Period: 3}
	err := stored.CheckCompatible(moved, 30_000_000)
	require.NotNil(t, err)
	require.Equal(t, "Basel fork block", err.What)
	require.Equal(t, uint64(27_929_039), err.RewindTo)

	// A fork not reached yet may still move.
	require.Nil(t, stored.CheckCompatible(moved, 27_000_000))

	moved = bkcOrderConfig()
	moved.ZurichBlock = nil
	err = stored.CheckCompatible(moved, 34_200_000)
	require.NotNil(t, err)
	require.Equal(t, "Zurich fork block", err.What)

	moved = bkcOrderConfig()
	moved.ChaophrayaBangkokBlock = nil
	err = stored.CheckCompatible(moved, 12_000_000)
	require.NotNil(t, err)
	require.Equal(t, "Chaophraya Bangkok fork block", err.What)
}

// TestCheckConfigForkOrderBlobSchedule: as go-ethereum, a scheduled blob fork on
// a clique chain needs a blobSchedule entry, and no entry may have a zero update
// fraction. Non-clique chains keep erigon's defaults (mainnet has no osaka entry).
func TestCheckConfigForkOrderBlobSchedule(t *testing.T) {
	c := bkcOrderConfig()
	delete(c.BlobSchedule, "osaka")
	require.ErrorContains(t, c.CheckConfigForkOrder(), `missing entry for fork "osaka" in blobSchedule`)

	c = bkcOrderConfig()
	c.BlobSchedule = nil
	require.ErrorContains(t, c.CheckConfigForkOrder(), `missing entry for fork "cancun" in blobSchedule`)

	c = bkcOrderConfig()
	c.BlobSchedule["prague"].BaseFeeUpdateFraction = 0
	require.ErrorContains(t, c.CheckConfigForkOrder(), `blobSchedule for fork "prague": update fraction must be defined and non-zero`)

	c = bkcOrderConfig()
	c.Clique = nil
	delete(c.BlobSchedule, "osaka")
	require.NoError(t, c.CheckConfigForkOrder(), "non-clique chains may rely on erigon's defaults")
}
