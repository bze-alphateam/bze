package keeper_test

import (
	"fmt"

	"cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"go.uber.org/mock/gomock"

	keepertest "github.com/bze-alphateam/bze/testutil/keeper"
	"github.com/bze-alphateam/bze/x/dao/keeper"
	dao "github.com/bze-alphateam/bze/x/dao/module"
	"github.com/bze-alphateam/bze/x/dao/types"
	rewardstypes "github.com/bze-alphateam/bze/x/rewards/types"
)

// Tests that close the gaps the BZE-302 test reviews found. Each one names,
// above it, the line and the mistake it catches.

// stubLiveRewards serves the rewards of defaultRewardsState plus staking
// reward 10 (ubze, lock 5), with every staked amount summed at call time from
// the participants of the returned stakes, so a proposal's pinned denominator
// follows the stake the test joins, tops up and exits.
func (suite *IntegrationTestSuite) stubLiveRewards() stakes {
	s := suite.stubStakes()
	state := defaultRewardsState()
	state.srs["10"] = stakingReward("10", stakeDenom, 5, "0")
	suite.rewards.EXPECT().GetStakingReward(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ sdk.Context, id string) (rewardstypes.StakingReward, bool) {
			sr, ok := state.srs[id]
			sr.StakedAmount = math.NewInt(sumStake(s.sr[id])).String()
			return sr, ok
		}).AnyTimes()
	suite.rewards.EXPECT().GetDenomReward(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ sdk.Context, denom string) (rewardstypes.DenomReward, bool) {
			dr, ok := state.drs[denom]
			dr.StakedAmount = math.NewInt(sumStake(s.dr[denom]))
			return dr, ok
		}).AnyTimes()

	return s
}

// sumStake adds up the amounts of one source's participants.
func sumStake(participants map[string]int64) int64 {
	total := int64(0)
	for _, amount := range participants {
		total += amount
	}

	return total
}

// createLiveStakeDao creates the self-owned stake DAO id over the given
// sources, with live staked amounts (stubLiveRewards on the first call of a
// test). memberB stakes 1 in each of the sources, with no join record, so the
// electorate is live and memberB can propose.
func (suite *IntegrationTestSuite) createLiveStakeDao(id uint64, srIds []string, drDenom string) stakes {
	if suite.stakes == nil {
		suite.stubLiveRewards()
	}
	s := *suite.stakes
	for _, srId := range srIds {
		s.joinSr(srId, memberB, 1)
	}
	if drDenom != "" {
		s.joinDr(drDenom, memberB, 1)
	}

	suite.expectCreation(id)
	res, err := suite.msgServer.CreateDao(suite.ctx, validStakeDaoMsg(srIds, drDenom))
	suite.Require().NoError(err)
	suite.Require().Equal(id, res.Id)

	return s
}

// requireDenominator checks the proposal's pinned denominator and that its
// tally (yes + no + abstain) is not above it.
func (suite *IntegrationTestSuite) requireDenominator(proposalId uint64, want int64) {
	proposal, found := suite.k.GetProposal(suite.ctx, proposalId)
	suite.Require().True(found)
	suite.Require().Equal(math.NewInt(want).String(), proposal.PinnedDenominator.String(), "pinned denominator of proposal %d", proposalId)
	suite.Require().True(suite.counted(proposalId).LTE(proposal.PinnedDenominator), "the tally of proposal %d is above its pinned denominator", proposalId)
}

// closeProposal closes a proposal of memberB: cancelled, or settled after its
// voting end (rejected, nobody voted on it). A settle moves the block time to
// the voting end; the caller's next atBlock moves it back.
func (suite *IntegrationTestSuite) closeProposal(proposalId uint64, settle bool) {
	if !settle {
		suite.Require().NoError(suite.cancel(memberB, proposalId))
		return
	}

	suite.endVoting(proposalId, 0)
	status, err := suite.settle(proposalId)
	suite.Require().NoError(err)
	suite.Require().Equal(types.ProposalStatus_REJECTED, status)
}

// Two proposals submitted in one block on one source, by one DAO or by two
// DAOs sharing the source. One of them is closed (cancelled, or settled) and
// memberA tops up 50. The other is still in voting, so the top-up records the
// 100 from before it, and that proposal counts 100, inside its denominator.
// Catches: the proposal id dropped from OpenSourceKey (types/keys.go). Both
// proposals then share one index entry, closing one deletes it, the top-up
// finds no proposal in voting and writes no record, and the open proposal
// counts 150.
func (suite *IntegrationTestSuite) TestTopUp_TwoProposalsSubmittedInOneBlock() {
	for _, twoDaos := range []bool{false, true} {
		for _, closeFirst := range []bool{false, true} {
			for _, settle := range []bool{false, true} {
				for _, src := range stakeSources {
					name := fmt.Sprintf("%s, two daos %t, first closed %t, settled %t", src.name, twoDaos, closeFirst, settle)
					suite.Run(name, func() {
						suite.SetupTest()
						s := suite.createLiveStakeDao(1, []string{"1"}, stakeDenom)
						secondDao := uint64(1)
						if twoDaos {
							suite.createLiveStakeDao(2, []string{"1"}, stakeDenom)
							secondDao = 2
						}
						suite.atBlock(5)
						src.join(suite, s, memberA, 100)

						suite.atBlock(10)
						first, err := suite.submit(memberB, 1, false)
						suite.Require().NoError(err)
						second, err := suite.submit(memberB, secondDao, false)
						suite.Require().NoError(err)
						// memberA's 100 and memberB's 1 in each source
						suite.requireDenominator(first, 102)
						suite.requireDenominator(second, 102)

						closed, open := second, first
						if closeFirst {
							closed, open = first, second
						}
						suite.closeProposal(closed, settle)

						suite.atBlock(11)
						src.increase(suite, s, memberA, 50)
						suite.Require().Equal([]types.TopUpRecord{{Source: string(src.source), Address: memberA.String(), Height: 11, Amount: math.NewInt(100)}}, suite.topUpRecords(string(src.source), memberA))
						suite.requirePower(memberA, open, 100)
						suite.Require().NoError(suite.vote(memberA, open, types.VoteOption_YES))
						suite.requireTally(open, 100, 0, 0)
						suite.requireDenominator(open, 102)
						suite.requireInvariants(open, memberA)
					})
				}
			}
		}
	}
}

