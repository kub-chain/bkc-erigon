// Copyright 2017 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package clique

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/empty"
	"github.com/erigontech/erigon/common/length"
	"github.com/erigontech/erigon/execution/protocol/misc"
	"github.com/erigontech/erigon/execution/protocol/rules"
	"github.com/erigontech/erigon/execution/types"
)

const maxGasLimit = uint64(0x7fffffffffffffff) // 2^63-1

// verifyHeader checks whether a header conforms to the consensus rules. The
// caller may optionally pass in a batch of parents (ascending order) to avoid
// looking those up from the database.
func (c *Clique) verifyHeader(chain rules.ChainHeaderReader, header *types.Header, parents []*types.Header) error {
	number := header.Number.Uint64()

	now := time.Now()
	nowUnix := now.Unix()

	// Don't waste time checking blocks from the future
	if header.Time > uint64(nowUnix) {
		return rules.ErrFutureBlock
	}

	// Checkpoint blocks need to enforce zero beneficiary
	checkpoint := isOnEpochStart(chain.Config(), number)
	if chain.Config().IsErawan(number) {
		voteAddr := c.getVoteAddrFromHeader(header)
		if checkpoint && voteAddr != (common.Address{}) {
			return errInvalidCheckpointBeneficiary
		}
	} else {
		if checkpoint && header.Coinbase != (common.Address{}) {
			return errInvalidCheckpointBeneficiary
		}
		if header.MixDigest != (common.Hash{}) {
			return errInvalidMixDigest
		}
	}

	// Nonces must be 0x00..0 or 0xff..f, zeroes enforced on checkpoints
	if !bytes.Equal(header.Nonce[:], NonceAuthVote) && !bytes.Equal(header.Nonce[:], nonceDropVote) {
		return errInvalidVote
	}
	if checkpoint && !bytes.Equal(header.Nonce[:], nonceDropVote) {
		return errInvalidCheckpointVote
	}

	// Check that the extra-data contains both the vanity and signature
	if len(header.Extra) < ExtraVanity {
		return errMissingVanity
	}
	if len(header.Extra) < ExtraVanity+ExtraSeal {
		return errMissingSignature
	}

	// Ensure that the extra-data contains a signer list on checkpoint, but none otherwise
	signersBytes := len(header.Extra) - ExtraVanity - ExtraSeal

	signerBytesLength := length.Addr
	if isNextBlockPoS(c.ChainConfig, number) {
		checkpoint = needToUpdateValidatorList(c.ChainConfig, number)
		if checkpoint {
			signerBytesLength = length.Addr * 2
			signersBytes -= contractBytesLength
		}
	}

	// Basel transition block (+1): treat as checkpoint
	if c.ChainConfig.BaselBlock != nil && c.ChainConfig.BaselBlock.Block != nil &&
		number == *c.ChainConfig.BaselBlock.Block+1 {
		checkpoint = true
	}

	if !checkpoint && signersBytes != 0 {
		return errExtraSigners
	}
	if checkpoint && signersBytes%signerBytesLength != 0 {
		return errInvalidCheckpointSigners
	}

	// Ensure that the block doesn't contain any uncles
	if header.UncleHash != uncleHash {
		return errInvalidUncleHash
	}

	// Ensure that the block's difficulty is meaningful
	if number > 0 {
		if !chain.Config().IsChaophraya(number) {
			if header.Difficulty.IsZero() || (!isInturnDifficulty(header.Difficulty) && !isNoturnDifficulty(header.Difficulty)) {
				return errInvalidDifficulty
			}
		}
	}

	// Verify that the gas limit is <= 2^63-1
	if header.GasLimit > maxGasLimit {
		return fmt.Errorf("invalid gasLimit: have %v, max %v", header.GasLimit, maxGasLimit)
	}

	// Post-merge header fields, as geth's clique verifyHeader checks them. Clique runs
	// without a beacon consensus layer, so every CL-sourced field must carry its
	// deterministic empty value once its fork is active, and be nil before it. BKC
	// has no blobs: blob gas used and excess blob gas are always zero.
	if c.ChainConfig.IsShanghai(number, header.Time) {
		if header.WithdrawalsHash == nil {
			return fmt.Errorf("missing withdrawals hash post-Shanghai at block %d", number)
		}
		if *header.WithdrawalsHash != empty.WithdrawalsHash {
			return fmt.Errorf("invalid withdrawalsHash: have %x, expected empty %x", *header.WithdrawalsHash, empty.WithdrawalsHash)
		}
	} else if header.WithdrawalsHash != nil {
		return rules.ErrUnexpectedWithdrawals
	}
	if c.ChainConfig.IsCancun(number, header.Time) {
		if header.BlobGasUsed == nil || *header.BlobGasUsed != 0 {
			return fmt.Errorf("invalid blobGasUsed at block %d: expected 0 on clique", number)
		}
		if header.ExcessBlobGas == nil || *header.ExcessBlobGas != 0 {
			return fmt.Errorf("invalid excessBlobGas at block %d: expected 0 on clique", number)
		}
		if header.ParentBeaconBlockRoot == nil || *header.ParentBeaconBlockRoot != (common.Hash{}) {
			return fmt.Errorf("invalid parentBeaconRoot at block %d: expected zero hash on clique", number)
		}
	} else if header.BlobGasUsed != nil || header.ExcessBlobGas != nil || header.ParentBeaconBlockRoot != nil {
		return fmt.Errorf("unexpected Cancun header fields pre-Cancun at block %d", number)
	}
	if c.ChainConfig.IsPrague(number, header.Time) {
		if header.RequestsHash == nil || *header.RequestsHash != empty.RequestsHash {
			return fmt.Errorf("invalid requestsHash at block %d: expected empty %x on clique", number, empty.RequestsHash)
		}
	} else if header.RequestsHash != nil {
		return fmt.Errorf("unexpected requestsHash pre-Prague at block %d", number)
	}

	// All basic checks passed, verify cascading fields
	return c.verifyCascadingFields(chain, header, parents)
}

