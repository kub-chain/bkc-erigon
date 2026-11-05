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
	"fmt"
	"math"

	"github.com/holiman/uint256"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/execution/protocol"
	"github.com/erigontech/erigon/execution/protocol/misc"
	"github.com/erigontech/erigon/execution/protocol/rules"
	"github.com/erigontech/erigon/execution/state"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm"
)

// Checks of header fields and block contents that header verification cannot
// make, because they need the state at the parent or the executed block: the
// validator set a span-boundary header carries, the KIP-1559 parameters in a
// London header's vanity, and the system transactions a block owes. geth's
// clique makes the same checks from block validation (consensus.StateHeaderVerifier)
// and from Finalize; here they run from Initialize, on the parent's post-state,
// and from Finalize, so a block geth rejects is a block erigon rejects.

var (
	// errMismatchingKIP1559Params is returned if a block's vanity carries KIP-1559
	// parameters other than the ones StakeManager has at its parent.
	errMismatchingKIP1559Params = errors.New("mismatching KIP-1559 parameters in extra-data")

	// errUnexpectedSystemTx is returned if a block carries a system transaction
	// that none of the block's system calls owes.
	errUnexpectedSystemTx = errors.New("unexpected system transaction")

	// errMissingSystemTx is returned if a block leaves out a system transaction it owes.
	errMissingSystemTx = errors.New("missing system transaction")

	selInitKIP1559 = crypto.Keccak256([]byte("initKIP1559(uint256,uint256,uint256,uint16,uint256,uint256)"))[:4]
)

// spanReadGas is the gas geth gives the eth_call that reads the validator set
// (math.MaxUint64 / 2): V3's getValidators does not fit the 30M budget of an
// ordinary system call.
const spanReadGas = uint64(math.MaxUint64 / 2)

// spanReadCall returns the system call that reads the validator-set contract on
// st with header as the EVM block context, with the gas the read needs.
func (c *Clique) spanReadCall(st *state.IntraBlockState, header *types.Header) rules.SystemCall {
	return func(contract accounts.Address, data []byte) ([]byte, error) {
		return protocol.SysCallContractWithGas(contract, data, c.ChainConfig, st, header, c, true, vm.Config{}, spanReadGas)
	}
}

// validatorContractFor is geth's getValidatorContract: the validator-set
// contract in force at number.
func (c *Clique) validatorContractFor(number uint64) common.Address {
	if c.ChainConfig.IsChaophrayaBangkok(number) && c.ChainConfig.Clique.ValidatorContractV2 != (common.Address{}) {
		return c.ChainConfig.Clique.ValidatorContractV2
	}
	return c.ChainConfig.Clique.ValidatorContract
}

// spanExtraBytes returns the bytes a span-boundary header carries between the
// vanity and the seal: the validator set of the span starting at number+1
// followed by the stake manager, slash manager and official-node (super-node
// from Basel) addresses, as the validator-set contract holds them on the state
// syscall reads. Prepare writes these bytes and verifySpanExtra checks them, so
// both read the contract at the parent.
func (c *Clique) spanExtraBytes(syscall rules.SystemCall, number uint64) ([]byte, error) {
	validators, sc, err := c.getValidatorsAndContractsView(syscall, accounts.InternAddress(c.validatorContractFor(number)), number+1)
	if err != nil {
		return nil, err
	}
	extra := make([]byte, 0, len(validators)*validatorBytesLength+contractBytesLength)
	for _, v := range validators {
		extra = append(extra, v.HeaderBytes()...)
	}
	extra = append(extra, sc.StakeManager.Bytes()...)
	extra = append(extra, sc.SlashManager.Bytes()...)
	if c.ChainConfig.IsBasel(number) {
		extra = append(extra, sc.SuperNode.Bytes()...)
	} else {
		extra = append(extra, sc.OfficialNode.Bytes()...)
	}
	return extra, nil
}

// verifySpanExtra checks, on a span-boundary header, that the validator set and
// system-contract addresses in the extra-data are the ones the validator-set
// contract holds at the parent, which syscall must read. The snapshot adopts
// those bytes as the next span's validator set at header verification, which
// has no state to check them against. A contract read that fails is an error,
// not a pass.
func (c *Clique) verifySpanExtra(header *types.Header, syscall rules.SystemCall) error {
	number := header.Number.Uint64()
	if !isNextBlockPoS(c.ChainConfig, number) || !needToUpdateValidatorList(c.ChainConfig, number) {
		return nil
	}
	if len(header.Extra) < ExtraVanity+ExtraSeal {
		return errMissingSignature
	}
	want, err := c.spanExtraBytes(syscall, number)
	if err != nil {
		return fmt.Errorf("span block %d: validator set unreadable at parent %x: %w", number, header.ParentHash, err)
	}
	if have := header.Extra[ExtraVanity : len(header.Extra)-ExtraSeal]; !bytes.Equal(have, want) {
		return errMismatchingSpanValidators
	}
	return nil
}