// A proposal submitted one block after a record: memberA staked 100 at 5, P1
// at 10, +50 at 11 (record 100), P2 at 12, +25 at 13 (record 150). P2 reads
// the record at 13; the record before it is at 11 and P2's submit height 12
// is the first height above 11, so the cleanup deletes nothing.
// Catches: `uint64(height) + 1` becoming `+ 2` in firstOpenHeightAbove
// (store_open_source.go). The seek then starts at 13, finds no proposal, the
// cleanup deletes the record P2 reads and P2 counts 175.
func (suite *IntegrationTestSuite) TestCleanupTopUps_ProposalOneBlockAfterARecord() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			suite.atBlock(10)
			first, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(11)
			src.increase(suite, s, memberA, 50)
			suite.atBlock(12)
			second, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(13)
			src.increase(suite, s, memberA, 25)
			suite.Require().Equal([]int64{11, 13}, suite.topUpHeights(string(src.source), memberA))

			suite.atBlock(14)
			res := suite.cleanupTopUps(string(src.source), memberA, 0, 0)
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 2}, res)
			suite.Require().Equal([]int64{11, 13}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, first, 100)
			suite.requirePower(memberA, second, 150)
		})
	}
}

// A record at the height of the join record: memberA joins and tops up in one
// block while a proposal is in voting. The join check already gives every
// proposal that could read the record 0, so condition 2 deletes it.
// Catches: `record.height <= join.Height` becoming `<` in
// CleanupTopUpRecords (msg_cleanup_top_up_records.go). The record is then
// kept: the open proposal at 10 is at or below it.
func (suite *IntegrationTestSuite) TestCleanupTopUps_RecordAtTheJoinHeight() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(11)
			src.join(suite, s, memberA, 30)
			src.increase(suite, s, memberA, 5)
			suite.Require().Equal([]int64{11}, suite.topUpHeights(string(src.source), memberA))

			suite.atBlock(12)
			res := suite.cleanupTopUps(string(src.source), memberA, 0, 0)
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1, Deleted: 1}, res)
			suite.Require().Empty(suite.topUpRecords(string(src.source), memberA))
			suite.requirePower(memberA, id, 0)
		})
	}
}

// A previous record at a submit height: P1 at 10 and a top-up in that block
// after it (record 10: 100), P2 at 15 and a top-up at 16 (record 16: 110), P2
// cancelled. No proposal in voting has a submit height above 10 and at or
// below 16, so the record at 16 goes; P1 reads the one at 10, which stays.
// Catches: `+ 1` becoming `+ 0` in firstOpenHeightAbove: P1 at 10 then counts
// as above the record at 10 and the record at 16 is kept.
func (suite *IntegrationTestSuite) TestCleanupTopUps_PreviousRecordAtASubmitHeight() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			suite.atBlock(10)
			first, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			src.increase(suite, s, memberA, 10)
			suite.atBlock(15)
			second, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(16)
			src.increase(suite, s, memberA, 10)
			suite.Require().NoError(suite.cancel(memberB, second))
			suite.Require().Equal([]int64{10, 16}, suite.topUpHeights(string(src.source), memberA))

			suite.atBlock(17)
			res := suite.cleanupTopUps(string(src.source), memberA, 0, 0)
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 2, Deleted: 1}, res)
			suite.Require().Equal([]int64{10}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, first, 100)
		})
	}
}

// Three records: P1 at 10, P2 at 12, P3 at 14, a top-up after each (records
// 11: 100, 13: 110, 15: 120), P3 cancelled. The record before 15 is 13 and no
// proposal in voting lies in (13, 15], so 15 goes; 11 and 13 stay.
// Catches: lastTopUpBelow seeking forward (store_topup.go), so the record
// "before" 15 is 11, the first one below it; P2 at 12 lies in (11, 15] and
// the record at 15 is kept.
func (suite *IntegrationTestSuite) TestCleanupTopUps_PreviousRecordIsTheNearestOne() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			var ids []uint64
			for _, height := range []int64{10, 12, 14} {
				suite.atBlock(height)
				id, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				ids = append(ids, id)
				suite.atBlock(height + 1)
				src.increase(suite, s, memberA, 10)
			}
			suite.atBlock(16)
			suite.Require().NoError(suite.cancel(memberB, ids[2]))
			suite.Require().Equal([]int64{11, 13, 15}, suite.topUpHeights(string(src.source), memberA))

			res := suite.cleanupTopUps(string(src.source), memberA, 0, 0)
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 3, Deleted: 1}, res)
			suite.Require().Equal([]int64{11, 13}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, ids[0], 100)
			suite.requirePower(memberA, ids[1], 110)
		})
	}
}

// recordStrings renders top-up records as source/address/height/amount, so
// lists compare by value whatever the internals of their math.Int.
func recordStrings(records []types.TopUpRecord) []string {
	out := make([]string, 0, len(records))
	for _, record := range records {
		out = append(out, fmt.Sprintf("%s/%s/%d/%s", record.Source, record.Address, record.Height, record.Amount))
	}

	return out
}

