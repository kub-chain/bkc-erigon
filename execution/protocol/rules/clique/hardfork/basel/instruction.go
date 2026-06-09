package basel

import (
	"fmt"
	"math/big"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/execution/protocol/rules/clique/hardfork"
	"github.com/erigontech/erigon/execution/state"
)

// StakeManager storage slots
const (
	slotPoolAmount           = 9
	slotOfficialAmount       = 11
	slotValidatorAddressToID = 20
	slotValidatorList        = 21
	slotMinimalList          = 22
	slotOfficialSignerOld    = 18
	slotOfficialSignerNew    = 19
	slotSuperNodeOld         = 30
	slotSuperNodeNew         = 31
)

// NFT contract storage slots
const (
	slotHolderTokens       = 1
	slotTokenOwners        = 2
	slotTokenOwnersIndexes = 3
)

const slotIsOfficialPool = 19

type BaselParams struct {
	StakeManagerV3             common.Address
	StakeManagerStorageV3      common.Address
	BKCValidatorSetV3          common.Address
	StakeManagerVaultV3        common.Address
	NftContractV3              common.Address
	OfficialNodeValidatorShare common.Address
	SlashManagerV3             common.Address
	SuperNodeAddress           common.Address
	SuperNodeOwnerAddress      common.Address
	BaselBlock                 *uint64
}

