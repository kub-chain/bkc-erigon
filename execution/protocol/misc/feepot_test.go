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
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/state"
	"github.com/erigontech/erigon/execution/tracing"
	"github.com/erigontech/erigon/execution/types/accounts"
)

func TestFeeRecipient(t *testing.T) {
	coinbase := accounts.InternAddress(common.HexToAddress("0x00000000000000000000000000000000000000c0"))
	chaophraya := uint64(100)
	config := &chain.Config{ChaophrayaBlock: &chaophraya}

	require.Equal(t, coinbase, FeeRecipient(config, 99, coinbase))
	require.Equal(t, params.SystemAddress, FeeRecipient(config, 100, coinbase))
	require.Equal(t, coinbase, FeeRecipient(&chain.Config{}, 100, coinbase), "a chain without Chaophraya pays the coinbase")
}

func TestDrainFeePot(t *testing.T) {
	coinbase := accounts.InternAddress(common.HexToAddress("0x00000000000000000000000000000000000000c0"))
	ibs := state.New(state.NewNoopReader())
	require.NoError(t, ibs.AddBalance(coinbase, *uint256.NewInt(5), tracing.BalanceChangeUnspecified))

	// An empty pot leaves both accounts alone.
	require.NoError(t, DrainFeePot(ibs, coinbase))
	balance, err := ibs.GetBalance(coinbase)
	require.NoError(t, err)
	require.Equal(t, uint64(5), balance.Uint64())

	require.NoError(t, ibs.AddBalance(params.SystemAddress, *uint256.NewInt(42), tracing.BalanceChangeUnspecified))
	require.NoError(t, DrainFeePot(ibs, coinbase))

	pot, err := ibs.GetBalance(params.SystemAddress)
	require.NoError(t, err)
	require.True(t, pot.IsZero())
	balance, err = ibs.GetBalance(coinbase)
	require.NoError(t, err)
	require.Equal(t, uint64(47), balance.Uint64())
}
