package keeper

import (
	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/bze-alphateam/bze/x/dao/types"
	rewardstypes "github.com/bze-alphateam/bze/x/rewards/types"
)

var (
	_ rewardstypes.StakingRewardHooks = stakingRewardHooks{}
	_ rewardstypes.DenomRewardHooks   = denomRewardHooks{}
)

// stakingRewardHooks receives the x/rewards staking reward notifications.
type stakingRewardHooks struct {
	k Keeper
}

// StakingRewardHooks returns the hooks the app registers on the rewards keeper.
func (k Keeper) StakingRewardHooks() rewardstypes.StakingRewardHooks {
	return stakingRewardHooks{k: k}
}

// AfterStakingRewardJoin records when the address joined a pinned staking reward.
func (h stakingRewardHooks) AfterStakingRewardJoin(ctx sdk.Context, rewardId, address string, _ math.Int, _ string) error {
	h.k.afterSourceJoin(ctx, types.StakingRewardSource(rewardId), address)
	return nil
}

// AfterStakingRewardIncrease records the stake from before the top-up when a
// proposal is in voting on the staking reward, so the added stake cannot
// weigh on it while the stake already there keeps counting.
func (h stakingRewardHooks) AfterStakingRewardIncrease(ctx sdk.Context, rewardId, address string, amountAdded, newTotal math.Int, _ string) error {
	h.k.afterSourceTopUp(ctx, types.StakingRewardSource(rewardId), address, amountAdded, newTotal)
	return nil
}

// AfterStakingRewardExit forgets the address's join record and takes its
// share out of its open ballots.
func (h stakingRewardHooks) AfterStakingRewardExit(ctx sdk.Context, rewardId, address string, _ math.Int, _ string) error {
	h.k.afterSourceExit(ctx, types.StakingRewardSource(rewardId), address)
	return nil
}

// BeforeStakingRewardRemoval vetoes the removal of a staking reward that a DAO
// electorate (or an open proposal) still uses.
func (h stakingRewardHooks) BeforeStakingRewardRemoval(ctx sdk.Context, rewardId string) error {
	if pins := h.k.GetSourcePins(ctx, types.StakingRewardSource(rewardId)); pins > 0 {
		return errorsmod.Wrapf(types.ErrSourcePinned, "staking reward %s is used %d time(s)", rewardId, pins)
	}

	return nil
}

// denomRewardHooks receives the x/rewards Denom Reward notifications.
type denomRewardHooks struct {
	k Keeper
}

// DenomRewardHooks returns the hooks the app registers on the rewards keeper.
func (k Keeper) DenomRewardHooks() rewardstypes.DenomRewardHooks {
	return denomRewardHooks{k: k}
}

// AfterDenomRewardJoin records when the address joined a pinned Denom Reward.
func (h denomRewardHooks) AfterDenomRewardJoin(ctx sdk.Context, stakingDenom, address string, _ math.Int) error {
	h.k.afterSourceJoin(ctx, types.DenomRewardSource(stakingDenom), address)
	return nil
}

// AfterDenomRewardIncrease records the stake from before the top-up when a
// proposal is in voting on the Denom Reward, so the added stake cannot weigh
// on it while the stake already there keeps counting.
func (h denomRewardHooks) AfterDenomRewardIncrease(ctx sdk.Context, stakingDenom, address string, amountAdded, newTotal math.Int) error {
	h.k.afterSourceTopUp(ctx, types.DenomRewardSource(stakingDenom), address, amountAdded, newTotal)
	return nil
}

// AfterDenomRewardExit forgets the address's join record and takes its share
// out of its open ballots.
func (h denomRewardHooks) AfterDenomRewardExit(ctx sdk.Context, stakingDenom, address string, _ math.Int) error {
	h.k.afterSourceExit(ctx, types.DenomRewardSource(stakingDenom), address)
	return nil
}

// afterSourceJoin writes the join height when a DAO or an open proposal pins
// the source, or when the address still has top-up records on it: stake
// joining an unused source needs no record, but a re-join must hide those
// older records from every proposal submitted up to the re-join. A ballot
// already cast keeps its weight until the voter votes again. The After* hooks
// abort the x/rewards transaction on error, so this never fails: an address
// x/rewards accepted but this module can't parse is skipped.
func (k Keeper) afterSourceJoin(ctx sdk.Context, source []byte, address string) {
	addr, err := sdk.AccAddressFromBech32(address)
	if err != nil {
		k.Logger().Error("dao join hook: invalid address", "address", address, "error", err)
		return
	}

	// checked before the pins: a source no DAO uses anymore can still hold
	// the address's records from an earlier stay
	if !k.hasTopUpRecord(ctx, source, addr) && k.GetSourcePins(ctx, source) == 0 {
		return
	}

	k.setJoinRecord(ctx, source, addr, ctx.BlockHeight())
}

// afterSourceTopUp records the stake the address had before the top-up, at
// the current height, when a proposal is in voting on the source and the
// address has no record yet at or after the newest open submit height (that
// record already holds the stake from before every later top-up for each
// proposal that reads it). The join record is left alone: the stake already
// there keeps counting. A fixed number of seeks, never an error or a panic:
// that would abort the x/rewards transaction.
//
// Inputs x/rewards never sends fail closed, because a top-up without a record
// counts in full on the open proposals: a non-standard spelling of the address
// is recorded for the decoded account, and a missing, zero or negative amount
// before the top-up is recorded as 0. Only an unparsable address is skipped.
func (k Keeper) afterSourceTopUp(ctx sdk.Context, source []byte, address string, amountAdded, newTotal math.Int) {
	newest, open := k.newestOpenHeight(ctx, source)
	if !open {
		return
	}

	addr, err := sdk.AccAddressFromBech32(address)
	if err != nil {
		k.Logger().Error("dao top-up hook: invalid address", "address", address, "error", err)
		return
	}

	if last, found := k.lastTopUp(ctx, source, addr); found && last.height >= newest {
		return
	}

	before := math.ZeroInt()
	if !amountAdded.IsNil() && !newTotal.IsNil() {
		before = newTotal.Sub(amountAdded)
	}

	if !before.IsPositive() {
		k.Logger().Error("dao top-up hook: no positive stake before the top-up, recorded as 0", "address", address, "source", string(source), "amount_added", amountAdded, "new_total", newTotal)
		before = math.ZeroInt()
	}

	k.setTopUpRecord(ctx, source, addr, ctx.BlockHeight(), before)
}

// afterSourceExit deletes the join record, if any, and removes the exited
// stake from the address's ballots on proposals in voting (D2, D5).
//
// Notifications for addresses not in their standard form are ignored.
func (k Keeper) afterSourceExit(ctx sdk.Context, source []byte, address string) {
	addr, err := sdk.AccAddressFromBech32(address)
	if err != nil {
		k.Logger().Error("dao exit hook: invalid address", "address", address, "error", err)
		return
	}

	if addr.String() != address {
		k.Logger().Error("dao exit hook: address is not in its standard form", "address", address)
		return
	}

	k.removeJoinRecord(ctx, source, addr)
	k.reduceBallots(ctx, source, addr)
}
