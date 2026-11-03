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

package clique

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/common/log/v3"
	"github.com/erigontech/erigon/db/kv/dbcfg"
	"github.com/erigontech/erigon/db/kv/memdb"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/types"
)

// TestVerifySealPoSCoinbase pins the Zurich rule that a PoSA header's coinbase
// is its signer: the fee pot is paid out from the coinbase, so a sealer must not
// be able to collect it under another account. Before Zurich the coinbase is
// not tied to the signer.
func TestVerifySealPoSCoinbase(t *testing.T) {
	newKey := func() (*ecdsa.PrivateKey, common.Address) {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		return key, crypto.PubkeyToAddress(key.PublicKey)
	}
	valKey, val := newKey()
	_, other := newKey()
	superKey, superNode := newKey()
	validators := []common.Address{val, other}

	const number = uint64(10) // val is in turn: 10 % 2 == 0
	seal := func(key *ecdsa.PrivateKey, coinbase common.Address, difficulty uint64) *types.Header {
		header := &types.Header{
			Number:     *uint256.NewInt(number),
			Coinbase:   coinbase,
			Difficulty: *uint256.NewInt(difficulty),
			Extra:      make([]byte, ExtraVanity+ExtraSeal),
		}
		sig, err := crypto.Sign(SealHash(header).Bytes(), key)
		require.NoError(t, err)
		copy(header.Extra[len(header.Extra)-ExtraSeal:], sig)
		return header
	}

	for _, tt := range []struct {
		name       string
		zurich     uint64
		key        *ecdsa.PrivateKey
		coinbase   common.Address
		difficulty uint64
		want       error
	}{
		{"in-turn, coinbase is signer", 0, valKey, val, DiffInTurn, nil},
		{"in-turn, coinbase is another validator", 0, valKey, other, DiffInTurn, errCoinbaseNotSigner},
		{"in-turn, coinbase is the super node", 0, valKey, superNode, DiffInTurn, errCoinbaseNotSigner},
		{"out-of-turn super node, coinbase is signer", 0, superKey, superNode, DiffNoTurn, nil},
		{"out-of-turn super node, coinbase is a validator", 0, superKey, val, DiffNoTurn, errCoinbaseNotSigner},
		{"before Zurich, in-turn coinbase is not checked", number + 1, valKey, other, DiffInTurn, nil},
		{"before Zurich, out-of-turn coinbase is not checked", number + 1, superKey, val, DiffNoTurn, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chaophraya, zurich := uint64(0), tt.zurich
			cfg := &chain.Config{
				ChainID:         big.NewInt(96),
				ChaophrayaBlock: &chaophraya,
				ZurichBlock:     &chain.ZurichConfig{Block: &zurich, Period: 1},
				Clique:          &chain.CliqueConfig{Period: 3, Epoch: 300, Span: 50},
			}
			c := New(cfg, memdb.NewTestDB(t, dbcfg.ChainDB), log.New())
			snap := newSnapshot(cfg, number-1, common.HexToHash("0x01"), validators)
			snap.Validators = validators
			snap.SystemContracts = SystemContracts{SuperNode: superNode}

			err := c.verifySealPoS(snap, seal(tt.key, tt.coinbase, tt.difficulty))
			if tt.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.want)
			}
		})
	}
}
