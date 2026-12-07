package keeper

import (
	"context"

	"cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/bze-alphateam/bze/x/dao/types"
)

// Top-up records hold the stake an address had in a source right before a
// top-up made while a proposal on the source was in voting. A proposal reads
// the first record at or after its submit height. Only the top-up hooks write
// them and only MsgCleanupTopUpRecords deletes them.

// topUpRecord is one stored record of a (source, address) pair.
type topUpRecord struct {
	height int64
	amount math.Int
}

// pairTopUpStore is the top-up store restricted to one (source, address)
// pair, keyed by height.
func (k Keeper) pairTopUpStore(ctx context.Context, source []byte, addr sdk.AccAddress) storetypes.KVStore {
	return k.getPrefixedStore(ctx, append(types.KeyPrefix(types.TopUpKeyPrefix), types.TopUpPrefix(source, addr)...))
}

// heightKey is the key of a record inside pairTopUpStore.
func heightKey(height int64) []byte {
	return sdk.Uint64ToBigEndian(uint64(height)) //nolint:gosec // block heights are never negative
}

func (k Keeper) setTopUpRecord(ctx context.Context, source []byte, addr sdk.AccAddress, height int64, amount math.Int) {
	bz, err := amount.Marshal()
	if err != nil {
		panic(err)
	}

	k.getPrefixedStore(ctx, types.KeyPrefix(types.TopUpKeyPrefix)).Set(types.TopUpKey(source, addr, height), bz)
}

// decodeTopUp decodes a pair store entry.
func decodeTopUp(key, value []byte) topUpRecord {
	var amount math.Int
	if err := amount.Unmarshal(value); err != nil {
		panic(err)
	}

	return topUpRecord{height: int64(sdk.BigEndianToUint64(key)), amount: amount} //nolint:gosec // written from a non-negative block height
}

// firstRecord returns the first entry of the iterator, if any, and closes it.
func firstRecord(iterator storetypes.Iterator) (topUpRecord, bool) {
	defer iterator.Close()
	if !iterator.Valid() {
		return topUpRecord{}, false
	}

	return decodeTopUp(iterator.Key(), iterator.Value()), true
}

// firstTopUpAtOrAfter returns the address's first record on the source at or
// after height: the one a proposal submitted at height reads.
func (k Keeper) firstTopUpAtOrAfter(ctx context.Context, source []byte, addr sdk.AccAddress, height int64) (topUpRecord, bool) {
	return firstRecord(k.pairTopUpStore(ctx, source, addr).Iterator(heightKey(height), nil))
}

// lastTopUp returns the address's record on the source with the highest height.
func (k Keeper) lastTopUp(ctx context.Context, source []byte, addr sdk.AccAddress) (topUpRecord, bool) {
	return firstRecord(k.pairTopUpStore(ctx, source, addr).ReverseIterator(nil, nil))
}

// lastTopUpBelow returns the address's record on the source with the highest
// height below height.
func (k Keeper) lastTopUpBelow(ctx context.Context, source []byte, addr sdk.AccAddress, height int64) (topUpRecord, bool) {
	return firstRecord(k.pairTopUpStore(ctx, source, addr).ReverseIterator(nil, heightKey(height)))
}

// hasTopUpRecord reports whether the address has any record on the source.
func (k Keeper) hasTopUpRecord(ctx context.Context, source []byte, addr sdk.AccAddress) bool {
	_, found := k.lastTopUp(ctx, source, addr)

	return found
}

// readTopUps reads up to limit of the address's records on the source, from
// startHeight up, and reports whether more records follow them.
func (k Keeper) readTopUps(ctx context.Context, source []byte, addr sdk.AccAddress, startHeight int64, limit uint64) ([]topUpRecord, bool) {
	iterator := k.pairTopUpStore(ctx, source, addr).Iterator(heightKey(startHeight), nil)
	defer iterator.Close()

	var records []topUpRecord
	for ; iterator.Valid() && uint64(len(records)) < limit; iterator.Next() {
		records = append(records, decodeTopUp(iterator.Key(), iterator.Value()))
	}

	return records, iterator.Valid()
}

func (k Keeper) removeTopUpRecord(ctx context.Context, source []byte, addr sdk.AccAddress, height int64) {
	k.pairTopUpStore(ctx, source, addr).Delete(heightKey(height))
}

// topUpRecordFromKey builds the exported form of a stored record from its
// full TopUpKey.
func topUpRecordFromKey(key, value []byte) types.TopUpRecord {
	source, addr, height := types.SplitSourceAddressKey(key)
	record := decodeTopUp(height, value)

	return types.TopUpRecord{
		Source:  string(source),
		Address: addr.String(),
		Height:  record.height,
		Amount:  record.amount,
	}
}

// GetAllTopUpRecords returns every top-up record, by source, address and height.
func (k Keeper) GetAllTopUpRecords(ctx context.Context) []types.TopUpRecord {
	iterator := k.getPrefixedStore(ctx, types.KeyPrefix(types.TopUpKeyPrefix)).Iterator(nil, nil)
	defer iterator.Close()

	var records []types.TopUpRecord
	for ; iterator.Valid(); iterator.Next() {
		records = append(records, topUpRecordFromKey(iterator.Key(), iterator.Value()))
	}

	return records
}

// SetAllTopUpRecords imports top-up records (genesis) as they are. They must
// pass GenesisState.Validate.
func (k Keeper) SetAllTopUpRecords(ctx context.Context, records []types.TopUpRecord) {
	for _, record := range records {
		k.setTopUpRecord(ctx, []byte(record.Source), sdk.MustAccAddressFromBech32(record.Address), record.Height, record.Amount)
	}
}
