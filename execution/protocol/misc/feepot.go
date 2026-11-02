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

package misc

import (
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/tracing"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm/evmtypes"
)

// BKC PoSA fee pot. From Chaophraya the fees of a block's transactions collect at
// params.SystemAddress instead of the coinbase. The block's distributeReward
// system transaction pays them to the StakeManager from the coinbase, so the pot
// is moved to the coinbase right before it runs. This is what geth does in
// Clique.distributeIncoming and core.ApplySystemTx; doing the same keeps the
// coinbase and pot balances that a transaction can read mid-block, and the
// tracers' view of them, the same in both clients.

// FeeRecipient returns the account the fees of a transaction in block blockNum
// are credited to: the fee pot on BKC from Chaophraya, the coinbase otherwise.
func FeeRecipient(config *chain.Config, blockNum uint64, coinbase accounts.Address) accounts.Address {
	if config.IsChaophraya(blockNum) {
		return params.SystemAddress
	}
	return coinbase
}

// DrainFeePot moves the whole fee pot to the coinbase. It is a no-op when the
// pot is empty.
func DrainFeePot(ibs evmtypes.IntraBlockState, coinbase accounts.Address) error {
	balance, err := ibs.GetBalance(params.SystemAddress)
	if err != nil {
		return err
	}
	if balance.IsZero() {
		return nil
	}
	if err := ibs.SubBalance(params.SystemAddress, balance, tracing.BalanceChangeUnspecified); err != nil {
		return err
	}
	return ibs.AddBalance(coinbase, balance, tracing.BalanceIncreaseRewardTransactionFee)
}
