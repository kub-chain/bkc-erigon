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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	lru "github.com/hashicorp/golang-lru/arc/v2"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/length"
	"github.com/erigontech/erigon/db/kv"
	"github.com/erigontech/erigon/db/kv/dbutils"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/types"

	log "github.com/erigontech/erigon/common/log/v3"
)

// Vote represents a single vote that an authorized signer made to modify the
// list of authorizations.
type Vote struct {
	Signer    common.Address `json:"signer"`    // Authorized signer that cast this vote
	Block     uint64         `json:"block"`     // Block number the vote was cast in
	Address   common.Address `json:"address"`   // Account being voted on
	Authorize bool           `json:"authorize"` // Whether to authorize or deauthorize
}

// Tally is a simple vote tally to keep the current score of votes.
type Tally struct {
	Authorize bool `json:"authorize"` // Whether the vote is about authorizing or kicking someone
	Votes     int  `json:"votes"`     // Number of votes until now wanting to pass the proposal
}

// Snapshot is the state of the authorization voting at a given point in time.
type Snapshot struct {
	config *chain.Config

	Number          uint64                      `json:"number"`          // Block number where the snapshot was created
	Hash            common.Hash                 `json:"hash"`            // Block hash where the snapshot was created
	Signers         map[common.Address]struct{} `json:"signers"`         // Set of authorized signers at this moment
	Validators      []common.Address            `json:"validators"`      // Validator set at this moment
	Recents         map[uint64]common.Address   `json:"recents"`         // Set of recent signers for spam protections
	Votes           []*Vote                     `json:"votes"`           // List of votes cast in chronological order
	Tally           map[common.Address]Tally    `json:"tally"`           // Current vote tally to avoid recalculating
	SystemContracts SystemContracts             `json:"systemContracts"` // System contract addresses
}

// SignersAscending implements the sort interface to allow sorting a list of addresses.
type SignersAscending []common.Address

func (s SignersAscending) Len() int           { return len(s) }
func (s SignersAscending) Less(i, j int) bool { return bytes.Compare(s[i][:], s[j][:]) < 0 }
func (s SignersAscending) Swap(i, j int)      { s[i], s[j] = s[j], s[i] }

// newSnapshot creates a new snapshot with the specified startup parameters.
func newSnapshot(config *chain.Config, number uint64, hash common.Hash, signers []common.Address) *Snapshot {
	snap := &Snapshot{
		config:     config,
		Number:     number,
		Hash:       hash,
		Signers:    make(map[common.Address]struct{}),
		Validators: make([]common.Address, 0),
		Recents:    make(map[uint64]common.Address),
		Tally:      make(map[common.Address]Tally),
	}
	for _, signer := range signers {
		snap.Signers[signer] = struct{}{}
	}
	return snap
}

// loadSnapshot loads an existing snapshot from the database.
func loadSnapshot(config *chain.Config, db kv.RwDB, num uint64, hash common.Hash) (*Snapshot, error) {
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	blob, err := tx.GetOne(kv.CliqueSeparate, SnapshotFullKey(num, hash))
	if err != nil {
		return nil, err
	}
	snap := new(Snapshot)
	if err := json.Unmarshal(blob, snap); err != nil {
		return nil, err
	}
	snap.config = config
	return snap, nil
}

var ErrNotFound = errors.New("not found")

func lastSnapshot(db kv.RwDB, logger log.Logger) (uint64, error) {
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	lastEnc, err := tx.GetOne(kv.CliqueLastSnapshot, LastSnapshotKey())
	if err != nil {
		return 0, fmt.Errorf("failed check last clique snapshot: %w", err)
	}
	if len(lastEnc) == 0 {
		return 0, ErrNotFound
	}

	lastNum, err := dbutils.DecodeBlockNumber(lastEnc)
	if err != nil {
		logger.Error("can't decode last snapshot", "err", err)
		return 0, ErrNotFound
	}
	return lastNum, nil
}

// store inserts the snapshot into the database.
func (s *Snapshot) store(db kv.RwDB) error {
	blob, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return db.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Put(kv.CliqueSeparate, SnapshotFullKey(s.Number, s.Hash), blob)
	})
}

// validVote returns whether it makes sense to cast the specified vote.
func (s *Snapshot) validVote(address common.Address, authorize bool) bool {
	_, signer := s.Signers[address]
	return (signer && !authorize) || (!signer && authorize)
}

// cast adds a new vote into the tally.
func (s *Snapshot) cast(address common.Address, authorize bool) bool {
	if !s.validVote(address, authorize) {
		return false
	}
	if old, ok := s.Tally[address]; ok {
		old.Votes++
		s.Tally[address] = old
	} else {
		s.Tally[address] = Tally{Authorize: authorize, Votes: 1}
	}
	return true
}

// uncast removes a previously cast vote from the tally.
func (s *Snapshot) uncast(address common.Address, authorize bool) bool {
	tally, ok := s.Tally[address]
	if !ok {
		return false
	}
	if tally.Authorize != authorize {
		return false
	}
	if tally.Votes > 1 {
		tally.Votes--
		s.Tally[address] = tally
	} else {
		delete(s.Tally, address)
	}
	return true
}

