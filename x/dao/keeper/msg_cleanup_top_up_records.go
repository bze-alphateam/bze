package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/bze-alphateam/bze/x/dao/types"
)

// CleanupTopUpRecords deletes, in ascending height, the top-up records of one
// (source, address) pair that no proposal in voting reads. A proposal reads the
// first record at or after its submit height, so a record is needed exactly
// when a proposal in voting on the source has a submit height above the
// stored record before it and at or below its own height. A record is deleted
// when any of these holds:
//  1. the address is not a participant of the source (its weight there is 0);
//  2. its height is at or below the address's join record (every proposal
//     that could read it gets 0 from the join check);
//  3. no proposal is in voting on the source;
//  4. no proposal in voting on the source has a submit height above the
//     previous stored record's height and at or below its own.
//
// The previous record is found in the store, never derived from start_height
// or from the records this call read: start_height only positions the scan.
// Every condition is evaluated against the store as it was before this call
// deleted anything.
func (k msgServer) CleanupTopUpRecords(goCtx context.Context, msg *types.MsgCleanupTopUpRecords) (*types.MsgCleanupTopUpRecordsResponse, error) {
	// the router runs it too; repeated so the server is safe when called directly
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)
	source := []byte(msg.Source)
	addr := sdk.MustAccAddressFromBech32(msg.Address)

	limit := k.GetParams(ctx).CleanupBatchSize
	if msg.Limit > 0 && msg.Limit < limit {
		limit = msg.Limit
	}

	// collected before deleting: the store must not change under an open
	// iterator, and every decision below reads the store as it was
	records, more := k.readTopUps(ctx, source, addr, msg.StartHeight, limit)

	participant := k.isSourceParticipant(ctx, msg.Source, addr)
	join, joined := k.GetJoinRecord(ctx, source, addr)
	open := k.hasOpenProposal(ctx, source)

	var unneeded []int64
	for _, record := range records {
		switch {
		case !participant,
			joined && record.height <= join.Height,
			!open,
			!k.isTopUpRecordRead(ctx, source, addr, record.height):
			unneeded = append(unneeded, record.height)
		}
	}

	for _, height := range unneeded {
		k.removeTopUpRecord(ctx, source, addr, height)
	}

	res := &types.MsgCleanupTopUpRecordsResponse{Read: uint64(len(records)), Deleted: uint64(len(unneeded))}
	if more {
		res.NextStartHeight = records[len(records)-1].height + 1
	}

	if err := ctx.EventManager().EmitTypedEvent(&types.EventTopUpRecordsCleaned{
		Source:  msg.Source,
		Address: msg.Address,
		Deleted: res.Deleted,
	}); err != nil {
		return nil, err
	}

	return res, nil
}

// isTopUpRecordRead reports whether a proposal in voting on the source reads
// the address's record at height: whether one has a submit height above the
// stored record before it (or any, when there is none) and at or below
// height. Two seeks: the previous record, then the index.
func (k Keeper) isTopUpRecordRead(ctx sdk.Context, source []byte, addr sdk.AccAddress, height int64) bool {
	var (
		submit int64
		found  bool
	)
	if previous, ok := k.lastTopUpBelow(ctx, source, addr, height); ok {
		submit, found = k.firstOpenHeightAbove(ctx, source, previous.height)
	} else {
		submit, found = k.oldestOpenHeight(ctx, source)
	}

	return found && submit <= height
}

// isSourceParticipant reports whether the address participates in the
// staking reward or Denom Reward the source names.
func (k Keeper) isSourceParticipant(ctx sdk.Context, source string, addr sdk.AccAddress) bool {
	isStakingReward, id, err := types.ParseSource(source)
	if err != nil {
		return false
	}

	if isStakingReward {
		_, found := k.rewardsKeeper.GetStakingRewardParticipant(ctx, addr.String(), id)
		return found
	}

	_, found := k.rewardsKeeper.GetDenomRewardParticipant(ctx, id, addr.String())

	return found
}
