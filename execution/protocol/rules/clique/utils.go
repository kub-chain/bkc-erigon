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
	"errors"
	"math/big"

	"github.com/erigontech/erigon/common"
)

// Validator holds the address and voting power of a validator.
type Validator struct {
	Address     common.Address
	VotingPower *big.Int
}

// HeaderBytes encodes the validator as 40 bytes for embedding in block extra data:
// 20 bytes address + 20 bytes big-endian power (right-aligned).
func (v *Validator) HeaderBytes() []byte {
	result := make([]byte, 40)
	copy(result[:20], v.Address.Bytes())
	if v.VotingPower != nil {
		pb := v.VotingPower.Bytes()
		copy(result[40-len(pb):], pb)
	}
	return result
}

// SystemContracts holds the addresses of BKC PoS system contracts.
type SystemContracts struct {
	StakeManager common.Address `json:"stakeManager"`
	SlashManager common.Address `json:"slashManager"`
	OfficialNode common.Address `json:"officialNode"`
	SuperNode    common.Address `json:"superNode"`
}

// ParseValidatorsAndPower parses a byte slice of validator entries.
// Each entry is 40 bytes: 20 bytes address + 20 bytes voting power.
func ParseValidatorsAndPower(b []byte) ([]*Validator, error) {
	if len(b)%validatorBytesLength != 0 {
		return nil, errors.New("invalid validators and power bytes")
	}
	result := make([]*Validator, len(b)/validatorBytesLength)
	for i := 0; i < len(b); i += validatorBytesLength {
		addrBytes := make([]byte, 20)
		copy(addrBytes, b[i:i+20])
		powerBytes := make([]byte, 20)
		copy(powerBytes, b[i+20:i+40])
		result[i/validatorBytesLength] = &Validator{
			Address:     common.BytesToAddress(addrBytes),
			VotingPower: new(big.Int).SetBytes(powerBytes),
		}
	}
	return result, nil
}

// ParseValidators parses a byte slice of validator entries, returning only addresses.
// Each entry is 40 bytes: 20 bytes address + 20 bytes power (power is ignored).
func ParseValidators(b []byte) ([]common.Address, error) {
	if len(b)%validatorBytesLength != 0 {
		return nil, errors.New("invalid validators bytes")
	}
	result := make([]common.Address, len(b)/validatorBytesLength)
	for i := 0; i < len(b); i += validatorBytesLength {
		addrBytes := make([]byte, 20)
		copy(addrBytes, b[i:i+20])
		result[i/validatorBytesLength] = common.BytesToAddress(addrBytes)
	}
	return result, nil
}

// ParseAddressBytes parses a byte slice of 20-byte address entries.
func ParseAddressBytes(b []byte) ([]*common.Address, error) {
	if len(b)%20 != 0 {
		return nil, errors.New("invalid address bytes")
	}
	result := make([]*common.Address, len(b)/20)
	for i := 0; i < len(b); i += 20 {
		address := make([]byte, 20)
		copy(address, b[i:i+20])
		addr := common.BytesToAddress(address)
		result[i/20] = &addr
	}
	return result, nil
}