// Several records in one genesis: two sources, two addresses at one height,
// two heights for one address and a zero amount. The export lists them all,
// by source key (length first, so sr/1 before dr/ubze), address and height;
// the state validates, survives the JSON codec, and after the import every
// vote, exit, re-join, close and cleanup works on the imported records.
// Catches: GetAllTopUpRecords (store_topup.go) exporting only the first
// record (the list and the weights after the import differ), and `address`
// dropped from the duplicate key in validateTopUpRecords (types/genesis.go):
// memberA's and memberC's records at sr/1 height 11 would be refused.
func (suite *IntegrationTestSuite) TestTopUp_GenesisWithSeveralRecords() {
	sr, dr := stakeSources[0], stakeSources[1]
	s := suite.createStakeDao()
	stakeInBoth(s, memberB)
	suite.atBlock(5)
	for _, src := range stakeSources {
		src.join(suite, s, memberA, 100)
		src.join(suite, s, memberC, 40)
	}
	suite.atBlock(10)
	first, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	suite.atBlock(11)
	sr.increase(suite, s, memberA, 50)
	sr.increase(suite, s, memberC, 60)
	dr.increase(suite, s, memberA, 50)
	suite.atBlock(12)
	second, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	suite.atBlock(13)
	sr.increase(suite, s, memberA, 25)
	// no stake before the top-up (x/rewards never sends it): recorded as 0
	suite.Require().NoError(suite.k.DenomRewardHooks().AfterDenomRewardIncrease(suite.ctx, stakeDenom, memberC.String(), math.NewInt(40), math.NewInt(40)))

	want := []types.TopUpRecord{
		{Source: "sr/1", Address: memberA.String(), Height: 11, Amount: math.NewInt(100)},
		{Source: "sr/1", Address: memberA.String(), Height: 13, Amount: math.NewInt(150)},
		{Source: "sr/1", Address: memberC.String(), Height: 11, Amount: math.NewInt(40)},
		{Source: "dr/ubze", Address: memberA.String(), Height: 11, Amount: math.NewInt(100)},
		{Source: "dr/ubze", Address: memberC.String(), Height: 13, Amount: math.ZeroInt()},
	}
	// first: memberA 100 + 100, memberC 40 + 0; second: memberA 150 + 150
	// (no dr record at or after 12), memberC 100 + 0
	requireWeights := func() {
		suite.requirePower(memberA, first, 200)
		suite.requirePower(memberC, first, 40)
		suite.requirePower(memberA, second, 300)
		suite.requirePower(memberC, second, 100)
	}
	requireWeights()

	exported := dao.ExportGenesis(suite.ctx, suite.k)
	suite.Require().Equal(recordStrings(want), recordStrings(exported.TopUpRecords))
	suite.Require().NoError(exported.Validate())

	cdc := keepertest.DaoCodec()
	exportedJSON := cdc.MustMarshalJSON(exported)
	var decoded types.GenesisState
	cdc.MustUnmarshalJSON(exportedJSON, &decoded)
	suite.Require().Equal(recordStrings(want), recordStrings(decoded.TopUpRecords))
	suite.Require().NoError(decoded.Validate())

	k, ctx := keepertest.DaoKeeper(suite.T(), keepertest.DaoCodec(), suite.router, suite.acc, suite.bank, suite.rewards, suite.trade)
	dao.InitGenesis(ctx, &k, decoded)
	suite.k = &k
	suite.msgServer = keeper.NewMsgServerImpl(suite.k)
	suite.ctx = ctx
	suite.atBlock(14)
	suite.Require().Equal(exportedJSON, cdc.MustMarshalJSON(dao.ExportGenesis(suite.ctx, suite.k)))
	requireWeights()

	suite.Require().NoError(suite.vote(memberA, first, types.VoteOption_YES))
	suite.Require().NoError(suite.vote(memberC, first, types.VoteOption_NO))
	suite.requireTally(first, 200, 40, 0)

	// memberA leaves the staking reward and comes back with 30
	sr.exit(suite, s, memberA)
	suite.requireTally(first, 100, 40, 0)
	suite.requireInvariants(first, memberA, memberC)
	suite.atBlock(15)
	sr.join(suite, s, memberA, 30)
	suite.requirePower(memberA, first, 100)
	suite.requirePower(memberA, second, 150)

	// the second proposal closes; memberA's staking reward records are at or
	// below its join record, the others are read by the first proposal
	suite.Require().NoError(suite.cancel(memberB, second))
	suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 2, Deleted: 2}, suite.cleanupTopUps("sr/1", memberA, 0, 0))
	suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1}, suite.cleanupTopUps("sr/1", memberC, 0, 0))
	suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1}, suite.cleanupTopUps("dr/ubze", memberA, 0, 0))
	suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1}, suite.cleanupTopUps("dr/ubze", memberC, 0, 0))
	suite.Require().Equal(recordStrings(want[2:]), recordStrings(suite.k.GetAllTopUpRecords(suite.ctx)))
	suite.requirePower(memberC, first, 40)
	suite.requireTally(first, 100, 40, 0)
}

