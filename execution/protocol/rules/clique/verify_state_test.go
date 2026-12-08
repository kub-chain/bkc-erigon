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
	"crypto/ecdsa"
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
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
)

var (
	vsValidatorContract = common.HexToAddress("0xAAC091f2F916ba0e6a0CAFcD36206147823Bc71E")
	vsStakeManager      = common.HexToAddress("0x11801b12411ffaa13bcd8ba69a4ea2e0f97439e4")
	vsSlashManager      = common.HexToAddress("0xc729000000000000000000000000000000000001")
	vsOfficialNode      = common.HexToAddress("0x6018C95D016174aE3b721a2DFbd6065802716B53")
)

func newTestClique(t *testing.T, cfg *chain.Config) *Clique {
	t.Helper()
	return New(cfg, memdb.NewTestDB(t, dbcfg.ChainDB), log.New())
}

// encodeGetValidators returns the ABI encoding of (address[], uint256[], address[3]).
func encodeGetValidators(vals []*Validator, contracts [3]common.Address) []byte {
	n := len(vals)
	out := make([]byte, 0, 5*32+2*(32+n*32))
	out = append(out, abiPadUint256(big.NewInt(5*32))...)
	out = append(out, abiPadUint256(big.NewInt(int64(5*32+32+n*32)))...)
	for _, c := range contracts {
		out = append(out, abiPadAddress(c)...)
	}
	out = append(out, abiPadUint256(big.NewInt(int64(n)))...)
	for _, v := range vals {
		out = append(out, abiPadAddress(v.Address)...)
	}
	out = append(out, abiPadUint256(big.NewInt(int64(n)))...)
	for _, v := range vals {
		out = append(out, abiPadUint256(v.VotingPower)...)
	}
	return out
}

func spanTestConfig() *chain.Config {
	chaophraya := uint64(0)
	return &chain.Config{
		ChainID:         big.NewInt(12123),
		ChaophrayaBlock: &chaophraya,
		Clique:          &chain.CliqueConfig{Period: 3, Epoch: 300, Span: 200, ValidatorContract: vsValidatorContract},
	}
}

func spanHeader(number uint64, payload []byte) *types.Header {
	extra := make([]byte, ExtraVanity, ExtraVanity+len(payload)+ExtraSeal)
	extra = append(extra, payload...)
	extra = append(extra, make([]byte, ExtraSeal)...)
	return &types.Header{Number: *uint256.NewInt(number), ParentHash: common.HexToHash("0x11"), Extra: extra}
}

