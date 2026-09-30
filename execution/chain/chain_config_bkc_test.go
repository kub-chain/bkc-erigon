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
	"testing"

	"github.com/stretchr/testify/require"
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