// Three proposals in voting, a top-up after each (records 11: 100, 13: 110,
// 15: 120); one is closed: the oldest, the middle or the newest. memberA tops
// up at 17 (no record: one is already at or after the newest open submit
// height), P4 is submitted at 18 and memberA tops up at 19 (record 19: 140).
// Two cleanups with limit 1 and one for the rest delete exactly the record
// only the closed proposal read. Every proposal still in voting keeps its
// weight, before and after the cleanups, and its vote counts it inside its
// pinned denominator.
// Catches: removeOpenSourceIndex (store_open_source.go) deleting an entry
// other than the closed proposal's, e.g. the oldest: closing the middle one
// then leaves P1 unindexed and the first cleanup deletes the record at 11
// that P1 reads. And newestOpenHeight seeking forward (the oldest open
// height) in afterSourceTopUp: the top-up at 19 then finds the record at 15
// at or after it and writes nothing, so P4 counts 150.
func (suite *IntegrationTestSuite) TestTopUp_ClosingProposalsOutOfOrder() {
	for _, tc := range []struct {
		desc    string
		closed  int
		deleted [3]uint64
		left    []int64
	}{
		{desc: "oldest", closed: 0, deleted: [3]uint64{1, 0, 0}, left: []int64{13, 15, 19}},
		{desc: "middle", closed: 1, deleted: [3]uint64{0, 1, 0}, left: []int64{11, 15, 19}},
		{desc: "newest", closed: 2, deleted: [3]uint64{0, 0, 1}, left: []int64{11, 13, 19}},
	} {
		for _, src := range stakeSources {
			suite.Run(src.name+" "+tc.desc+" closed", func() {
				suite.SetupTest()
				s := suite.createLiveStakeDao(1, []string{"1"}, stakeDenom)
				suite.atBlock(5)
				src.join(suite, s, memberA, 100)

				var ids []uint64
				weight := map[uint64]int64{}
				denominator := map[uint64]int64{}
				for i, height := range []int64{10, 12, 14} {
					suite.atBlock(height)
					id, err := suite.submit(memberB, 1, false)
					suite.Require().NoError(err)
					ids = append(ids, id)
					weight[id] = 100 + 10*int64(i)
					// memberA's stake plus memberB's 1 in each source
					denominator[id] = weight[id] + 2
					suite.atBlock(height + 1)
					src.increase(suite, s, memberA, 10)
				}
				suite.Require().Equal([]int64{11, 13, 15}, suite.topUpHeights(string(src.source), memberA))
				for _, id := range ids {
					suite.requirePower(memberA, id, weight[id])
				}

				suite.atBlock(16)
				suite.Require().NoError(suite.cancel(memberB, ids[tc.closed]))
				open := map[uint64]bool{}
				for i, id := range ids {
					if i != tc.closed {
						open[id] = true
					}
				}

				suite.atBlock(17)
				src.increase(suite, s, memberA, 10)
				suite.Require().Equal([]int64{11, 13, 15}, suite.topUpHeights(string(src.source), memberA))
				suite.atBlock(18)
				p4, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				open[p4] = true
				weight[p4], denominator[p4] = 140, 142
				suite.atBlock(19)
				src.increase(suite, s, memberA, 10)
				suite.Require().Equal([]int64{11, 13, 15, 19}, suite.topUpHeights(string(src.source), memberA))

				requireOpenWeights := func() {
					for id := range open {
						suite.requirePower(memberA, id, weight[id])
					}
				}
				requireOpenWeights()

				suite.atBlock(20)
				res := suite.cleanupTopUps(string(src.source), memberA, 0, 1)
				suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1, Deleted: tc.deleted[0], NextStartHeight: 12}, res)
				requireOpenWeights()
				res = suite.cleanupTopUps(string(src.source), memberA, res.NextStartHeight, 1)
				suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1, Deleted: tc.deleted[1], NextStartHeight: 14}, res)
				requireOpenWeights()
				res = suite.cleanupTopUps(string(src.source), memberA, res.NextStartHeight, 0)
				suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 2, Deleted: tc.deleted[2]}, res)
				suite.Require().Equal(tc.left, suite.topUpHeights(string(src.source), memberA))
				requireOpenWeights()

				for id := range open {
					suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
					suite.requireTally(id, weight[id], 0, 0)
					suite.requireDenominator(id, denominator[id])
					suite.requireInvariants(id, memberA)
				}
			})
		}
	}
}

// An address the top-up hook cannot parse while a proposal is in voting on
// the source: no panic, no error and no record.
// Catches: the `return` after the parse error dropped from afterSourceTopUp
// (hooks.go); the hook then looks up and writes a record for an empty
// address. TestRewardHooks_InvalidAddressNeverFails has no proposal in
// voting, so it returns before the address is parsed.
func (suite *IntegrationTestSuite) TestTopUpHook_InvalidAddressWhileAProposalIsOpen() {
	s := suite.createStakeDao()
	stakeInBoth(s, memberB)
	suite.atBlock(10)
	_, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)

	suite.atBlock(11)
	suite.Require().NotPanics(func() {
		suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardIncrease(suite.ctx, "1", "bze1nope", math.NewInt(1), math.NewInt(2), stakeDenom))
		suite.Require().NoError(suite.k.DenomRewardHooks().AfterDenomRewardIncrease(suite.ctx, stakeDenom, "bze1nope", math.NewInt(1), math.NewInt(2)))
	})

	suite.Require().Empty(suite.k.GetAllTopUpRecords(suite.ctx))
	for _, source := range []string{"sr/1", "dr/" + stakeDenom} {
		res, err := suite.k.TopUpRecords(suite.ctx, &types.QueryTopUpRecordsRequest{Source: source})
		suite.Require().NoError(err)
		suite.Require().Empty(res.Records)
	}
}