func TestVerifySpanExtra(t *testing.T) {
	t.Parallel()
	c := newTestClique(t, spanTestConfig())
	vals := []*Validator{
		{Address: common.HexToAddress("0x01"), VotingPower: big.NewInt(100000)},
		{Address: common.HexToAddress("0x02"), VotingPower: big.NewInt(250000)},
		{Address: common.HexToAddress("0x03"), VotingPower: big.NewInt(100000)},
	}
	contracts := [3]common.Address{vsStakeManager, vsSlashManager, vsOfficialNode}
	var calls int
	honest := func(contract accounts.Address, data []byte) ([]byte, error) {
		calls++
		require.Equal(t, vsValidatorContract, contract.Value())
		require.Equal(t, selGetValidators, data[:4])
		require.Equal(t, abiPadUint256(big.NewInt(200)), data[4:], "reads the set of the span starting at number+1")
		return encodeGetValidators(vals, contracts), nil
	}
	// The payload the honest sealer writes, built independently of spanExtraBytes.
	var payload []byte
	for _, v := range vals {
		payload = append(payload, v.HeaderBytes()...)
	}
	payload = append(payload, vsStakeManager.Bytes()...)
	payload = append(payload, vsSlashManager.Bytes()...)
	payload = append(payload, vsOfficialNode.Bytes()...)

	require.NoError(t, c.verifySpanExtra(spanHeader(199, payload), honest))
	require.Equal(t, 1, calls)

	tampered := map[string]func([]byte) []byte{
		"power":         func(p []byte) []byte { q := bytes.Clone(p); q[39]++; return q },
		"address":       func(p []byte) []byte { q := bytes.Clone(p); q[40+5]++; return q },
		"slash manager": func(p []byte) []byte { q := bytes.Clone(p); q[3*40+20]++; return q },
		"last slot":     func(p []byte) []byte { q := bytes.Clone(p); q[len(q)-1]++; return q },
		"dropped":       func(p []byte) []byte { return append(bytes.Clone(p[:40]), p[80:]...) },
		"appended":      func(p []byte) []byte { return append(bytes.Clone(p), vals[0].HeaderBytes()...) },
	}
	for name, mutate := range tampered {
		err := c.verifySpanExtra(spanHeader(199, mutate(payload)), honest)
		require.ErrorIs(t, err, errMismatchingSpanValidators, name)
	}

	// A contract read that fails is an error, not a pass.
	failing := func(accounts.Address, []byte) ([]byte, error) { return nil, errors.New("no state") }
	err := c.verifySpanExtra(spanHeader(199, payload), failing)
	require.Error(t, err)
	require.NotErrorIs(t, err, errMismatchingSpanValidators)
	require.Contains(t, err.Error(), "span block 199")

	// Shorter than vanity + seal.
	require.ErrorIs(t, c.verifySpanExtra(&types.Header{Number: *uint256.NewInt(199), Extra: make([]byte, ExtraVanity)}, honest), errMissingSignature)

	// Off a span boundary nothing is read.
	calls = 0
	for _, n := range []uint64{100, 200, 201} {
		require.NoError(t, c.verifySpanExtra(spanHeader(n, nil), honest), n)
	}
	require.Equal(t, 0, calls)
}

func TestSpanExtraBytesBasel(t *testing.T) {
	t.Parallel()
	cfg := spanTestConfig()
	basel := uint64(100)
	superNode := common.HexToAddress("0x5e")
	storage := common.HexToAddress("0xf370faf4779d1cd367f77d0819579a127b4d3181")
	cfg.BaselBlock = &chain.BaselConfig{Block: &basel, SuperNode: superNode}
	c := newTestClique(t, cfg)
	vals := []*Validator{{Address: common.HexToAddress("0x01"), VotingPower: big.NewInt(1)}}
	syscall := func(contract accounts.Address, data []byte) ([]byte, error) {
		switch {
		case bytes.Equal(data[:4], selGetValidators):
			return encodeGetValidators(vals, [3]common.Address{vsStakeManager, vsSlashManager, vsOfficialNode}), nil
		case bytes.Equal(data[:4], selStakeMgrStorage):
			return abiPadAddress(storage), nil
		case bytes.Equal(data[:4], selSuperNode):
			require.Equal(t, storage, contract.Value())
			return abiPadAddress(superNode), nil
		}
		return nil, errors.New("unexpected call")
	}
	got, err := c.spanExtraBytes(syscall, 199)
	require.NoError(t, err)
	want := append(append(append(vals[0].HeaderBytes(), vsStakeManager.Bytes()...), vsSlashManager.Bytes()...), superNode.Bytes()...)
	require.Equal(t, want, got, "from Basel the last slot is the super node")
}

