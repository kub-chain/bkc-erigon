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
	"bytes"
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
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/protocol/rules/clique/hardfork/london"
	"github.com/erigontech/erigon/execution/state"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
)

var (
	testValidatorContract   = common.HexToAddress("0x0000000000000000000000000000000000001000")
	testStakeManager        = common.HexToAddress("0x0000000000000000000000000000000000002000")
	testStakeManagerStorage = common.HexToAddress("0x0000000000000000000000000000000000003000")
)

func newLondonTestEngine(t *testing.T, londonBlock uint64) *Clique {
	chaophraya := uint64(1)
	cfg := &chain.Config{
		ChainID:         big.NewInt(96),
		ChaophrayaBlock: &chaophraya,
		LondonBlock:     new(big.Int).SetUint64(londonBlock),
		Clique:          &chain.CliqueConfig{Period: 5, Epoch: 300, Span: 50, ValidatorContract: testValidatorContract},
	}
	return New(cfg, memdb.NewTestDB(t, dbcfg.ChainDB), log.New())
}

// seedParentSnapshot makes Snapshot(number-1, parentHash) resolve from the cache,
// so the hardfork needs no chain reader.
func seedParentSnapshot(c *Clique, number uint64, parentHash common.Hash, stakeManager common.Address) {
	snap := newSnapshot(c.ChainConfig, number-1, parentHash, nil)
	snap.SystemContracts.StakeManager = stakeManager
	c.recents.Add(parentHash, snap)
}

// fakeStorageSyscall answers stakeManagerStorage() on the validator contract.
func fakeStorageSyscall(storage common.Address) func(accounts.Address, []byte, *state.IntraBlockState, *types.Header, bool) ([]byte, error) {
	return func(contract accounts.Address, data []byte, _ *state.IntraBlockState, _ *types.Header, _ bool) ([]byte, error) {
		if contract != accounts.InternAddress(testValidatorContract) || !bytes.Equal(data, crypto.Keccak256([]byte("stakeManagerStorage()"))[:4]) {
			return nil, nil
		}
		return common.LeftPadBytes(storage[:], 32), nil
	}
}

func TestApplyLondonHardfork(t *testing.T) {
	const londonBlock = 10
	c := newLondonTestEngine(t, londonBlock)
	parentHash := common.HexToHash("0xaa")
	seedParentSnapshot(c, londonBlock, parentHash, testStakeManager)

	st := state.New(state.NewNoopReader())
	sm, sms := accounts.InternAddress(testStakeManager), accounts.InternAddress(testStakeManagerStorage)
	// StakeManager already exists with a nonce it has reached; StakeManagerStorage
	// is left at nonce 0 to exercise the genesis-nonce branch.
	require.NoError(t, st.SetNonce(sm, 5))

	header := &types.Header{Number: *uint256.NewInt(londonBlock), ParentHash: parentHash}
	require.NoError(t, c.applyLondonHardfork(nil, header, st, fakeStorageSyscall(testStakeManagerStorage)))

	code, err := st.GetCode(sm)
	require.NoError(t, err)
	require.Equal(t, london.StakeManagerV4ByteCode, code)
	code, err = st.GetCode(sms)
	require.NoError(t, err)
	require.Equal(t, london.StakeManagerStorageV4ByteCode, code)

	nonce, err := st.GetNonce(sm)
	require.NoError(t, err)
	require.Equal(t, uint64(5), nonce, "an upgraded-in-place contract keeps its nonce")
	nonce, err = st.GetNonce(sms)
	require.NoError(t, err)
	require.Equal(t, uint64(1), nonce, "a zero nonce is raised to the genesis nonce")
}

func TestApplyLondonHardforkRejectsZeroAddresses(t *testing.T) {
	const londonBlock = 10
	header := &types.Header{Number: *uint256.NewInt(londonBlock), ParentHash: common.HexToHash("0xaa")}

	c := newLondonTestEngine(t, londonBlock)
	seedParentSnapshot(c, londonBlock, header.ParentHash, common.Address{})
	err := c.applyLondonHardfork(nil, header, state.New(state.NewNoopReader()), fakeStorageSyscall(testStakeManagerStorage))
	require.ErrorContains(t, err, "StakeManager address is zero")

	c = newLondonTestEngine(t, londonBlock)
	seedParentSnapshot(c, londonBlock, header.ParentHash, testStakeManager)
	err = c.applyLondonHardfork(nil, header, state.New(state.NewNoopReader()), fakeStorageSyscall(common.Address{}))
	require.ErrorContains(t, err, "StakeManagerStorage address is zero")
}

func TestKIP1559ParamsLookup(t *testing.T) {
	c := newLondonTestEngine(t, 10)
	grandparent := common.HexToHash("0xbb")
	parent := &types.Header{Number: *uint256.NewInt(20), ParentHash: grandparent}

	_, _, ok := c.kip1559Params(parent)
	require.False(t, ok, "nothing recorded: the verifier must not guess")

	c.kip1559ParamsCache.Add(parent.Hash(), kip1559Read{
		elasticity: big.NewInt(4),
		baseFee:    big.NewInt(31_000_000_000),
		denom:      big.NewInt(50),
	})
	p, prevKnown, ok := c.kip1559Params(parent)
	require.True(t, ok)
	require.False(t, prevKnown)
	require.Equal(t, uint64(4), p.ElasticityMultiplier)
	require.Equal(t, uint64(50), p.BaseFeeChangeDenominator)
	require.Equal(t, uint64(31_000_000_000), p.MinBaseFee.Uint64())
	require.Equal(t, uint64(31_000_000_000), p.InitialBaseFee.Uint64())
	require.Zero(t, p.PrevElasticityMultiplier)

	// A failed or zero previous read is known but carries no elasticity: geth
	// leaves prevElasticity at 0 then, which means "no rescale".
	c.kip1559ParamsCache.Add(grandparent, kip1559Read{})
	p, prevKnown, _ = c.kip1559Params(parent)
	require.True(t, prevKnown)
	require.Zero(t, p.PrevElasticityMultiplier)

	c.kip1559ParamsCache.Add(grandparent, kip1559Read{elasticity: big.NewInt(2)})
	p, _, _ = c.kip1559Params(parent)
	require.Equal(t, uint64(2), p.PrevElasticityMultiplier)

	// Failed reads fall back to the seeded defaults, parameter by parameter.
	other := &types.Header{Number: *uint256.NewInt(30)}
	c.kip1559ParamsCache.Add(other.Hash(), kip1559Read{denom: big.NewInt(25)})
	p, _, _ = c.kip1559Params(other)
	require.Equal(t, uint64(params.ElasticityMultiplier), p.ElasticityMultiplier)
	require.Equal(t, uint64(params.InitialBaseFee), p.MinBaseFee.Uint64())
	require.Equal(t, uint64(25), p.BaseFeeChangeDenominator)
}