// gasOf runs f with a fresh gas meter on the suite context and returns the
// gas f consumed.
func (suite *IntegrationTestSuite) gasOf(f func()) uint64 {
	saved := suite.ctx
	suite.ctx = suite.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	meter := suite.ctx.GasMeter()
	f()
	suite.ctx = saved

	return meter.GasConsumed()
}

// earlierTopUps gives memberA, who staked 100 at 5, n top-up records on the
// source at heights 100 and up, all of 100 so every stored value has the same
// size, through the genesis import.
func (suite *IntegrationTestSuite) earlierTopUps(src stakeSource, n int) {
	records := make([]types.TopUpRecord, 0, n)
	for i := 0; i < n; i++ {
		records = append(records, types.TopUpRecord{Source: string(src.source), Address: memberA.String(), Height: int64(100 + i), Amount: math.NewInt(100)})
	}
	suite.k.SetAllTopUpRecords(suite.ctx, records)
}

// The top-up hook, the join hook and a vote do a fixed number of lookups:
// their gas is the same with 1 earlier record of the voter as with 60. The
// earlier records sit below the proposal's submit height, so each call seeks
// past them; the stored values all have one size.
// Catches: lastTopUp (the top-up and join hooks) or firstTopUpAtOrAfter (the
// vote) in store_topup.go walking the pair's records instead of one seek,
// e.g. a forward iteration to the last record, or a scan from the first
// record up to the reference height.
func (suite *IntegrationTestSuite) TestTopUp_LookupsDoNotGrowWithEarlierRecords() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			measure := func(n int) (topUp, vote, join uint64) {
				suite.SetupTest()
				s := suite.createStakeDao()
				stakeInBoth(s, memberB)
				suite.atBlock(5)
				src.join(suite, s, memberA, 100)
				suite.earlierTopUps(src, n)
				suite.atBlock(1000)
				id, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)

				suite.atBlock(1001)
				topUp = suite.gasOf(func() { src.increase(suite, s, memberA, 1) })
				suite.Require().Len(suite.topUpRecords(string(src.source), memberA), n+1)
				vote = suite.gasOf(func() { suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES)) })
				suite.requireTally(id, 100, 0, 0)
				join = suite.gasOf(func() { src.join(suite, s, memberA, 101) })
				record, found := suite.k.GetJoinRecord(suite.ctx, src.source, memberA)
				suite.Require().True(found)
				suite.Require().Equal(int64(1001), record.Height)

				return topUp, vote, join
			}

			topUpOne, voteOne, joinOne := measure(1)
			topUpMany, voteMany, joinMany := measure(60)
			suite.Require().Equal(topUpOne, topUpMany, "top-up hook gas")
			suite.Require().Equal(voteOne, voteMany, "vote gas")
			suite.Require().Equal(joinOne, joinMany, "join hook gas")
		})
	}
}

// A cleanup reads only its batch: with limit 2 and no proposal in voting it
// reads and deletes two records, and its gas is the same whether the pair
// holds 3 records or 60.
// Catches: readTopUps (store_topup.go) reading every record of the pair and
// cutting the list to the limit afterwards, or a cleanup that evaluates
// records beyond the batch.
func (suite *IntegrationTestSuite) TestCleanupTopUps_ReadsOnlyTheBatch() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			measure := func(n int) uint64 {
				suite.SetupTest()
				s := suite.createStakeDao()
				suite.atBlock(5)
				src.join(suite, s, memberA, 100)
				suite.earlierTopUps(src, n)
				suite.atBlock(200)

				var res *types.MsgCleanupTopUpRecordsResponse
				gas := suite.gasOf(func() { res = suite.cleanupTopUps(string(src.source), memberA, 0, 2) })
				suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 2, Deleted: 2, NextStartHeight: 102}, res)
				suite.Require().Len(suite.topUpRecords(string(src.source), memberA), n-2)

				return gas
			}

			suite.Require().Equal(measure(3), measure(60), "cleanup gas")
		})
	}
}

// The README's first "unless a cleanup deleted the records in between" case:
// in one block memberA tops up while P0 is in voting (recorded), P0 is
// cancelled, a cleanup deletes the record (nothing reads it) and P1 is
// submitted. P1 counts the top-up, and it is inside P1's pinned denominator.
// Catches: removeOpenSourceIndex dropped from removeOpenMarker
// (store_proposal.go). The cancelled P0 then stays indexed, the cleanup keeps
// the record and P1 counts 100.
func (suite *IntegrationTestSuite) TestTopUp_SameBlockCloseCleanSubmit() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createLiveStakeDao(1, []string{"1"}, stakeDenom)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			suite.atBlock(8)
			p0, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)

			suite.atBlock(10)
			src.increase(suite, s, memberA, 50)
			suite.Require().Equal([]int64{10}, suite.topUpHeights(string(src.source), memberA))
			suite.Require().NoError(suite.cancel(memberB, p0))
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1, Deleted: 1}, suite.cleanupTopUps(string(src.source), memberA, 0, 0))
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)

			// memberA's 150 and memberB's 1 in each source
			suite.requireDenominator(id, 152)
			suite.requirePower(memberA, id, 150)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 150, 0, 0)
			suite.requireDenominator(id, 152)
		})
	}
}