// Between a super-node change and its valid block getValidators still names
// the old super node and superNode() the new one. Before Zurich the header
// carries what superNode() returns, as geth 2.4.0 does; from Zurich it carries
// the super node of getValidators.
func TestSpanExtraBytesSuperNodeFromZurich(t *testing.T) {
	t.Parallel()
	cfg := spanTestConfig()
	basel, zurich := uint64(100), uint64(1000)
	oldNode, newNode := common.HexToAddress("0x01d"), common.HexToAddress("0x9e3")
	storage := common.HexToAddress("0xf370faf4779d1cd367f77d0819579a127b4d3181")
	cfg.BaselBlock = &chain.BaselConfig{Block: &basel, SuperNode: oldNode}
	cfg.ZurichBlock = &chain.ZurichConfig{Block: &zurich}
	c := newTestClique(t, cfg)
	vals := []*Validator{{Address: common.HexToAddress("0x01"), VotingPower: big.NewInt(1)}}
	var calls int
	syscall := func(contract accounts.Address, data []byte) ([]byte, error) {
		calls++
		switch {
		case bytes.Equal(data[:4], selGetValidators):
			return encodeGetValidators(vals, [3]common.Address{vsStakeManager, vsSlashManager, oldNode}), nil
		case bytes.Equal(data[:4], selStakeMgrStorage):
			return abiPadAddress(storage), nil
		case bytes.Equal(data[:4], selSuperNode):
			require.Equal(t, storage, contract.Value())
			return abiPadAddress(newNode), nil
		}
		return nil, errors.New("unexpected call")
	}
	for _, tt := range []struct {
		header uint64 // number of the header the span bytes are written to
		want   common.Address
		calls  int
	}{
		{999, newNode, 3},  // last span boundary before Zurich
		{1000, oldNode, 1}, // Zurich block
		{1049, oldNode, 1}, // span boundary after Zurich
	} {
		calls = 0
		got, err := c.spanExtraBytes(syscall, tt.header)
		require.NoError(t, err)
		want := append(append(append(vals[0].HeaderBytes(), vsStakeManager.Bytes()...), vsSlashManager.Bytes()...), tt.want.Bytes()...)
		require.Equal(t, want, got, tt.header)
		require.Equal(t, tt.calls, calls, tt.header)
	}
}

// systemTxFixture seals headers and signs transactions for verifySystemTxs.
type systemTxFixture struct {
	t      *testing.T
	c      *Clique
	cfg    *chain.Config
	key    *ecdsa.PrivateKey
	signer common.Address
	user   *ecdsa.PrivateKey
	snap   *Snapshot
	nonce  uint64
}

func newSystemTxFixture(t *testing.T) *systemTxFixture {
	t.Helper()
	cfg := spanTestConfig()
	cfg.Clique.Span = 50
	key, _ := crypto.GenerateKey()
	user, _ := crypto.GenerateKey()
	return &systemTxFixture{
		t: t, c: newTestClique(t, cfg), cfg: cfg, key: key, signer: crypto.PubkeyToAddress(key.PublicKey), user: user,
		snap: &Snapshot{SystemContracts: SystemContracts{StakeManager: vsStakeManager, SlashManager: vsSlashManager, OfficialNode: vsOfficialNode}},
	}
}

func (f *systemTxFixture) header(number uint64, diff uint256.Int) *types.Header {
	h := &types.Header{Number: *uint256.NewInt(number), Difficulty: diff, Coinbase: f.signer, Extra: make([]byte, ExtraVanity+ExtraSeal), Time: 1}
	sig, err := crypto.Sign(SealHash(h).Bytes(), f.key)
	require.NoError(f.t, err)
	copy(h.Extra[len(h.Extra)-ExtraSeal:], sig)
	return h
}

func (f *systemTxFixture) tx(key *ecdsa.PrivateKey, to common.Address, price uint64, data []byte) types.Transaction {
	f.nonce++
	raw := &types.LegacyTx{CommonTx: types.CommonTx{Nonce: f.nonce, To: &to, GasLimit: 100000, Value: uint256.NewInt(0), Data: data}, GasPrice: uint256.NewInt(price)}
	signed, err := types.SignTx(raw, *types.MakeSigner(f.cfg, 1, 1), key)
	require.NoError(f.t, err)
	return signed
}

func (f *systemTxFixture) system(to common.Address, selector []byte) types.Transaction {
	return f.tx(f.key, to, 0, append(bytes.Clone(selector), make([]byte, 32)...))
}

func receiptsFor(txs []types.Transaction, gasUsed uint64) types.Receipts {
	rs := make(types.Receipts, len(txs))
	for i := range rs {
		rs[i] = &types.Receipt{GasUsed: gasUsed}
	}
	return rs
}

