package hardfork

import (
	"fmt"

	"github.com/holiman/uint256"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/execution/state"
	"github.com/erigontech/erigon/execution/tracing"
	"github.com/erigontech/erigon/execution/types/accounts"
)

type HardForkInstruction struct {
	Name    string
	Storage map[common.Address]map[common.Hash]common.Hash
	Code    map[common.Address][]byte
}

func ApplyHardfork(st *state.IntraBlockState, instr HardForkInstruction) error {
	for address, storage := range instr.Storage {
		a := accounts.InternAddress(address)
		for key, value := range storage {
			k := accounts.InternKey(key)
			v, overflow := uint256.FromBig(value.Big())
			if overflow {
				return fmt.Errorf("hardfork %s: value overflow converting %s", instr.Name, value.Hex())
			}
			if err := st.SetState(a, k, *v); err != nil {
				return fmt.Errorf("hardfork %s: SetState %s: %w", instr.Name, key.Hex(), err)
			}
		}
	}
	for address, bytecode := range instr.Code {
		a := accounts.InternAddress(address)
		if err := st.SetCode(a, bytecode, tracing.CodeChangeUnspecified); err != nil {
			return fmt.Errorf("hardfork %s: SetCode %s: %w", instr.Name, address.Hex(), err)
		}
	}
	return nil
}

// GetStateH reads a storage slot from state using common.Address / common.Hash.
func GetStateH(st *state.IntraBlockState, addr common.Address, slot common.Hash) (uint256.Int, error) {
	return st.GetState(accounts.InternAddress(addr), accounts.InternKey(slot))
}

// IntToHash converts a small slot number to a common.Hash (big-endian, right-aligned).
func IntToHash(storageSlot int) common.Hash {
	return common.BytesToHash([]byte{byte(storageSlot)})
}