// The README's second case: memberA's record on a source no DAO and no
// proposal uses anymore is cleaned up after the exit; the re-join in the
// block of a submission then writes no join record (nothing pins the source
// and no record is left), so the re-joined stake counts on the proposal
// submitted after the DAO uses the source again, inside its denominator.
// Catches: the early return dropped from afterSourceJoin (hooks.go), a join
// record on every join: the proposal would give the re-joined stake 0.
func (suite *IntegrationTestSuite) TestTopUp_SameBlockExitCleanRejoinOnUnusedSource() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createLiveStakeDao(1, []string{"1"}, stakeDenom)
			suite.atBlock(5)
			src.join(suite, s, memberA, 1000)
			suite.atBlock(10)
			p0, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(160)
			srIds, drDenom := otherElectorate(src)
			suite.Require().NoError(suite.updateElectorate(daoAddress(1), 1, srIds, drDenom))

			suite.atBlock(200)
			src.increase(suite, s, memberA, 10)
			suite.Require().Equal([]int64{200}, suite.topUpHeights(string(src.source), memberA))
			suite.Require().NoError(suite.cancel(memberB, p0))
			suite.Require().Zero(suite.k.GetSourcePins(suite.ctx, src.source))
			src.exit(suite, s, memberA)
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1, Deleted: 1}, suite.cleanupTopUps(string(src.source), memberA, 0, 0))
			src.join(suite, s, memberA, 10)
			_, found := suite.k.GetJoinRecord(suite.ctx, src.source, memberA)
			suite.Require().False(found)

			suite.Require().NoError(suite.updateElectorate(daoAddress(1), 1, []string{"1"}, stakeDenom))
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			// memberA's 10 and memberB's 1 in each source
			suite.requireDenominator(id, 12)
			suite.requirePower(memberA, id, 10)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 10, 0, 0)
			suite.requireDenominator(id, 12)
		})
	}
}

// zeroTopUp calls the source's top-up hook with no stake before the top-up
// (x/rewards never sends that), which records 0.
func (suite *IntegrationTestSuite) zeroTopUp(src stakeSource, addr sdk.AccAddress, amount int64) {
	if src.name == stakeSources[0].name {
		suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardIncrease(suite.ctx, "1", addr.String(), math.NewInt(amount), math.NewInt(amount), stakeDenom))
		return
	}

	suite.Require().NoError(suite.k.DenomRewardHooks().AfterDenomRewardIncrease(suite.ctx, stakeDenom, addr.String(), math.NewInt(amount), math.NewInt(amount)))
}

// A zero-amount record on one source and real stake on the other: the vote
// counts the other source only, with one share, and the exported genesis
// validates (I3: every share positive).
// Catches: the `!amount.IsPositive()` return after the cap dropped from
// eligibleWeight (eligibility.go): the ballot then holds a share of 0, and
// the export fails I3.
func (suite *IntegrationTestSuite) TestTopUp_ZeroRecordLeavesOneShare() {
	for i, src := range stakeSources {
		other := stakeSources[1-i]
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 20)
			other.join(suite, s, memberA, 30)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)

			suite.atBlock(11)
			suite.zeroTopUp(src, memberA, 20)
			suite.Require().Equal([]types.TopUpRecord{{Source: string(src.source), Address: memberA.String(), Height: 11, Amount: math.ZeroInt()}}, suite.topUpRecords(string(src.source), memberA))
			suite.requirePower(memberA, id, 30)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 30, 0, 0)
			ballot, found := suite.k.GetBallot(suite.ctx, id, memberA)
			suite.Require().True(found)
			suite.Require().Equal([]types.BallotShare{{Source: string(other.source), Amount: math.NewInt(30)}}, ballot.Shares)
			suite.requireInvariants(id, memberA)
			suite.Require().NoError(dao.ExportGenesis(suite.ctx, suite.k).Validate())
		})
	}
}

// A DAO drops a source while a proposal that pinned it is in voting; a
// top-up there is still recorded, and the proposal still counts the stake
// from before it. Once the proposal is closed, its entry on the dropped
// source is gone: the cleanup deletes the record.
// Catches: UpdateElectorate removing the proposal's index entries of the
// dropped source (the top-up would find nothing in voting and the proposal
// would count 150), and removeOpenSourceIndex (store_open_source.go) reading
// the DAO's current electorate instead of the proposal's pinned one on close
// (the dropped source's entry would stay, the cleanup would find a proposal
// in voting at 10 and keep the record).
func (suite *IntegrationTestSuite) TestTopUp_SourceDroppedWhileAProposalIsOpen() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createLiveStakeDao(1, []string{"1"}, stakeDenom)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)

			suite.atBlock(11)
			srIds, drDenom := otherElectorate(src)
			suite.Require().NoError(suite.updateElectorate(daoAddress(1), 1, srIds, drDenom))
			suite.Require().Equal(uint64(1), suite.k.GetSourcePins(suite.ctx, src.source), "only the proposal pins the source")

			suite.atBlock(12)
			src.increase(suite, s, memberA, 50)
			suite.Require().Equal([]int64{12}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, id, 100)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 100, 0, 0)
			suite.requireDenominator(id, 102)

			suite.atBlock(13)
			suite.Require().NoError(suite.cancel(memberB, id))
			suite.Require().Zero(suite.k.GetSourcePins(suite.ctx, src.source))
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1, Deleted: 1}, suite.cleanupTopUps(string(src.source), memberA, 0, 0))
			suite.Require().Empty(suite.topUpRecords(string(src.source), memberA))
		})
	}
}

// srJoin joins a staking reward through x/rewards: the participant changes
// and the Join hook fires.
func (suite *IntegrationTestSuite) srJoin(s stakes, rewardId string, addr sdk.AccAddress, amount int64) {
	s.joinSr(rewardId, addr, amount)
	suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardJoin(suite.ctx, rewardId, addr.String(), math.NewInt(amount), stakeDenom))
}