func TestVerifySystemTxs(t *testing.T) {
	t.Parallel()
	f := newSystemTxFixture(t)
	userTo := common.HexToAddress("0x99")
	check := func(number uint64, diff uint256.Int, txs ...types.Transaction) error {
		return f.c.verifySystemTxs(f.header(number, diff), txs, receiptsFor(txs, 21000), f.snap)
	}

	// Owed and carried.
	require.NoError(t, check(7, diffInTurn, f.tx(f.user, userTo, 30, nil), f.system(vsStakeManager, selDistributeReward)))
	// No fees, nothing owed.
	require.NoError(t, check(7, diffInTurn))
	// A coinbase transaction at a non-zero price is a user transaction, not a system one.
	require.NoError(t, check(7, diffInTurn, f.tx(f.key, userTo, 30, nil), f.system(vsStakeManager, selDistributeReward)))

	// Fees paid but distributeReward left out.
	err := check(7, diffInTurn, f.tx(f.user, userTo, 30, nil))
	require.ErrorIs(t, err, errMissingSystemTx)
	require.Contains(t, err.Error(), "distributeReward")

	// distributeReward with no fees: geth's pot can still be funded by a direct
	// transfer to SystemAddress, which this check cannot see, so it is allowed.
	require.NoError(t, check(7, diffInTurn, f.system(vsStakeManager, selDistributeReward)))
	// Carried twice.
	require.ErrorIs(t, check(7, diffInTurn, f.tx(f.user, userTo, 30, nil), f.system(vsStakeManager, selDistributeReward), f.system(vsStakeManager, selDistributeReward)), errUnexpectedSystemTx)
	// A slash on an in-turn block.
	require.ErrorIs(t, check(7, diffInTurn, f.system(vsSlashManager, selSlash)), errUnexpectedSystemTx)
	// A system transaction with a selector no system call issues.
	require.ErrorIs(t, check(7, diffInTurn, f.tx(f.user, userTo, 30, nil), f.system(vsStakeManager, selInitialSuperNode)), errUnexpectedSystemTx)

	// Span commitment block (50/2+1 = 26): commitSpan is owed.
	require.NoError(t, check(26, diffInTurn, f.system(vsValidatorContract, selCommitSpan)))
	require.ErrorIs(t, check(26, diffInTurn), errMissingSystemTx)
	require.NoError(t, check(26, diffInTurn, f.tx(f.user, userTo, 30, nil), f.system(vsValidatorContract, selCommitSpan), f.system(vsStakeManager, selDistributeReward)))
	// Out of order.
	require.ErrorIs(t, check(26, diffInTurn, f.tx(f.user, userTo, 30, nil), f.system(vsStakeManager, selDistributeReward), f.system(vsValidatorContract, selCommitSpan)), errMissingSystemTx)

	// Out-of-turn block by the official node: slash may be carried, as may distributeReward.
	officialKey, _ := crypto.GenerateKey()
	f.snap.SystemContracts.OfficialNode = crypto.PubkeyToAddress(officialKey.PublicKey)
	sealer := f.key
	f.key = officialKey
	f.signer = f.snap.SystemContracts.OfficialNode
	require.NoError(t, check(8, diffNoTurn, f.system(vsSlashManager, selSlash)))
	require.NoError(t, check(8, diffNoTurn))
	require.NoError(t, check(8, diffNoTurn, f.tx(f.user, userTo, 30, nil), f.system(vsSlashManager, selSlash), f.system(vsStakeManager, selDistributeReward)))
	require.ErrorIs(t, check(8, diffNoTurn, f.system(vsSlashManager, selSlash), f.system(vsSlashManager, selSlash)), errUnexpectedSystemTx)
	f.key = sealer
	f.signer = crypto.PubkeyToAddress(sealer.PublicKey)

	// Without receipts the fee-based requirement is not made.
	txs := []types.Transaction{f.tx(f.user, userTo, 30, nil)}
	require.NoError(t, f.c.verifySystemTxs(f.header(7, diffInTurn), txs, nil, f.snap))
	require.ErrorIs(t, f.c.verifySystemTxs(f.header(7, diffInTurn), append(txs, f.system(vsStakeManager, selSlash)), nil, f.snap), errUnexpectedSystemTx)
}