// apply creates a new authorization snapshot by applying the given headers.
func (s *Snapshot) apply(sigcache *lru.ARCCache[common.Hash, common.Address], logger log.Logger, headers ...*types.Header) (*Snapshot, error) {
	if len(headers) == 0 {
		return s, nil
	}
	for i := 0; i < len(headers)-1; i++ {
		if headers[i+1].Number.Uint64() != headers[i].Number.Uint64()+1 {
			return nil, errInvalidVotingChain
		}
	}
	if headers[0].Number.Uint64() != s.Number+1 {
		return nil, errInvalidVotingChain
	}

	snap := s.copy()

	var (
		start  = time.Now()
		logged = time.Now()
	)

	for i, header := range headers {
		number := header.Number.Uint64()
		if s.config.Clique.Epoch > 0 && number%s.config.Clique.Epoch == 0 {
			snap.Votes = nil
			snap.Tally = make(map[common.Address]Tally)
		}
		if limit := uint64(len(snap.Signers)/2 + 1); number >= limit {
			delete(snap.Recents, number-limit)
		}

		signer, err := ecrecover(header, sigcache)
		if err != nil {
			return nil, err
		}

		if !s.config.IsChaophraya(number) {
			if _, ok := snap.Signers[signer]; !ok {
				return nil, ErrUnauthorizedSigner
			}
			for _, recent := range snap.Recents {
				if recent == signer {
					return nil, ErrRecentlySigned
				}
			}
		}

		// Basel transition block: read super node from header extra
		if s.config.IsBasel(number) && s.config.BaselBlock != nil && s.config.BaselBlock.Block != nil &&
			number == *s.config.BaselBlock.Block+1 {
			posBytes := header.Extra[ExtraVanity : len(header.Extra)-ExtraSeal]
			if len(posBytes) >= contractBytesLength {
				addressBytes := posBytes[len(posBytes)-contractBytesLength:]
				contracts, err := ParseAddressBytes(addressBytes)
				if err == nil && len(contracts) >= 3 {
					snap.SystemContracts.OfficialNode = common.Address{}
					snap.SystemContracts.SuperNode = *contracts[2]
				} else {
					log.Error("posBytes error in apply()", "posBytes", posBytes, "addressBytes", addressBytes)
				}
			} else {
				log.Error("posBytes error in apply(): too short", "bytes", posBytes)
			}
		}

		// Chaophraya transition: check authorization against official node
		if s.config.IsChaophraya(number) && s.config.IsBasel(number) && s.config.BaselBlock != nil && s.config.BaselBlock.Block != nil &&
			number == *s.config.BaselBlock.Block {
			if _, ok := snap.Signers[signer]; !ok && signer != snap.SystemContracts.OfficialNode {
				return nil, ErrUnauthorizedSigner
			}
		}

		// Post-Basel: check authorization against official node and super node
		if s.config.IsBasel(number) && s.config.BaselBlock != nil && s.config.BaselBlock.Block != nil &&
			number >= *s.config.BaselBlock.Block+1 {
			if _, ok := snap.Signers[signer]; !ok && signer != snap.SystemContracts.OfficialNode && signer != snap.SystemContracts.SuperNode {
				return nil, ErrUnauthorizedSigner
			}
		}

		// PoS validator list update
		if isNextBlockPoS(s.config, number) {
			if number > 0 && needToUpdateValidatorList(s.config, number) {
				posBytes := header.Extra[ExtraVanity : len(header.Extra)-ExtraSeal]
				if len(posBytes) < contractBytesLength {
					log.Error("posBytes error in apply()", "bytes", posBytes)
				} else {
					validatorBytes := posBytes[:len(posBytes)-contractBytesLength]
					addressBytes := posBytes[len(posBytes)-contractBytesLength:]
					contracts, err := ParseAddressBytes(addressBytes)
					if err != nil {
						log.Error("posBytes error", "posBytes", posBytes, "validatorBytes", validatorBytes, "addressBytes", addressBytes)
					} else {
						if len(contracts) < totalPosContracts {
							log.Error("some PoS contracts are missing", "require", totalPosContracts, "have", len(contracts))
						}
						newValArr, err := ParseValidatorsAndPower(validatorBytes)
						if err != nil {
							return nil, err
						}
						newVals := make(map[common.Address]struct{}, len(newValArr))
						validators := make([]common.Address, 0)
						for _, val := range newValArr {
							newVals[val.Address] = struct{}{}
							validators = append(validators, val.Address)
						}

						oldLimit := len(snap.Signers)/2 + 1
						newLimit := len(newVals)/2 + 1
						if newLimit < oldLimit {
							for i := 0; i < oldLimit-newLimit; i++ {
								delete(snap.Recents, number-uint64(newLimit)-uint64(i))
							}
						}

						snap.Signers = newVals
						snap.Validators = validators
						snap.SystemContracts.StakeManager = *contracts[0]
						snap.SystemContracts.SlashManager = *contracts[1]
						snap.SystemContracts.OfficialNode = *contracts[2]

						if s.config.IsBasel(number) {
							snap.SystemContracts.OfficialNode = common.Address{}
							snap.SystemContracts.SuperNode = *contracts[2]
						}
					}
				}
			}
		}

		snap.Recents[number] = signer

		// Tally up the new vote from the signer
		var authorize bool
		switch {
		case bytes.Equal(header.Nonce[:], NonceAuthVote):
			authorize = true
		case bytes.Equal(header.Nonce[:], nonceDropVote):
			authorize = false
		default:
			return nil, errInvalidVote
		}

		if !s.config.IsChaophraya(number) {
			voteAddr := s.getVoteAddr(header)
			for i, vote := range snap.Votes {
				if vote.Signer == signer && vote.Address == voteAddr {
					snap.uncast(vote.Address, vote.Authorize)
					snap.Votes = append(snap.Votes[:i], snap.Votes[i+1:]...)
					break
				}
			}

			if snap.cast(voteAddr, authorize) {
				snap.Votes = append(snap.Votes, &Vote{
					Signer:    signer,
					Block:     number,
					Address:   voteAddr,
					Authorize: authorize,
				})
			}

			if tally := snap.Tally[voteAddr]; tally.Votes > len(snap.Signers)/2 {
				if tally.Authorize {
					snap.Signers[voteAddr] = struct{}{}
				} else {
					delete(snap.Signers, voteAddr)
					if limit := uint64(len(snap.Signers)/2 + 1); number >= limit {
						delete(snap.Recents, number-limit)
					}
					for i := 0; i < len(snap.Votes); i++ {
						if snap.Votes[i].Signer == voteAddr {
							snap.uncast(snap.Votes[i].Address, snap.Votes[i].Authorize)
							snap.Votes = append(snap.Votes[:i], snap.Votes[i+1:]...)
							i--
						}
					}
				}
				for i := 0; i < len(snap.Votes); i++ {
					if snap.Votes[i].Address == voteAddr {
						snap.Votes = append(snap.Votes[:i], snap.Votes[i+1:]...)
						i--
					}
				}
				delete(snap.Tally, voteAddr)
			}
		}

		if time.Since(logged) > 8*time.Second {
			logger.Info("Reconstructing voting history", "processed", i, "total", len(headers), "elapsed", common.PrettyDuration(time.Since(start)))
			logged = time.Now()
		}
	}
	if time.Since(start) > 8*time.Second {
		logger.Info("Reconstructed voting history", "processed", len(headers), "elapsed", common.PrettyDuration(time.Since(start)))
	}

	snap.Number += uint64(len(headers))
	snap.Hash = headers[len(headers)-1].Hash()

	return snap, nil
}