func New(st *state.IntraBlockState, params BaselParams) (hardfork.HardForkInstruction, uint64, common.Address, error) {
	if params.StakeManagerV3 == (common.Address{}) {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel hardfork requires StakeManagerV3 address")
	}
	if params.StakeManagerStorageV3 == (common.Address{}) {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel hardfork requires StakeManagerStorageV3 address")
	}
	if params.SlashManagerV3 == (common.Address{}) {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel hardfork requires SlashManagerV3 address")
	}
	if params.NftContractV3 == (common.Address{}) {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel hardfork requires NftContractV3 address")
	}
	if params.BKCValidatorSetV3 == (common.Address{}) {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel hardfork requires BKCValidatorSetV3 address")
	}
	if params.BaselBlock == nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: BaselBlock is nil")
	}

	instr := hardfork.HardForkInstruction{
		Name:    "Basel",
		Storage: make(map[common.Address]map[common.Hash]common.Hash),
		Code:    make(map[common.Address][]byte),
	}

	instr.Code[params.StakeManagerV3] = StakeManagerV3ByteCode
	instr.Code[params.StakeManagerStorageV3] = StakeManagerStorageV3ByteCode
	instr.Code[params.SlashManagerV3] = SlashManagerV3ByteCode
	instr.Code[params.NftContractV3] = NftContractV3ByteCode
	instr.Code[params.BKCValidatorSetV3] = BKCValidatorSetV3ByteCode

	totalSupplySlot := common.BigToHash(big.NewInt(slotTokenOwners))
	nextValidatorIdValue, err := hardfork.GetStateH(st, params.NftContractV3, totalSupplySlot)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read NftContractV3 token owners: %w", err)
	}
	nextValidatorId := nextValidatorIdValue.Uint64()
	nextLength := nextValidatorId + 1

	poolAmountSlot := common.BigToHash(big.NewInt(slotPoolAmount))
	poolAmountValue, err := hardfork.GetStateH(st, params.StakeManagerStorageV3, poolAmountSlot)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read poolAmount: %w", err)
	}
	newPoolAmount := poolAmountValue.Uint64() + 1

	nextValidatorSlotInt := new(big.Int).SetBytes(getValidatorSlot(slotValidatorList, nextValidatorId).Bytes())

	validatorIdsArrayLengthSlot := getMappingSlot(common.BytesToHash(params.SuperNodeAddress.Bytes()), slotValidatorAddressToID)
	validatorIdsArrayDataSlot := crypto.Keccak256Hash(validatorIdsArrayLengthSlot.Bytes())
	validatorIdsArrayElement0Slot := common.BigToHash(new(big.Int).SetBytes(validatorIdsArrayDataSlot.Bytes()))

	minimalValidatorListLengthSlot := common.BigToHash(big.NewInt(slotMinimalList))
	currentMinimalListLengthValue, err := hardfork.GetStateH(st, params.StakeManagerStorageV3, minimalValidatorListLengthSlot)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read minimalList length: %w", err)
	}
	currentMinimalListLength := currentMinimalListLengthValue.Uint64()
	minimalValidatorListDataSlotInt := crypto.Keccak256Hash(minimalValidatorListLengthSlot.Bytes()).Big()

	minimalValidatorListDataIndexes := getMappingSlot(common.BytesToHash(params.SuperNodeAddress.Bytes()), uint64(slotMinimalList+1))

	tmpUint256 := new(big.Int).SetBytes(params.SuperNodeAddress.Bytes())
	shiftedBlockNumber := new(big.Int).Lsh(new(big.Int).Add(new(big.Int).SetUint64(*params.BaselBlock), big.NewInt(1)), 160)
	superNodeAndValidBlock := new(big.Int).Add(tmpUint256, shiftedBlockNumber)

	slotOfficialSignerNewHash := common.BigToHash(big.NewInt(slotOfficialSignerNew))
	currentOfficialNodeSigner, err := hardfork.GetStateH(st, params.StakeManagerStorageV3, slotOfficialSignerNewHash)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read officialSignerNew: %w", err)
	}
	newOfficialNodeSigner := new(big.Int).Add(new(big.Int).SetBytes(common.Address{}.Bytes()), shiftedBlockNumber)

	instr.Storage[params.StakeManagerStorageV3] = map[common.Hash]common.Hash{
		common.BigToHash(big.NewInt(1)): common.BytesToHash(params.StakeManagerV3.Bytes()),

		common.BigToHash(big.NewInt(slotSuperNodeOld)): common.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000000"),
		common.BigToHash(big.NewInt(slotSuperNodeNew)): common.BigToHash(superNodeAndValidBlock),

		common.BigToHash(big.NewInt(slotOfficialSignerNew)): common.BigToHash(newOfficialNodeSigner),
		common.BigToHash(big.NewInt(slotOfficialSignerOld)): common.BigToHash(currentOfficialNodeSigner.ToBig()),

		common.BigToHash(new(big.Int).Add(nextValidatorSlotInt, big.NewInt(0))): common.BigToHash(big.NewInt(0)),
		common.BigToHash(new(big.Int).Add(nextValidatorSlotInt, big.NewInt(1))): common.BigToHash(big.NewInt(0)),
		common.BigToHash(new(big.Int).Add(nextValidatorSlotInt, big.NewInt(2))): common.BigToHash(big.NewInt(0)),
		common.BigToHash(new(big.Int).Add(nextValidatorSlotInt, big.NewInt(3))): common.BigToHash(big.NewInt(0)),
		common.BigToHash(new(big.Int).Add(nextValidatorSlotInt, big.NewInt(4))): common.BytesToHash(params.SuperNodeAddress.Bytes()),
		common.BigToHash(new(big.Int).Add(nextValidatorSlotInt, big.NewInt(5))): packValidatorShareAndRates(common.Address{}, 1, 0, 0),

		common.BigToHash(big.NewInt(slotValidatorList)): common.BigToHash(new(big.Int).SetUint64(nextLength)),

		validatorIdsArrayLengthSlot:   common.BigToHash(big.NewInt(1)),
		validatorIdsArrayElement0Slot: common.BigToHash(new(big.Int).SetUint64(nextValidatorId)),

		common.BigToHash(minimalValidatorListLengthSlot.Big()):                                                           common.BigToHash(big.NewInt(int64(currentMinimalListLength + 1))),
		common.BigToHash(new(big.Int).Add(minimalValidatorListDataSlotInt, big.NewInt(int64(currentMinimalListLength)))): common.BytesToHash(params.SuperNodeAddress.Bytes()),
		common.BigToHash(minimalValidatorListDataIndexes.Big()):                                                          common.BigToHash(big.NewInt(int64(currentMinimalListLength + 1))),

		common.BigToHash(big.NewInt(slotOfficialAmount)): common.BigToHash(common.Big0),
		common.BigToHash(big.NewInt(slotPoolAmount)):     common.BigToHash(big.NewInt(int64(newPoolAmount))),
	}

	tokenOwnerSlotLength := common.BigToHash(big.NewInt(slotTokenOwners))
	tokenOwnerDataSlot := crypto.Keccak256Hash(tokenOwnerSlotLength.Bytes())
	tokenOwnerDataSlotInt := new(big.Int).Add(
		tokenOwnerDataSlot.Big(),
		big.NewInt(int64(nextValidatorId)*2))

	tokenIdHash := common.BigToHash(big.NewInt(int64(nextValidatorId)))
	indexesSlot := getMappingSlot(tokenIdHash, slotTokenOwnersIndexes)

	holderArraySlot := getMappingSlot(common.BytesToHash(params.SuperNodeOwnerAddress.Bytes()), slotHolderTokens)
	currentHolderTokenCount, err := hardfork.GetStateH(st, params.NftContractV3, holderArraySlot)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read holderTokenCount: %w", err)
	}
	newHolderTokenCount := currentHolderTokenCount.Uint64() + 1

	holderArraySlotInt := holderArraySlot.Big()
	holderArrayDataSlotInt := crypto.Keccak256Hash(holderArraySlot.Bytes()).Big()
	newTokenPosition := currentHolderTokenCount.Uint64()
	holderTokenArrayElementSlot := new(big.Int).Add(holderArrayDataSlotInt, big.NewInt(int64(newTokenPosition)))
	holderIndexesSlot := getHolderTokenIndexSlot(holderArraySlot, uint64(nextValidatorId))

	instr.Storage[params.BKCValidatorSetV3] = map[common.Hash]common.Hash{
		common.BigToHash(big.NewInt(3)): common.BytesToHash(params.StakeManagerStorageV3.Bytes()),
	}

	instr.Storage[params.NftContractV3] = map[common.Hash]common.Hash{
		common.BigToHash(big.NewInt(12)):                                         common.BytesToHash(params.StakeManagerStorageV3.Bytes()),
		common.BigToHash(big.NewInt(slotTokenOwners)):                            common.BigToHash(big.NewInt(int64(nextLength))),
		common.BigToHash(new(big.Int).Add(tokenOwnerDataSlotInt, big.NewInt(0))): common.BigToHash(big.NewInt(int64(nextValidatorId))),
		common.BigToHash(new(big.Int).Add(tokenOwnerDataSlotInt, big.NewInt(1))): common.BytesToHash(params.SuperNodeOwnerAddress.Bytes()),
		common.BigToHash(indexesSlot.Big()):                                      common.BigToHash(big.NewInt(int64(nextLength))),
		common.BigToHash(holderArraySlotInt):                                     common.BigToHash(big.NewInt(int64(newHolderTokenCount))),
		common.BigToHash(holderTokenArrayElementSlot):                            common.BigToHash(big.NewInt(int64(nextValidatorId))),
		common.BigToHash(holderIndexesSlot.Big()):                                common.BigToHash(big.NewInt(int64(newHolderTokenCount))),
	}

	isOfficialSlot := common.BigToHash(big.NewInt(slotIsOfficialPool))
	isOfficialData, err := hardfork.GetStateH(st, params.OfficialNodeValidatorShare, isOfficialSlot)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read isOfficialPool: %w", err)
	}
	isOfficialDataBytes := isOfficialData.Bytes32()
	isOfficialDataBytes[11] = 0x00

	instr.Storage[params.OfficialNodeValidatorShare] = map[common.Hash]common.Hash{
		common.BigToHash(big.NewInt(slotIsOfficialPool)): common.BytesToHash(isOfficialDataBytes[:]),
	}

	slot1 := common.BigToHash(big.NewInt(1))
	slot2 := common.BigToHash(big.NewInt(2))
	slot3 := common.BigToHash(big.NewInt(3))
	slot4 := common.BigToHash(big.NewInt(4))
	slot8 := common.BigToHash(big.NewInt(8))

	committeeAddress, err := hardfork.GetStateH(st, params.StakeManagerV3, slot1)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read committee: %w", err)
	}
	callHelperAddress, err := hardfork.GetStateH(st, params.StakeManagerV3, slot2)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read callHelper: %w", err)
	}
	transferRouterAddress, err := hardfork.GetStateH(st, params.StakeManagerV3, slot3)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read transferRouter: %w", err)
	}
	officialPoolStakerAddress, err := hardfork.GetStateH(st, params.StakeManagerV3, slot4)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read officialPoolStaker: %w", err)
	}
	kkubAddress, err := hardfork.GetStateH(st, params.StakeManagerV3, slot8)
	if err != nil {
		return hardfork.HardForkInstruction{}, 0, common.Address{}, fmt.Errorf("Basel: read kkub: %w", err)
	}

	instr.Storage[params.StakeManagerV3] = map[common.Hash]common.Hash{
		common.BigToHash(big.NewInt(0)): common.BigToHash(big.NewInt(1)),

		common.BigToHash(big.NewInt(1)): common.BytesToHash(committeeAddress.Bytes()),
		common.BigToHash(big.NewInt(2)): common.BytesToHash(callHelperAddress.Bytes()),
		common.BigToHash(big.NewInt(3)): common.BytesToHash(transferRouterAddress.Bytes()),
		common.BigToHash(big.NewInt(4)): common.BytesToHash(officialPoolStakerAddress.Bytes()),
		common.BigToHash(big.NewInt(8)): common.BytesToHash(kkubAddress.Bytes()),

		common.BigToHash(big.NewInt(5)): common.BytesToHash(params.StakeManagerStorageV3.Bytes()),
		common.BigToHash(big.NewInt(6)): common.BytesToHash(params.StakeManagerVaultV3.Bytes()),
		common.BigToHash(big.NewInt(7)): common.BytesToHash(params.NftContractV3.Bytes()),
	}

	return instr, nextValidatorId, params.SuperNodeAddress, nil
}