// verifyKIP1559Vanity checks the KIP-1559 parameters in the vanity of a London
// header against StakeManager at the parent: st is the parent's post-state and
// parent the EVM block context, as Finalize(parent) reads them. Header
// verification prices the block with its own vanity, so without this a proposer
// could set its own base fee.
func (c *Clique) verifyKIP1559Vanity(chain rules.ChainHeaderReader, header, parent *types.Header, st *state.IntraBlockState, syscall rules.SysCallCustom) error {
	number := header.Number.Uint64()
	if !misc.UsesKIP1559(c.ChainConfig) || !c.ChainConfig.IsLondon(number) {
		return nil
	}
	if len(header.Extra) < ExtraVanity {
		return errMissingVanity
	}
	c.recordKIP1559Params(chain, parent, st, syscall)
	p, ok := c.kip1559Params(parent)
	if !ok {
		return fmt.Errorf("block %d: KIP-1559 parameters unreadable at parent %x", number, header.ParentHash)
	}
	want := make([]byte, ExtraVanity)
	if err := putKIP1559Vanity(want, p); err != nil {
		return err
	}
	if have := header.Extra[:ExtraVanity]; !bytes.Equal(have, want) {
		return fmt.Errorf("%w: block %d has %x, want %x", errMismatchingKIP1559Params, number, have, want)
	}
	return nil
}

// systemTxKind is one system transaction a block's system calls may issue.
type systemTxKind struct {
	name     string
	to       common.Address
	selector []byte
	required bool
}

// isToSystemContract is geth's rule for the recipients of system transactions.
func (c *Clique) isToSystemContract(to common.Address, snap *Snapshot) bool {
	if to == (common.Address{}) {
		return false
	}
	return to == c.ChainConfig.Clique.ValidatorContractV2 ||
		to == c.ChainConfig.Clique.ValidatorContract ||
		to == snap.SystemContracts.StakeManager ||
		to == snap.SystemContracts.SlashManager
}

// verifySystemTxs checks that the system transactions in txs are exactly the
// ones the block owes, in the order geth's Finalize issues them: initialSuperNode
// on the Basel block, initKIP1559 on the London block, commitSpan on a span
// commitment block, slash when an out-of-turn block is sealed by the official
// or super node, and distributeReward when the block collected fees. The two
// state-dependent ones (slash of an already slashed validator, distributeReward
// with nothing to distribute) are allowed to be absent; distributeReward is
// required when the block's user transactions paid fees. Every system
// transaction in the body has to be owed: an extra one, or one out of order, is
// an invalid block, as it is for geth.
//
// A system transaction is, as in geth: sent by the coinbase, with a zero fee
// cap, to a system contract. receipts may be nil or shorter than txs, in which
// case the fee-based requirement is not made.
func (c *Clique) verifySystemTxs(header *types.Header, txs types.Transactions, receipts types.Receipts, snap *Snapshot) error {
	number := header.Number.Uint64()
	signer, err := ecrecover(header, c.signatures)
	if err != nil {
		return err
	}
	cfg := c.ChainConfig

	// Fees the user transactions paid, as geth's SystemAddress pot sees them.
	fees := new(uint256.Int)
	feesKnown := len(receipts) == len(txs)
	txSigner := types.MakeSigner(cfg, number, header.Time)

	var owed []systemTxKind
	if cfg.BaselBlock != nil && cfg.BaselBlock.Block != nil && cfg.IsBasel(number) && number == *cfg.BaselBlock.Block {
		owed = append(owed, systemTxKind{"initialSuperNode", snap.SystemContracts.StakeManager, selInitialSuperNode, true})
	}
	if cfg.LondonBlock != nil && number == cfg.LondonBlock.Uint64() && cfg.IsChaophraya(number) {
		owed = append(owed, systemTxKind{"initKIP1559", snap.SystemContracts.StakeManager, selInitKIP1559, true})
	}
	if isSpanCommitmentBlock(cfg, number) {
		owed = append(owed, systemTxKind{"commitSpan", c.validatorContractFor(number), selCommitSpan, true})
	}
	if !isInturnDifficulty(header.Difficulty) && (signer == snap.SystemContracts.OfficialNode || signer == snap.SystemContracts.SuperNode) {
		owed = append(owed, systemTxKind{"slash", snap.SystemContracts.SlashManager, selSlash, false})
	}
	distribute := len(owed)
	owed = append(owed, systemTxKind{"distributeReward", snap.SystemContracts.StakeManager, selDistributeReward, false})

	next := 0
	for i, tx := range txs {
		to := tx.GetTo()
		isSystem := tx.GetFeeCap().IsZero() && to != nil && c.isToSystemContract(*to, snap)
		if isSystem {
			from, err := tx.Sender(*txSigner)
			if err != nil {
				return fmt.Errorf("block %d tx %d: %w", number, i, err)
			}
			isSystem = from == accounts.InternAddress(header.Coinbase)
		}
		if !isSystem {
			if feesKnown {
				price := tx.GetFeeCap()
				if cfg.IsLondon(number) && header.BaseFee != nil {
					price = new(uint256.Int).Add(header.BaseFee, tx.GetEffectiveGasTip(header.BaseFee))
				}
				fees.Add(fees, new(uint256.Int).Mul(uint256.NewInt(receipts[i].GasUsed), price))
			}
			continue
		}
		data := tx.GetData()
		matched := false
		for next < len(owed) {
			k := owed[next]
			next++
			if *to == k.to && len(data) >= 4 && bytes.Equal(data[:4], k.selector) {
				matched = true
				break
			}
			if k.required {
				return fmt.Errorf("%w: block %d owes %s before tx %d", errMissingSystemTx, number, k.name, i)
			}
		}
		if !matched {
			return fmt.Errorf("%w: block %d tx %d %v to %s", errUnexpectedSystemTx, number, i, tx.Hash(), to.Hex())
		}
	}
	for ; next < len(owed); next++ {
		k := owed[next]
		if k.required || (next == distribute && feesKnown && !fees.IsZero()) {
			return fmt.Errorf("%w: block %d owes %s", errMissingSystemTx, number, k.name)
		}
	}
	return nil
}