// srIncrease tops up a staking reward through x/rewards.
func (suite *IntegrationTestSuite) srIncrease(s stakes, rewardId string, addr sdk.AccAddress, added int64) {
	total := s.sr[rewardId][addr.String()] + added
	s.joinSr(rewardId, addr, total)
	suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardIncrease(suite.ctx, rewardId, addr.String(), math.NewInt(added), math.NewInt(total), stakeDenom))
}

// Two staking rewards and the Denom Reward, topped up at different heights:
// each top-up records only its own source, and never changes the weight
// another source gives (10 + 20 + 30 on the open proposal throughout).
// Catches: the source left out of the top-up record key (TopUpPrefix in
// types/keys.go) or the wrong source passed to the records in
// afterSourceTopUp: staking reward 5's record of 20 would then cap staking
// reward 1 or the Denom Reward too.
func (suite *IntegrationTestSuite) TestTopUp_SourcesKeepTheirOwnRecords() {
	s := suite.createLiveStakeDao(1, []string{"1", "5"}, stakeDenom)
	suite.atBlock(5)
	suite.srJoin(s, "1", memberA, 10)
	suite.srJoin(s, "5", memberA, 20)
	stakeSources[1].join(suite, s, memberA, 30)
	suite.atBlock(10)
	id, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	// memberA's 60 and memberB's 1 in each of the three sources
	suite.requireDenominator(id, 63)
	suite.requirePower(memberA, id, 60)

	suite.atBlock(11)
	suite.srIncrease(s, "5", memberA, 100)
	suite.requirePower(memberA, id, 60)
	suite.atBlock(12)
	suite.srIncrease(s, "1", memberA, 5)
	stakeSources[1].increase(suite, s, memberA, 7)
	suite.requirePower(memberA, id, 60)

	suite.Require().Equal([]string{"sr/5/" + memberA.String() + "/11/20"}, recordStrings(suite.topUpRecords("sr/5", memberA)))
	suite.Require().Equal([]string{"sr/1/" + memberA.String() + "/12/10"}, recordStrings(suite.topUpRecords("sr/1", memberA)))
	suite.Require().Equal([]string{"dr/ubze/" + memberA.String() + "/12/30"}, recordStrings(suite.topUpRecords("dr/ubze", memberA)))

	suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
	ballot, _ := suite.k.GetBallot(suite.ctx, id, memberA)
	suite.Require().Equal([]types.BallotShare{
		{Source: "sr/1", Amount: math.NewInt(10)},
		{Source: "sr/5", Amount: math.NewInt(20)},
		{Source: "dr/ubze", Amount: math.NewInt(30)},
	}, ballot.Shares)
	suite.requireTally(id, 60, 0, 0)
	suite.requireDenominator(id, 63)

	suite.atBlock(13)
	later, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	suite.requirePower(memberA, later, 15+120+37)
	suite.requireDenominator(later, 15+120+37+3)
}

// Index entries and records of sr/1 next to those of sr/10 (whose key starts
// with the same bytes), and heights above 255 and 65,535, where the
// big-endian height bytes change length of significance.
// Catches: SourcePrefix (types/keys.go) without its length prefix: the
// sr/1 lookups would then also see sr/10's entries, and a top-up on sr/1
// while only sr/10 has a proposal in voting would be recorded. And a
// little-endian heightKey (store_topup.go) or OpenSourceHeightKey: the record
// at 256 would sort below the submit height 250 and the proposal at 250 would
// count the whole stake.
func (suite *IntegrationTestSuite) TestTopUp_SourceAndHeightKeyOrdering() {
	s := suite.createLiveStakeDao(1, []string{"1"}, "")
	suite.createLiveStakeDao(2, []string{"10"}, "")
	suite.atBlock(5)
	suite.srJoin(s, "1", memberA, 100)
	suite.srJoin(s, "10", memberA, 100)

	suite.atBlock(10)
	onTen, err := suite.submit(memberB, 2, false)
	suite.Require().NoError(err)
	suite.atBlock(11)
	suite.srIncrease(s, "1", memberA, 50)
	suite.srIncrease(s, "10", memberA, 50)
	suite.Require().Empty(suite.topUpRecords("sr/1", memberA), "no proposal is in voting on sr/1")
	suite.Require().Equal([]int64{11}, suite.topUpHeights("sr/10", memberA))

	suite.atBlock(250)
	early, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	suite.atBlock(256)
	suite.srIncrease(s, "1", memberA, 10)
	suite.atBlock(65_000)
	late, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	suite.atBlock(65_536)
	suite.srIncrease(s, "1", memberA, 10)
	suite.Require().Equal([]string{
		"sr/1/" + memberA.String() + "/256/150",
		"sr/1/" + memberA.String() + "/65536/160",
	}, recordStrings(suite.topUpRecords("sr/1", memberA)))
	res, err := suite.k.TopUpRecords(suite.ctx, &types.QueryTopUpRecordsRequest{Source: "sr/1"})
	suite.Require().NoError(err)
	suite.Require().Len(res.Records, 2, "sr/10's record is not listed under sr/1")

	suite.atBlock(70_000)
	suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 2}, suite.cleanupTopUps("sr/1", memberA, 0, 0))
	suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1}, suite.cleanupTopUps("sr/10", memberA, 0, 0))
	suite.requirePower(memberA, early, 150)
	suite.requirePower(memberA, late, 160)
	suite.requirePower(memberA, onTen, 100)
}