// verifyKIP1559Header checks the header's base fee and gas limit against the
// KIP-1559 parameters geth prices it with. Those live in contract state, which a
// header verifier does not have; they are recorded by Initialize of the parent
// (see kip1559.go). Without that record only the state-free check is possible:
// guessing the parameters is what splits the chain.
func (c *Clique) verifyKIP1559Header(chain rules.ChainHeaderReader, parent, header *types.Header) error {
	if !misc.UsesKIP1559(chain.Config()) {
		return misc.VerifyEip1559Header(chain.Config(), parent, header, false)
	}
	p, prevKnown, ok := c.kip1559Params(parent)
	if !ok {
		if header.BaseFee == nil {
			return errors.New("header is missing baseFee")
		}
		c.logger.Trace("[Clique] KIP-1559 parameters not recorded, skipping baseFee check", "number", header.Number)
		return nil
	}
	// The gas limit can only be bounded when the previous elasticity is known, or
	// when this is the fork block, whose rescale does not depend on it.
	skipGasLimit := !prevKnown && chain.Config().IsLondon(parent.Number.Uint64())
	return misc.VerifyEip1559HeaderWithParams(chain.Config(), parent, header, p, skipGasLimit)
}

func (c *Clique) getVoteAddrFromHeader(header *types.Header) common.Address {
	if c.ChainConfig.IsErawan(header.Number.Uint64()) {
		return common.BytesToAddress(header.MixDigest[(length.Hash - length.Addr):])
	}
	return header.Coinbase
}

