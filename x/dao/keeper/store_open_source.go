package keeper

import (
	"context"

	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/bze-alphateam/bze/x/dao/types"
)

// The open-proposal index lists, for every electorate source, the proposals in
// voting that pinned it, by submit height. setNewProposal writes it and
// removeOpenMarker deletes it, the two places a proposal enters and leaves
// voting. Every lookup here is a single seek on one source's entries.

// setOpenSourceIndex adds the proposal to the index of each source of its
// pinned electorate (none for a static-list DAO).
func (k Keeper) setOpenSourceIndex(ctx context.Context, proposal types.Proposal) {
	store := k.getPrefixedStore(ctx, types.KeyPrefix(types.OpenSourceKeyPrefix))
	for _, source := range proposal.PinnedElectorate.Sources() {
		store.Set(types.OpenSourceKey(source, proposal.SubmitHeight, proposal.Id), []byte{})
	}
}

// removeOpenSourceIndex deletes the entries setOpenSourceIndex wrote.
func (k Keeper) removeOpenSourceIndex(ctx context.Context, proposal types.Proposal) {
	store := k.getPrefixedStore(ctx, types.KeyPrefix(types.OpenSourceKeyPrefix))
	for _, source := range proposal.PinnedElectorate.Sources() {
		store.Delete(types.OpenSourceKey(source, proposal.SubmitHeight, proposal.Id))
	}
}

// sourceOpenStore is the index restricted to one source's entries, keyed by
// {submit_height}/{proposal_id}.
func (k Keeper) sourceOpenStore(ctx context.Context, source []byte) storetypes.KVStore {
	return k.getPrefixedStore(ctx, append(types.KeyPrefix(types.OpenSourceKeyPrefix), types.SourcePrefix(source)...))
}

// firstOpenHeight returns the submit height of the first entry of the
// iterator, if any.
func firstOpenHeight(iterator storetypes.Iterator) (int64, bool) {
	defer iterator.Close()
	if !iterator.Valid() {
		return 0, false
	}

	return int64(sdk.BigEndianToUint64(iterator.Key()[:8])), true //nolint:gosec // written from a non-negative block height
}

// hasOpenProposal reports whether a proposal in voting pins the source.
func (k Keeper) hasOpenProposal(ctx context.Context, source []byte) bool {
	_, found := k.oldestOpenHeight(ctx, source)

	return found
}

// oldestOpenHeight returns the lowest submit height of the proposals in voting
// on the source.
func (k Keeper) oldestOpenHeight(ctx context.Context, source []byte) (int64, bool) {
	return firstOpenHeight(k.sourceOpenStore(ctx, source).Iterator(nil, nil))
}

// newestOpenHeight returns the highest submit height of the proposals in
// voting on the source.
func (k Keeper) newestOpenHeight(ctx context.Context, source []byte) (int64, bool) {
	return firstOpenHeight(k.sourceOpenStore(ctx, source).ReverseIterator(nil, nil))
}

// firstOpenHeightAbove returns the lowest submit height above height of the
// proposals in voting on the source.
func (k Keeper) firstOpenHeightAbove(ctx context.Context, source []byte, height int64) (int64, bool) {
	//nolint:gosec // block heights are never negative
	start := sdk.Uint64ToBigEndian(uint64(height) + 1)

	return firstOpenHeight(k.sourceOpenStore(ctx, source).Iterator(start, nil))
}
