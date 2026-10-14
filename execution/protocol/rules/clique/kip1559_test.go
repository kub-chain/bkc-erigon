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
	"errors"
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
	"github.com/erigontech/erigon/execution/protocol/misc"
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

	_, ok := c.kip1559Params(parent)
	require.False(t, ok, "nothing recorded: no parameters to price the child with")

	c.kip1559ParamsCache.Add(parent.Hash(), kip1559Read{
		elasticity: big.NewInt(4),
		baseFee:    big.NewInt(31_000_000_000),
		denom:      big.NewInt(50),
	})
	p, ok := c.kip1559Params(parent)
	require.True(t, ok)
	require.Equal(t, uint64(4), p.ElasticityMultiplier)
	require.Equal(t, uint64(50), p.BaseFeeChangeDenominator)
	require.Equal(t, uint64(31_000_000_000), p.MinBaseFee.Uint64())
	require.Equal(t, uint64(31_000_000_000), p.InitialBaseFee.Uint64())

	// The grandparent's record plays no part: the gas limit is not rescaled when
	// governance changes the elasticity.
	c.kip1559ParamsCache.Add(grandparent, kip1559Read{elasticity: big.NewInt(2)})
	p2, _ := c.kip1559Params(parent)
	require.Equal(t, p, p2)

	// Failed reads fall back to the seeded defaults, parameter by parameter.
	other := &types.Header{Number: *uint256.NewInt(30)}
	c.kip1559ParamsCache.Add(other.Hash(), kip1559Read{denom: big.NewInt(25)})
	p, _ = c.kip1559Params(other)
	require.Equal(t, uint64(params.ElasticityMultiplier), p.ElasticityMultiplier)
	require.Equal(t, uint64(params.InitialBaseFee), p.MinBaseFee.Uint64())
	require.Equal(t, uint64(25), p.BaseFeeChangeDenominator)
}

// TestRecordKIP1559ParamsReadsBlockPostState pins down which state and block
// context the parameters for block N come from: the post-state of N-1, read with
// N-1 as the EVM block context, as geth's eth_call at N-1 does. Finalize(N-1)
// records them under N-1's hash, which is where pricing N looks them up.
func TestRecordKIP1559ParamsReadsBlockPostState(t *testing.T) {
	const londonBlock = 10
	c := newLondonTestEngine(t, londonBlock)
	header := &types.Header{Number: *uint256.NewInt(20), ParentHash: common.HexToHash("0xaa")}
	snap := newSnapshot(c.ChainConfig, 20, header.Hash(), nil)
	snap.SystemContracts.StakeManager = testStakeManager
	c.recents.Add(header.Hash(), snap)

	var contexts []uint64
	syscall := func(contract accounts.Address, data []byte, _ *state.IntraBlockState, h *types.Header, constCall bool) ([]byte, error) {
		require.True(t, constCall, "the reads must not change state")
		require.Equal(t, accounts.InternAddress(testStakeManager), contract)
		contexts = append(contexts, h.Number.Uint64())
		var v uint64
		switch {
		case bytes.Equal(data, selGetActiveElasticityMultiplier):
			v = 2
		case bytes.Equal(data, selGetActiveBaseFee):
			v = 40_000_000_000
		case bytes.Equal(data, selGetActiveBaseFeeChangeDenominator):
			v = 8
		}
		return common.LeftPadBytes(new(big.Int).SetUint64(v).Bytes(), 32), nil
	}
	c.recordKIP1559Params(nil, header, state.New(state.NewNoopReader()), func(contract accounts.Address, data []byte, ibs *state.IntraBlockState, h *types.Header, _ bool) ([]byte, error) {
		return syscall(contract, data, ibs, h, true)
	})
	require.Equal(t, []uint64{20, 20, 20}, contexts, "every read runs with the block itself as context")

	// Pricing the child (block 21) looks the record up under its parent, header.
	p, ok := c.kip1559Params(header)
	require.True(t, ok)
	require.Equal(t, uint64(2), p.ElasticityMultiplier)
	require.Equal(t, uint64(40_000_000_000), p.MinBaseFee.Uint64())
	require.Equal(t, uint64(8), p.BaseFeeChangeDenominator)
}

// TestRecordKIP1559ParamsSkipsFailedReads: after London StakeManager always has the
// params, so a failed read must not be cached as "use the defaults" -- that would
// price the next block with the defaults until restart. Pricing then sees no record.
func TestRecordKIP1559ParamsSkipsFailedReads(t *testing.T) {
	c := newLondonTestEngine(t, 10)
	header := &types.Header{Number: *uint256.NewInt(20), ParentHash: common.HexToHash("0xaa")}
	snap := newSnapshot(c.ChainConfig, 20, header.Hash(), nil)
	snap.SystemContracts.StakeManager = testStakeManager
	c.recents.Add(header.Hash(), snap)

	failing := func(accounts.Address, []byte, *state.IntraBlockState, *types.Header, bool) ([]byte, error) {
		return nil, errors.New("state not available")
	}
	c.recordKIP1559Params(nil, header, state.New(state.NewNoopReader()), failing)
	_, ok := c.kip1559Params(header)
	require.False(t, ok, "a failed read after London is not recorded")
}

// TestKIP1559VanityRoundTrip checks that what Prepare writes into the vanity is
// what verifyKIP1559Header reads back, in geth's layout.
func TestKIP1559VanityRoundTrip(t *testing.T) {
	cfg := newLondonTestEngine(t, 5).ChainConfig

	parent := &types.Header{Number: *uint256.NewInt(20)}
	p := misc.DefaultBaseFeeParams(cfg, 20)
	p.MinBaseFee = uint256.NewInt(35_169_262_364)
	p.ElasticityMultiplier = 2
	p.BaseFeeChangeDenominator = 8

	extra := make([]byte, ExtraVanity+ExtraSeal)
	require.NoError(t, putKIP1559Vanity(extra, p))
	// geth: floor uint128 [0:16], elasticity uint64 [16:24], denominator uint64 [24:32].
	require.Equal(t, common.FromHex("0x00000000000000000000000830405b1c"+"0000000000000002"+"0000000000000008"), extra[:ExtraVanity])

	got := kip1559ParamsFromVanity(cfg, parent, extra)
	require.Equal(t, uint64(2), got.ElasticityMultiplier)
	require.Equal(t, uint64(8), got.BaseFeeChangeDenominator)
	require.Equal(t, uint64(35_169_262_364), got.MinBaseFee.Uint64())
	require.Equal(t, uint64(35_169_262_364), got.InitialBaseFee.Uint64())

	// A zero vanity keeps the chain defaults.
	def := kip1559ParamsFromVanity(cfg, parent, make([]byte, ExtraVanity))
	require.Equal(t, misc.DefaultBaseFeeParams(cfg, 20), def)

	// A floor wider than the 16 bytes is refused rather than truncated.
	p.MinBaseFee = new(uint256.Int).Lsh(uint256.NewInt(1), 128)
	require.Error(t, putKIP1559Vanity(extra, p))
}