// copy creates a deep copy of the snapshot.
func (s *Snapshot) copy() *Snapshot {
	cpy := &Snapshot{
		config:          s.config,
		Number:          s.Number,
		Hash:            s.Hash,
		Signers:         make(map[common.Address]struct{}),
		Validators:      s.Validators,
		SystemContracts: s.SystemContracts,
		Recents:         make(map[uint64]common.Address),
		Votes:           make([]*Vote, len(s.Votes)),
		Tally:           make(map[common.Address]Tally),
	}
	for signer := range s.Signers {
		cpy.Signers[signer] = struct{}{}
	}
	for block, signer := range s.Recents {
		cpy.Recents[block] = signer
	}
	for address, tally := range s.Tally {
		cpy.Tally[address] = tally
	}
	copy(cpy.Votes, s.Votes)
	return cpy
}

// GetSigners retrieves the list of authorized signers in ascending order.
func (s *Snapshot) GetSigners() []common.Address {
	sigs := make([]common.Address, 0, len(s.Signers))
	for sig := range s.Signers {
		sigs = append(sigs, sig)
	}
	sort.Sort(SignersAscending(sigs))
	return sigs
}

// inturn returns if a signer at a given block height is in-turn or not.
func (s *Snapshot) inturn(number uint64, signer common.Address) bool {
	if !s.config.IsChaophraya(number) {
		signers, offset := s.GetSigners(), 0
		for offset < len(signers) && signers[offset] != signer {
			offset++
		}
		return (number % uint64(len(signers))) == uint64(offset)
	}
	signers := s.Validators
	if len(signers) == 0 {
		return false
	}
	offset := number % uint64(len(signers))
	return signers[offset] == signer
}

// getInturnSigner returns the in-turn signer of the given block number (PoS only).
func (s *Snapshot) getInturnSigner(number uint64) common.Address {
	signers := s.Validators
	if len(signers) == 0 {
		return common.Address{}
	}
	offset := number % uint64(len(signers))
	return signers[offset]
}

// getVoteAddr returns the vote address encoded in a header.
func (s *Snapshot) getVoteAddr(header *types.Header) common.Address {
	if s.config.IsErawan(header.Number.Uint64()) {
		return common.BytesToAddress(header.MixDigest[(length.Hash - length.Addr):])
	}
	return header.Coinbase
}
