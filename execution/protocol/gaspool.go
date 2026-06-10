// Copyright 2015 The go-ethereum Authors
// (original work)
// Copyright 2024 The Erigon Authors
// (modifications)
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

package protocol

import (
	"fmt"
	"math"
	"sync"
)

// GasPool tracks the amount of gas available during execution of the transactions
// in a block. The zero value is a pool with zero gas available.
type GasPool struct {
	mu           sync.RWMutex
	gas, blobGas uint64
	reserved     uint64 // gas reserved for BKC Clique system txns; see Reserve
}

func NewGasPool(gas, blobGas uint64) *GasPool {
	return &GasPool{gas: gas, blobGas: blobGas}
}

func (gp *GasPool) Reset(amount, blobGas uint64) {
	if gp != nil {
		gp.mu.Lock()
		defer gp.mu.Unlock()
		gp.gas = amount
		gp.blobGas = blobGas
	}
}

// AddGas makes gas available for execution.
func (gp *GasPool) AddGas(amount uint64) *GasPool {
	if gp != nil {
		gp.mu.Lock()
		defer gp.mu.Unlock()
		if gp.gas > math.MaxUint64-amount {
			panic("gas pool pushed above uint64")
		}
		gp.gas += amount
	}
	return gp
}

// SubGas deducts the given amount from the pool if enough gas is
// available and returns an error otherwise.
func (gp *GasPool) SubGas(amount uint64) error {
	if gp != nil {
		gp.mu.Lock()
		defer gp.mu.Unlock()
		if gp.gas < amount {
			return ErrGasLimitReached
		}
		gp.gas -= amount
	}
	return nil
}

// Reserve sets aside gas for BKC Clique system txns appended in Finalize,
// mirroring geth's GasPool.Reserve (commit 769aca38, "feat: add reserved to
// gas pool"). During block production post-Chaophraya, geth reserves
// params.SystemTxsGas up front so user txns cannot fill the block past the
// point where system txns still fit, and excludes the reservation from
// Used() so header.GasUsed only reflects gas actually consumed.
//
// Erigon currently only syncs BKC, so nothing calls this yet; it exists so a
// future BKC block-production path can reproduce geth's reservation exactly.
func (gp *GasPool) Reserve(amount uint64) error {
	if err := gp.SubGas(amount); err != nil {
		return err
	}
	if gp != nil {
		gp.mu.Lock()
		defer gp.mu.Unlock()
		gp.reserved += amount
	}
	return nil
}

// Reserved returns the amount of gas set aside via Reserve.
func (gp *GasPool) Reserved() uint64 {
	if gp == nil {
		return 0
	}
	gp.mu.RLock()
	defer gp.mu.RUnlock()
	return gp.reserved
}

// Gas returns the amount of gas remaining in the pool.
func (gp *GasPool) Gas() uint64 {
	if gp == nil {
		return 0
	}
	gp.mu.RLock()
	defer gp.mu.RUnlock()
	return gp.gas
}

// AddBlobGas makes blob gas available for execution.
func (gp *GasPool) AddBlobGas(amount uint64) *GasPool {
	if gp != nil {
		gp.mu.Lock()
		defer gp.mu.Unlock()
		if gp.blobGas > math.MaxUint64-amount {
			panic("blob gas pool pushed above uint64")
		}
		gp.blobGas += amount
	}
	return gp
}

// SubBlobGas deducts the given amount from the pool if enough blob gas is available and returns an
// error otherwise.
func (gp *GasPool) SubBlobGas(amount uint64) error {
	if gp != nil {
		gp.mu.Lock()
		defer gp.mu.Unlock()
		if gp.blobGas < amount {
			return ErrBlobGasLimitReached
		}
		gp.blobGas -= amount
	}
	return nil
}

// BlobGas returns the amount of blob gas remaining in the pool.
func (gp *GasPool) BlobGas() uint64 {
	if gp == nil {
		return 0
	}
	gp.mu.RLock()
	defer gp.mu.RUnlock()
	return gp.blobGas
}

func (gp *GasPool) String() string {
	if gp == nil {
		return "gas: %0, blob_gas: 0"
	}
	gp.mu.RLock()
	defer gp.mu.RUnlock()
	return fmt.Sprintf("gas: %d, blob_gas: %d, reserved: %d", gp.gas, gp.blobGas, gp.reserved)
}