func getMappingSlot(key common.Hash, baseSlot uint64) common.Hash {
	slotBytes := common.LeftPadBytes(new(big.Int).SetUint64(baseSlot).Bytes(), 32)
	data := append(key.Bytes(), slotBytes...)
	return crypto.Keccak256Hash(data)
}

func getValidatorSlot(baseSlot uint64, validatorId uint64) common.Hash {
	slotBytes := common.LeftPadBytes(new(big.Int).SetUint64(baseSlot).Bytes(), 32)
	arrayBase := crypto.Keccak256Hash(slotBytes)
	arrayBaseInt := new(big.Int).SetBytes(arrayBase.Bytes())
	offset := new(big.Int).Mul(new(big.Int).SetUint64(validatorId), big.NewInt(6))
	validatorSlot := new(big.Int).Add(arrayBaseInt, offset)
	return common.BytesToHash(validatorSlot.Bytes())
}

func getHolderTokenIndexSlot(holderSetBaseSlot common.Hash, tokenId uint64) common.Hash {
	indexesSlotBase := new(big.Int).Add(holderSetBaseSlot.Big(), big.NewInt(1))
	data := make([]byte, 64)
	tokenIdBytes := common.LeftPadBytes(new(big.Int).SetUint64(tokenId).Bytes(), 32)
	copy(data[0:32], tokenIdBytes)
	indexesSlotBytes := common.LeftPadBytes(indexesSlotBase.Bytes(), 32)
	copy(data[32:64], indexesSlotBytes)
	return crypto.Keccak256Hash(data)
}

func packValidatorShareAndRates(addr common.Address, status uint8, infraRate uint16, commissionRate uint16) common.Hash {
	result := new(big.Int)
	result.Or(result, new(big.Int).SetBytes(addr.Bytes()))
	result.Or(result, new(big.Int).Lsh(new(big.Int).SetUint64(uint64(status)), 160))
	result.Or(result, new(big.Int).Lsh(new(big.Int).SetUint64(uint64(infraRate)), 168))
	result.Or(result, new(big.Int).Lsh(new(big.Int).SetUint64(uint64(commissionRate)), 184))
	return common.BigToHash(result)
}
