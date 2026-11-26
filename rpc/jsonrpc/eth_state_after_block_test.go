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

package jsonrpc

import (
	"context"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/execmodule/execmoduletester"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/tests/blockgen"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/rpc"
)

// State "at block N" is the state after block N. It must not hold what
// engine.Initialize writes at the start of block N+1 (hard-fork code and
// storage, EIP-2935, EIP-4788). EIP-2935 shows it: block N's hash is stored
// by block N+1, so it must be absent from the state at block N.
func TestStateAtBlockExcludesNextBlockInitialize(t *testing.T) {
	key, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	gspec := &types.Genesis{
		Config: chain.AllProtocolChanges,
		Alloc: types.GenesisAlloc{
			crypto.PubkeyToAddress(key.PublicKey): {Balance: big.NewInt(1e18)},
			params.HistoryStorageAddress.Value():  {Code: params.HistoryStorageCode, Nonce: 1, Balance: common.Big0},
		},
	}
	m := execmoduletester.New(t, execmoduletester.WithGenesisSpec(gspec), execmoduletester.WithKey(key))
	chainPack, err := blockgen.GenerateChain(m.ChainConfig, m.Genesis, m.Engine, m.DB, 3, func(int, *blockgen.BlockGen) {})
	require.NoError(t, err)
	require.NoError(t, m.InsertChain(chainPack))

	api := newEthApiForTest(newBaseApiForTest(m), m.DB, nil, nil)
	ctx := context.Background()
	slot1 := common.BytesToHash(uint256.NewInt(1).Bytes()).Hex()
	block1Hash := chainPack.Blocks[0].Hash()

	// After block 1: block 2 has not stored block 1's hash yet.
	got, err := api.GetStorageAt(ctx, params.HistoryStorageAddress.Value(), slot1, rpc.BlockNumberOrHashWithNumber(1))
	require.NoError(t, err)
	require.Equal(t, common.Hash{}.Hex(), got, "state at block 1 holds a write from block 2's Initialize")

	// After block 2: it has.
	got, err = api.GetStorageAt(ctx, params.HistoryStorageAddress.Value(), slot1, rpc.BlockNumberOrHashWithNumber(2))
	require.NoError(t, err)
	require.Equal(t, block1Hash.Hex(), got)
}