// The DAO's own stake is left out of a proposal's denominator in full, with a
// join record at the submit height and with a top-up record at it: the
// reference height math.MaxInt64 in voterStake makes no record apply.
// Catches: that reference becoming ctx.BlockHeight() (electorate.go). The
// DAO's 60 joined in the submit block would then count 0 as its own stake
// (denominator 102 instead of 42), and after its top-up only the 60 recorded
// would (denominator 82 instead of 42).
func (suite *IntegrationTestSuite) TestTopUp_DaoOwnStakeLeftOutWithItsRecords() {
	src := stakeSources[0]
	s := suite.createLiveStakeDao(1, []string{"1"}, stakeDenom)
	suite.atBlock(5)
	src.join(suite, s, memberA, 40)
	suite.atBlock(8)
	_, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)

	suite.atBlock(9)
	src.join(suite, s, daoAddress(1), 60)
	record, found := suite.k.GetJoinRecord(suite.ctx, src.source, daoAddress(1))
	suite.Require().True(found)
	suite.Require().Equal(int64(9), record.Height)
	atJoin, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	// memberA's 40 and memberB's 1 in each source; the DAO's stake is out
	suite.requireDenominator(atJoin, 42)

	suite.atBlock(10)
	src.increase(suite, s, daoAddress(1), 40)
	suite.Require().Equal([]int64{10}, suite.topUpHeights(string(src.source), daoAddress(1)))
	atTopUp, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	suite.requireDenominator(atTopUp, 42)

	power := suite.votingPower(1, daoAddress(1).String())
	suite.Require().True(power.Current.IsZero())
	suite.Require().Len(power.Proposals, 3)
	for _, proposal := range power.Proposals {
		suite.Require().True(proposal.EligibleWeight.IsZero(), "proposal %d", proposal.ProposalId)
	}
}

// The top-up hook's gas is the same with 1 and with 10 proposals in voting on
// the source (one per block, so the index holds 10 heights).
// Catches: newestOpenHeight (store_open_source.go) walking the source's
// index entries forward to the last one instead of one reverse seek.
func (suite *IntegrationTestSuite) TestTopUp_HookGasDoesNotGrowWithOpenProposals() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			measure := func(proposals int) uint64 {
				suite.SetupTest()
				s := suite.createStakeDao()
				stakeInBoth(s, memberB)
				suite.atBlock(5)
				src.join(suite, s, memberA, 100)
				for i := 0; i < proposals; i++ {
					suite.atBlock(int64(10 + i))
					_, err := suite.submit(memberB, 1, false)
					suite.Require().NoError(err)
				}

				suite.atBlock(100)
				gas := suite.gasOf(func() { src.increase(suite, s, memberA, 1) })
				suite.Require().Equal([]string{fmt.Sprintf("%s/%s/100/100", src.source, memberA)}, recordStrings(suite.topUpRecords(string(src.source), memberA)))

				return gas
			}

			suite.Require().Equal(measure(1), measure(10), "top-up hook gas")
		})
	}
}

// A cleanup that evaluates the read rule reads only its batch: one proposal
// in voting (submitted at 50, below every record), start_height at the last
// two records and limit 2. Both are unread and deleted, and the gas is the
// same over 3 records as over 60: finding each record's previous record is
// one reverse seek.
// Catches: lastTopUpBelow (store_topup.go) walking the pair's records from
// the first one up instead of one reverse seek, which costs more over 60
// records.
func (suite *IntegrationTestSuite) TestCleanupTopUps_ReadRuleGasDoesNotGrowWithRecords() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			measure := func(n int) uint64 {
				suite.SetupTest()
				s := suite.createStakeDao()
				stakeInBoth(s, memberB)
				suite.atBlock(5)
				src.join(suite, s, memberA, 100)
				suite.atBlock(50)
				_, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				suite.earlierTopUps(src, n)

				suite.atBlock(300)
				start := int64(100 + n - 2)
				var res *types.MsgCleanupTopUpRecordsResponse
				gas := suite.gasOf(func() { res = suite.cleanupTopUps(string(src.source), memberA, start, 2) })
				suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 2, Deleted: 2}, res)
				suite.Require().Len(suite.topUpRecords(string(src.source), memberA), n-2)

				return gas
			}

			suite.Require().Equal(measure(3), measure(60), "cleanup gas")
		})
	}
}

// Settling the only proposal on the source takes it out of the index: a
// top-up then writes no record. Exported and imported, the settled proposal
// gets no index entry back: a top-up after the import writes none either.
// Catches: a settle that leaves the index entry (removeOpenSourceIndex
// dropped from removeOpenMarker, which leaveVoting calls for a settle too):
// the first top-up is recorded. And SetAllProposals (store_proposal.go)
// calling setNewProposal, which writes the index, for a proposal that is no
// longer in voting: the second top-up is recorded.
func (suite *IntegrationTestSuite) TestTopUp_SettledProposalLeavesTheIndex() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.closeProposal(id, true)

			suite.atBlock(11)
			src.increase(suite, s, memberA, 10)
			suite.Require().Empty(suite.topUpRecords(string(src.source), memberA))

			exported := dao.ExportGenesis(suite.ctx, suite.k)
			k, ctx := keepertest.DaoKeeper(suite.T(), keepertest.DaoCodec(), suite.router, suite.acc, suite.bank, suite.rewards, suite.trade)
			dao.InitGenesis(ctx, &k, *exported)
			suite.k = &k
			suite.msgServer = keeper.NewMsgServerImpl(suite.k)
			suite.ctx = ctx
			proposal, found := suite.k.GetProposal(suite.ctx, id)
			suite.Require().True(found)
			suite.Require().Equal(types.ProposalStatus_REJECTED, proposal.Status)

			suite.atBlock(12)
			src.increase(suite, s, memberA, 10)
			suite.Require().Empty(suite.topUpRecords(string(src.source), memberA))
			suite.Require().Empty(suite.k.GetAllTopUpRecords(suite.ctx))
		})
	}
}