// verifyCascadingFields verifies all the header fields that are not standalone.
func (c *Clique) verifyCascadingFields(chain rules.ChainHeaderReader, header *types.Header, parents []*types.Header) error {
	number := header.Number.Uint64()
	if number == 0 {
		return nil
	}

	var parent *types.Header
	if len(parents) > 0 {
		parent = parents[len(parents)-1]
	} else {
		parent = chain.GetHeader(header.ParentHash, number-1)
	}
	if parent == nil || parent.Number.Uint64() != number-1 || parent.Hash() != header.ParentHash {
		return rules.ErrUnknownAncestor
	}

	if parent.Time+chain.Config().CliqueBlockPeriod(number) > header.Time {
		return errInvalidTimestamp
	}

	if header.GasUsed > header.GasLimit {
		return fmt.Errorf("invalid gasUsed: have %d, gasLimit %d", header.GasUsed, header.GasLimit)
	}

	if !chain.Config().IsLondon(number) {
		if header.BaseFee != nil {
			return fmt.Errorf("invalid baseFee before fork: have %d, want <nil>", header.BaseFee)
		}
		if err := misc.VerifyGaslimit(parent.GasLimit, header.GasLimit); err != nil {
			return err
		}
	} else if err := c.verifyKIP1559Header(chain, parent, header); err != nil {
		return err
	}

	// Retrieve the snapshot needed to verify this header
	snap, err := c.Snapshot(chain, number-1, header.ParentHash, parents)
	if err != nil {
		return err
	}

	// If the block is a checkpoint block, verify the signer list
	if isOnEpochStart(chain.Config(), number) {
		signers := make([]byte, len(snap.Signers)*length.Addr)
		for i, signer := range snap.GetSigners() {
			copy(signers[i*length.Addr:], signer[:])
		}
		extraSuffix := len(header.Extra) - ExtraSeal
		if !chain.Config().IsChaophraya(number) {
			if !bytes.Equal(header.Extra[ExtraVanity:extraSuffix], signers) {
				return errMismatchingCheckpointSigners
			}
		}
	}

	// All basic checks passed, verify the seal
	if chain.Config().IsChaophraya(number) {
		return c.verifySealPoS(snap, header)
	}
	return c.verifySeal(chain, header, snap)
}

// verifySeal checks whether the signature contained in the header satisfies the
// consensus protocol requirements.
func (c *Clique) verifySeal(chain rules.ChainHeaderReader, header *types.Header, snap *Snapshot) error {
	number := header.Number.Uint64()
	if number == 0 {
		return errUnknownBlock
	}

	signer, err := ecrecover(header, c.signatures)
	if err != nil {
		return err
	}

	if _, ok := snap.Signers[signer]; !ok {
		return ErrUnauthorizedSigner
	}

	for seen, recent := range snap.Recents {
		if recent == signer {
			if limit := uint64(len(snap.Signers)/2 + 1); seen > number-limit {
				return ErrRecentlySigned
			}
		}
	}

	// Ensure that the difficulty corresponds to the turn-ness of the signer
	if !c.FakeDiff {
		inturn := snap.inturn(number, signer)
		if inturn && !isInturnDifficulty(header.Difficulty) {
			return errWrongDifficulty
		}
		if !inturn && !isNoturnDifficulty(header.Difficulty) {
			return errWrongDifficulty
		}
	}

	return nil
}

// verifySealPoS checks the seal for PoS (Chaophraya+) blocks.
func (c *Clique) verifySealPoS(snap *Snapshot, header *types.Header) error {
	number := header.Number.Uint64()
	if number == 0 {
		return errUnknownBlock
	}

	signer, err := ecrecover(header, c.signatures)
	if err != nil {
		return err
	}

	// Basel transition block (+1): read super node from header extra
	if c.ChainConfig.IsBasel(number) && c.ChainConfig.BaselBlock != nil && c.ChainConfig.BaselBlock.Block != nil &&
		number == *c.ChainConfig.BaselBlock.Block+1 {
		posBytes := header.Extra[ExtraVanity : len(header.Extra)-ExtraSeal]
		if len(posBytes) >= contractBytesLength {
			addressBytes := posBytes[len(posBytes)-contractBytesLength:]
			contracts, err := ParseAddressBytes(addressBytes)
			if err == nil && len(contracts) >= 3 {
				snap.SystemContracts.OfficialNode = common.Address{}
				snap.SystemContracts.SuperNode = *contracts[2]
			}
		}
	}

	if _, ok := snap.Signers[signer]; !ok && signer != snap.SystemContracts.OfficialNode && signer != snap.SystemContracts.SuperNode {
		return ErrUnauthorizedSigner
	}

	if isNoturnDifficulty(header.Difficulty) && signer != snap.SystemContracts.OfficialNode && signer != snap.SystemContracts.SuperNode {
		return errInvalidDifficulty
	}

	if !c.FakeDiff {
		inturn := snap.inturn(number, signer)
		if inturn && !isInturnDifficulty(header.Difficulty) {
			return errWrongDifficulty
		}
		if !inturn && !isNoturnDifficulty(header.Difficulty) {
			return errWrongDifficulty
		}
	}

	return nil
}
