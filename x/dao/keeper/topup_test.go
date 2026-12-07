package keeper_test

import (
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"

	"github.com/bze-alphateam/bze/x/dao/keeper"
	dao "github.com/bze-alphateam/bze/x/dao/module"
	"github.com/bze-alphateam/bze/x/dao/types"

	keepertest "github.com/bze-alphateam/bze/testutil/keeper"
)

// proposalPower is the weight the VotingPower query reports for the address
// on the proposal, the weight a vote would count now. The query must list the
// proposal: one it leaves out (not in voting, or a bug) fails the test rather
// than reading as 0.
func (suite *IntegrationTestSuite) proposalPower(addr sdk.AccAddress, proposalId uint64) math.Int {
	proposal, found := suite.k.GetProposal(suite.ctx, proposalId)
	suite.Require().True(found)
	res, err := suite.k.VotingPower(suite.ctx, &types.QueryVotingPowerRequest{DaoId: proposal.DaoId, Address: addr.String()})
	suite.Require().NoError(err)
	for _, power := range res.Proposals {
		if power.ProposalId == proposalId {
			return power.EligibleWeight
		}
	}

	suite.Require().Failf("proposal not listed", "the VotingPower query of %s does not list proposal %d", addr, proposalId)

	return math.ZeroInt()
}

// requirePower checks the weight the VotingPower query reports.
func (suite *IntegrationTestSuite) requirePower(addr sdk.AccAddress, proposalId uint64, want int64) {
	suite.Require().Equal(math.NewInt(want).String(), suite.proposalPower(addr, proposalId).String(), "voting power on proposal %d", proposalId)
}

// topUpRecords lists the address's top-up records on the source through the
// TopUpRecords query.
func (suite *IntegrationTestSuite) topUpRecords(source string, addr sdk.AccAddress) []types.TopUpRecord {
	res, err := suite.k.TopUpRecords(suite.ctx, &types.QueryTopUpRecordsRequest{Source: source, Address: addr.String()})
	suite.Require().NoError(err)

	return res.Records
}

// topUpHeights lists the heights of the address's top-up records on the source.
func (suite *IntegrationTestSuite) topUpHeights(source string, addr sdk.AccAddress) []int64 {
	var heights []int64
	for _, record := range suite.topUpRecords(source, addr) {
		heights = append(heights, record.Height)
	}

	return heights
}

// cleanupTopUps sends MsgCleanupTopUpRecords from settlerAddr.
func (suite *IntegrationTestSuite) cleanupTopUps(source string, addr sdk.AccAddress, startHeight int64, limit uint64) *types.MsgCleanupTopUpRecordsResponse {
	res, err := suite.msgServer.CleanupTopUpRecords(suite.ctx, types.NewMsgCleanupTopUpRecords(settlerAddr.String(), source, addr.String(), startHeight, limit))
	suite.Require().NoError(err)

	return res
}

// stakeInBoth gives the address a stake of 1 in both sources with no join
// record, so it can propose whatever the electorate is.
func stakeInBoth(s stakes, addr sdk.AccAddress) {
	s.joinSr("1", addr, 1)
	s.joinDr(stakeDenom, addr, 1)
}

// BZE-301, the parent example: 1,000 staked at the submission and 10 added
// during the vote. The stake already there keeps counting, for a first vote
// and for a changed one; a proposal submitted after the top-up counts all of it.
func (suite *IntegrationTestSuite) TestTopUp_StakeBeforeSubmissionKeepsCounting() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			suite.atBlock(5)
			src.join(suite, s, memberA, 1000)
			src.join(suite, s, memberB, 10)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)

			suite.atBlock(11)
			src.increase(suite, s, memberA, 10)
			suite.requirePower(memberA, id, 1000)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 1000, 0, 0)

			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_NO))
			suite.requireTally(id, 0, 1000, 0)
			suite.requirePower(memberA, id, 1000)
			suite.requireInvariants(id, memberA)

			suite.atBlock(12)
			later, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.requirePower(memberA, later, 1010)
			suite.Require().NoError(suite.vote(memberA, later, types.VoteOption_YES))
			suite.requireTally(later, 1010, 0, 0)
			suite.requirePower(memberA, id, 1000)
		})
	}
}

// Three top-ups after the submission still count the stake from before the
// first one: only the first writes a record.
func (suite *IntegrationTestSuite) TestTopUp_SeveralTopUpsKeepTheFirstAmount() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 1000)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)

			for height := int64(11); height <= 13; height++ {
				suite.atBlock(height)
				src.increase(suite, s, memberA, 100)
			}

			suite.Require().Equal([]types.TopUpRecord{{Source: string(src.source), Address: memberA.String(), Height: 11, Amount: math.NewInt(1000)}}, suite.topUpRecords(string(src.source), memberA))
			suite.requirePower(memberA, id, 1000)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 1000, 0, 0)
		})
	}
}

// Two proposals with a top-up between them and one after: each counts the
// stake present at its own submission, and a third, later one all of it.
func (suite *IntegrationTestSuite) TestTopUp_EachProposalCountsItsOwnSubmission() {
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
			suite.atBlock(14)
			third, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)

			suite.Require().Equal([]int64{11, 13}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, first, 100)
			suite.requirePower(memberA, second, 150)
			suite.requirePower(memberA, third, 175)
			for _, id := range []uint64{first, second, third} {
				suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			}
			suite.requireTally(first, 100, 0, 0)
			suite.requireTally(second, 150, 0, 0)
			suite.requireTally(third, 175, 0, 0)
		})
	}
}

// Stake that joined before any DAO used the source has no join record; a
// top-up during a vote still counts only the amount from before it.
func (suite *IntegrationTestSuite) TestTopUp_StakeWithoutJoinRecord() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			stakeInBoth(s, memberA)
			if src.name == "staking reward" {
				s.joinSr("1", memberA, 40)
			} else {
				s.joinDr(stakeDenom, memberA, 40)
			}

			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(11)
			src.increase(suite, s, memberA, 60)

			_, found := suite.k.GetJoinRecord(suite.ctx, src.source, memberA)
			suite.Require().False(found)
			// 40 from the topped-up source, 1 from the other
			suite.requirePower(memberA, id, 41)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 41, 0, 0)
		})
	}
}

// An exit during the vote takes the ballot's share away; re-joining and
// topping up during the same vote gives no weight on it, while a proposal
// submitted later counts the whole new stake.
func (suite *IntegrationTestSuite) TestTopUp_ExitRejoinTopUpDuringVote() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 30)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(11)
			src.increase(suite, s, memberA, 10)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 30, 0, 0)

			suite.atBlock(12)
			src.exit(suite, s, memberA)
			suite.requireTally(id, 0, 0, 0)
			suite.requirePower(memberA, id, 0)
			suite.requireInvariants(id, memberA)

			suite.atBlock(13)
			src.join(suite, s, memberA, 20)
			suite.atBlock(14)
			src.increase(suite, s, memberA, 5)
			suite.requirePower(memberA, id, 0)
			suite.Require().ErrorIs(suite.vote(memberA, id, types.VoteOption_YES), types.ErrNoVotingPower)

			suite.atBlock(15)
			later, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.requirePower(memberA, later, 25)
		})
	}
}

// otherElectorate is the DAO's electorate without src, so that only open
// proposals pin src.
func otherElectorate(src stakeSource) ([]string, string) {
	if src.name == "staking reward" {
		return nil, stakeDenom
	}

	return []string{"1"}, ""
}

// The one-block case. A staker tops up while proposal P0 is the only user of
// the source; in one block P0 is closed, the staker exits and re-joins with
// 10, the DAO uses the source again and P1 is submitted. The re-join on the
// unpinned source still writes a join record, because the staker's records
// remain, so P1 gives 0 and never the old amount, also after the staker tops
// back up. With partial, the cleanup deletes part of the records first.
func (suite *IntegrationTestSuite) TestTopUp_RejoinInSubmissionBlockAfterLastUser() {
	for _, partial := range []bool{false, true} {
		for _, src := range stakeSources {
			name := src.name
			if partial {
				name += " after a partial cleanup"
			}

			suite.Run(name, func() {
				suite.SetupTest()
				s := suite.createStakeDao()
				stakeInBoth(s, memberB)
				suite.atBlock(5)
				src.join(suite, s, memberA, 1000)
				suite.atBlock(10)
				p0, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				ids := []uint64{p0}
				if partial {
					suite.atBlock(100)
					src.increase(suite, s, memberA, 10)
					suite.atBlock(150)
					pq, err := suite.submit(memberB, 1, false)
					suite.Require().NoError(err)
					ids = append(ids, pq)
				}

				suite.atBlock(160)
				srIds, drDenom := otherElectorate(src)
				suite.Require().NoError(suite.updateElectorate(daoAddress(1), 1, srIds, drDenom))
				suite.atBlock(200)
				src.increase(suite, s, memberA, 10)
				for _, id := range ids {
					suite.Require().NoError(suite.cancel(memberB, id))
				}

				if partial {
					suite.Require().Equal([]int64{100, 200}, suite.topUpHeights(string(src.source), memberA))
					res := suite.cleanupTopUps(string(src.source), memberA, 0, 1)
					suite.Require().Equal(uint64(1), res.Deleted)
					suite.Require().Equal([]int64{200}, suite.topUpHeights(string(src.source), memberA))
				}

				src.exit(suite, s, memberA)
				src.join(suite, s, memberA, 10)
				record, found := suite.k.GetJoinRecord(suite.ctx, src.source, memberA)
				suite.Require().True(found)
				suite.Require().Equal(int64(200), record.Height)

				suite.Require().NoError(suite.updateElectorate(daoAddress(1), 1, []string{"1"}, stakeDenom))
				p1, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				suite.requirePower(memberA, p1, 0)

				suite.atBlock(210)
				src.increase(suite, s, memberA, 1_000_000)
				suite.requirePower(memberA, p1, 0)
				suite.Require().ErrorIs(suite.vote(memberA, p1, types.VoteOption_YES), types.ErrNoVotingPower)

				suite.atBlock(220)
				later, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				suite.requirePower(memberA, later, 1_000_010)
			})
		}
	}
}

// A record at the height of the join record gives 0 to a proposal submitted
// before them (the join check comes first); a record at a submit height is
// the one that proposal reads.
func (suite *IntegrationTestSuite) TestTopUp_RecordAtJoinAndAtSubmitHeight() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)

			// joined and topped up in one block, after the submission
			suite.atBlock(11)
			src.join(suite, s, memberA, 30)
			src.increase(suite, s, memberA, 5)
			suite.Require().Equal([]int64{11}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, id, 0)

			// topped up in the block of a later submission, after it
			suite.atBlock(20)
			src.join(suite, s, memberC, 40)
			suite.atBlock(30)
			later, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			src.increase(suite, s, memberC, 60)
			suite.Require().Equal([]types.TopUpRecord{{Source: string(src.source), Address: memberC.String(), Height: 30, Amount: math.NewInt(40)}}, suite.topUpRecords(string(src.source), memberC))
			suite.requirePower(memberC, later, 40)
			suite.requirePower(memberA, later, 35)
		})
	}
}

// Closing the newest open proposal (cancelled, or settled after its voting
// end), then topping up: the older proposal already has a record at or after
// its submit height, so no second record is written and its weight stays.
func (suite *IntegrationTestSuite) TestTopUp_NewestClosedThenTopUpWritesNothing() {
	closers := map[string]func(id uint64){
		"cancelled": func(id uint64) { suite.Require().NoError(suite.cancel(memberB, id)) },
		"settled": func(id uint64) {
			suite.endVoting(id, 0)
			status, err := suite.settle(id)
			suite.Require().NoError(err)
			suite.Require().Equal(types.ProposalStatus_REJECTED, status)
		},
	}
	for _, closer := range []string{"cancelled", "settled"} {
		for _, src := range stakeSources {
			suite.Run(src.name+" "+closer, func() {
				suite.SetupTest()
				s := suite.createStakeDao()
				stakeInBoth(s, memberB)
				suite.atBlock(5)
				src.join(suite, s, memberA, 100)
				suite.atBlock(10)
				older, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				suite.atBlock(12)
				newer, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				suite.atBlock(13)
				src.increase(suite, s, memberA, 50)
				suite.atBlock(14)
				closers[closer](newer)
				suite.ctx = suite.ctx.WithBlockHeight(15)
				src.increase(suite, s, memberA, 50)

				suite.Require().Equal([]int64{13}, suite.topUpHeights(string(src.source), memberA))
				suite.requirePower(memberA, older, 100)
			})
		}
	}
}

// The accepted same-block cases. With no proposal open, a top-up earlier in
// the block of a submission is not recorded and counts on it. With a proposal
// open when the top-up ran, it is recorded, so a proposal submitted later in
// that block does not count it, even when the earlier one was closed in
// between. A join earlier in the block of a submission gives 0 on it.
func (suite *IntegrationTestSuite) TestTopUp_SameBlockCases() {
	for _, src := range stakeSources {
		suite.Run(src.name+" no proposal open", func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			suite.atBlock(10)
			src.increase(suite, s, memberA, 50)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.Require().Empty(suite.topUpRecords(string(src.source), memberA))
			suite.requirePower(memberA, id, 150)
		})

		suite.Run(src.name+" a proposal open", func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			suite.atBlock(8)
			p0, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(10)
			src.increase(suite, s, memberA, 50)
			suite.Require().NoError(suite.cancel(memberB, p0))
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.requirePower(memberA, id, 100)
		})

		suite.Run(src.name+" a join", func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(10)
			src.join(suite, s, memberA, 100)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.requirePower(memberA, id, 0)
		})
	}
}

// A top-up with no proposal in voting on the source writes no record, even
// while a DAO uses the source.
func (suite *IntegrationTestSuite) TestTopUp_NoOpenProposalWritesNothing() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			suite.atBlock(6)
			src.increase(suite, s, memberA, 10)
			suite.Require().Empty(suite.topUpRecords(string(src.source), memberA))
			record, _ := suite.k.GetJoinRecord(suite.ctx, src.source, memberA)
			suite.Require().Equal(int64(5), record.Height)
		})
	}
}

// Inputs x/rewards never sends fail closed: no stake before the top-up (zero,
// negative or missing amounts) is recorded as 0, so the open proposal gets no
// weight from the source, and the hook never fails.
func (suite *IntegrationTestSuite) TestTopUp_NoStakeBeforeIsRecordedAsZero() {
	for _, tc := range []struct {
		desc            string
		added, newTotal math.Int
	}{
		{desc: "zero", added: math.NewInt(10), newTotal: math.NewInt(10)},
		{desc: "negative", added: math.NewInt(20), newTotal: math.NewInt(10)},
		{desc: "missing added", newTotal: math.NewInt(10)},
		{desc: "missing total", added: math.NewInt(10)},
	} {
		suite.Run(tc.desc, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)

			suite.atBlock(11)
			s.joinSr("1", memberA, 10)
			s.joinDr(stakeDenom, memberA, 10)
			suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardIncrease(suite.ctx, "1", memberA.String(), tc.added, tc.newTotal, stakeDenom))
			suite.Require().NoError(suite.k.DenomRewardHooks().AfterDenomRewardIncrease(suite.ctx, stakeDenom, memberA.String(), tc.added, tc.newTotal))

			for _, source := range []string{"sr/1", "dr/" + stakeDenom} {
				suite.Require().Equal([]types.TopUpRecord{{Source: source, Address: memberA.String(), Height: 11, Amount: math.ZeroInt()}}, suite.topUpRecords(source, memberA))
			}
			suite.requirePower(memberA, id, 0)
			suite.Require().ErrorIs(suite.vote(memberA, id, types.VoteOption_YES), types.ErrNoVotingPower)
		})
	}
}

// A record above the current stake (only a genesis import can make one)
// counts the current stake: the record amount is a cap, never a floor.
func (suite *IntegrationTestSuite) TestTopUp_RecordAboveStakeCountsTheStake() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 30)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.k.SetAllTopUpRecords(suite.ctx, []types.TopUpRecord{{Source: string(src.source), Address: memberA.String(), Height: 11, Amount: math.NewInt(5000)}})

			suite.requirePower(memberA, id, 30)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 30, 0, 0)
		})
	}
}

// The hooks, a vote and the VotingPower query all agree: the query reports
// the weight the vote then counts. Covered by requirePower before each vote
// above; this checks the DAO's current weight ignores the records.
func (suite *IntegrationTestSuite) TestTopUp_CurrentWeightIgnoresRecords() {
	s := suite.createStakeDao()
	stakeInBoth(s, memberB)
	suite.atBlock(5)
	stakeSources[0].join(suite, s, memberA, 30)
	suite.atBlock(10)
	_, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	suite.atBlock(11)
	stakeSources[0].increase(suite, s, memberA, 70)

	res, err := suite.k.VotingPower(suite.ctx, &types.QueryVotingPowerRequest{DaoId: 1, Address: memberA.String()})
	suite.Require().NoError(err)
	suite.Require().Equal(math.NewInt(100), res.Current)
}

// openRecordsScenario: memberA staked 1 at 90, a proposal was submitted at
// 100 and memberA added 1,000,000 at 110, so the record at 110 holds 1.
func (suite *IntegrationTestSuite) openRecordsScenario(src stakeSource) (stakes, uint64) {
	s := suite.createStakeDao()
	stakeInBoth(s, memberB)
	suite.atBlock(90)
	src.join(suite, s, memberA, 1)
	suite.atBlock(100)
	id, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)
	suite.atBlock(110)
	src.increase(suite, s, memberA, 1_000_000)

	return s, id
}

// start_height only positions the scan: whatever it is, a cleanup never
// deletes the record an open proposal reads, and the vote counts 1.
func (suite *IntegrationTestSuite) TestCleanupTopUps_StartHeightCannotDeleteANeededRecord() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			_, id := suite.openRecordsScenario(src)
			suite.atBlock(111)
			for _, start := range []int64{0, 101, 105, 110} {
				res := suite.cleanupTopUps(string(src.source), memberA, start, 0)
				suite.Require().Equal(uint64(1), res.Read, "start %d", start)
				suite.Require().Zero(res.Deleted, "start %d", start)
				suite.Require().Zero(res.NextStartHeight, "start %d", start)
			}

			suite.Require().Equal([]int64{110}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, id, 1)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 1, 0, 0)
		})
	}
}

// The same with two records: proposals at 100 and 120, records at 110 (1) and
// 130 (2). A scan starting between the records deletes nothing, and each
// proposal counts its own amount.
func (suite *IntegrationTestSuite) TestCleanupTopUps_StartBetweenTwoNeededRecords() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(90)
			src.join(suite, s, memberA, 1)
			suite.atBlock(100)
			first, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(110)
			src.increase(suite, s, memberA, 1)
			suite.atBlock(120)
			second, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(130)
			src.increase(suite, s, memberA, 1_000_000)

			for _, start := range []int64{111, 121, 125, 130} {
				res := suite.cleanupTopUps(string(src.source), memberA, start, 0)
				suite.Require().Zero(res.Deleted, "start %d", start)
			}

			suite.Require().Equal([]int64{110, 130}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, first, 1)
			suite.requirePower(memberA, second, 2)
		})
	}
}

// Condition 1: an address that left the source has no weight there, so all
// its records go, even while a proposal is open.
func (suite *IntegrationTestSuite) TestCleanupTopUps_NotAParticipant() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s, _ := suite.openRecordsScenario(src)
			suite.atBlock(111)
			src.exit(suite, s, memberA)

			res := suite.cleanupTopUps(string(src.source), memberA, 0, 0)
			suite.Require().Equal(uint64(1), res.Deleted)
			suite.Require().Empty(suite.topUpRecords(string(src.source), memberA))
		})
	}
}

// Condition 2: records at or below the join record serve only proposals the
// join check already zeroes; records above it stay.
func (suite *IntegrationTestSuite) TestCleanupTopUps_AtOrBelowJoinRecord() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s, id := suite.openRecordsScenario(src)
			suite.atBlock(111)
			src.exit(suite, s, memberA)
			suite.atBlock(112)
			src.join(suite, s, memberA, 10)
			suite.atBlock(113)
			later, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(114)
			src.increase(suite, s, memberA, 5)
			suite.Require().Equal([]int64{110, 114}, suite.topUpHeights(string(src.source), memberA))

			res := suite.cleanupTopUps(string(src.source), memberA, 0, 0)
			suite.Require().Equal(uint64(2), res.Read)
			suite.Require().Equal(uint64(1), res.Deleted)
			suite.Require().Equal([]int64{114}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, id, 0)
			suite.requirePower(memberA, later, 10)
		})
	}
}

// Condition 3: with no proposal in voting on the source every record goes.
// After cancelling many proposals that each caused one record, the cleanup
// removes them all.
func (suite *IntegrationTestSuite) TestCleanupTopUps_NoOpenProposal() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			for i := int64(1); i <= 5; i++ {
				suite.atBlock(10 * i)
				id, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				suite.atBlock(10*i + 1)
				src.increase(suite, s, memberA, 1)
				suite.Require().NoError(suite.cancel(memberB, id))
			}

			suite.Require().Len(suite.topUpRecords(string(src.source), memberA), 5)
			res := suite.cleanupTopUps(string(src.source), memberA, 0, 0)
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 5, Deleted: 5}, res)
			suite.Require().Empty(suite.topUpRecords(string(src.source), memberA))
			attrs := suite.lastEventAttrs(&types.EventTopUpRecordsCleaned{})
			suite.Require().Equal(`"5"`, attrs["deleted"])
			suite.Require().Equal(`"`+string(src.source)+`"`, attrs["source"])
			suite.Require().Equal(`"`+memberA.String()+`"`, attrs["address"])
		})
	}
}

// Condition 4: a record no open proposal reads goes, even after a record an
// open proposal at the lowest height still reads. The cap counts records
// read, and next_start_height continues where the previous call stopped.
func (suite *IntegrationTestSuite) TestCleanupTopUps_UnreadRecordsInBatches() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			suite.atBlock(10)
			kept, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(11)
			src.increase(suite, s, memberA, 1)
			for _, height := range []int64{20, 30, 40} {
				suite.atBlock(height)
				id, err := suite.submit(memberB, 1, false)
				suite.Require().NoError(err)
				suite.atBlock(height + 1)
				src.increase(suite, s, memberA, 1)
				suite.Require().NoError(suite.cancel(memberB, id))
			}
			suite.Require().Equal([]int64{11, 21, 31, 41}, suite.topUpHeights(string(src.source), memberA))

			res := suite.cleanupTopUps(string(src.source), memberA, 0, 2)
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 2, Deleted: 1, NextStartHeight: 22}, res)
			res = suite.cleanupTopUps(string(src.source), memberA, res.NextStartHeight, 2)
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 2, Deleted: 2}, res)

			suite.Require().Equal([]int64{11}, suite.topUpHeights(string(src.source), memberA))
			suite.requirePower(memberA, kept, 100)
		})
	}
}

// The cap comes from the cleanup_batch_size param when the message's limit
// is 0 or above it.
func (suite *IntegrationTestSuite) TestCleanupTopUps_LimitCappedByParam() {
	params := suite.k.GetParams(suite.ctx)
	params.CleanupBatchSize = 1
	suite.Require().NoError(suite.k.SetParams(suite.ctx, params))
	suite.k.SetAllTopUpRecords(suite.ctx, []types.TopUpRecord{
		{Source: "sr/1", Address: memberA.String(), Height: 3, Amount: math.NewInt(1)},
		{Source: "sr/1", Address: memberA.String(), Height: 4, Amount: math.NewInt(1)},
	})
	suite.stubStakes()

	for _, limit := range []uint64{0, 5} {
		res := suite.cleanupTopUps("sr/1", memberA, 0, limit)
		suite.Require().Equal(uint64(1), res.Read)
	}
	suite.Require().Empty(suite.topUpRecords("sr/1", memberA))
}

// A pair with no records is not an error.
func (suite *IntegrationTestSuite) TestCleanupTopUps_NoRecords() {
	suite.stubStakes()
	res := suite.cleanupTopUps("dr/"+stakeDenom, memberA, 0, 0)
	suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{}, res)
}

// The message server rejects what ValidateBasic rejects.
func (suite *IntegrationTestSuite) TestCleanupTopUps_InvalidMessage() {
	_, err := suite.msgServer.CleanupTopUpRecords(suite.ctx, types.NewMsgCleanupTopUpRecords(settlerAddr.String(), "sr/1", memberA.String(), -1, 0))
	suite.Require().Error(err)
}

// The TopUpRecords query lists a source's records by address and height, or
// one address's only, with pagination, and rejects invalid input.
func (suite *IntegrationTestSuite) TestQueryTopUpRecords() {
	records := []types.TopUpRecord{
		{Source: "sr/1", Address: memberA.String(), Height: 3, Amount: math.NewInt(1)},
		{Source: "sr/1", Address: memberA.String(), Height: 9, Amount: math.NewInt(2)},
		{Source: "sr/1", Address: memberB.String(), Height: 4, Amount: math.NewInt(3)},
		{Source: "sr/12", Address: memberA.String(), Height: 5, Amount: math.NewInt(4)},
	}
	suite.k.SetAllTopUpRecords(suite.ctx, records)

	res, err := suite.k.TopUpRecords(suite.ctx, &types.QueryTopUpRecordsRequest{Source: "sr/1"})
	suite.Require().NoError(err)
	suite.Require().ElementsMatch(records[:3], res.Records)

	res, err = suite.k.TopUpRecords(suite.ctx, &types.QueryTopUpRecordsRequest{Source: "sr/1", Address: memberA.String(), Pagination: &query.PageRequest{Limit: 1}})
	suite.Require().NoError(err)
	suite.Require().Equal(records[:1], res.Records)
	suite.Require().NotEmpty(res.Pagination.NextKey)
	res, err = suite.k.TopUpRecords(suite.ctx, &types.QueryTopUpRecordsRequest{Source: "sr/1", Address: memberA.String(), Pagination: &query.PageRequest{Key: res.Pagination.NextKey}})
	suite.Require().NoError(err)
	suite.Require().Equal(records[1:2], res.Records)

	res, err = suite.k.TopUpRecords(suite.ctx, &types.QueryTopUpRecordsRequest{Source: "dr/" + stakeDenom})
	suite.Require().NoError(err)
	suite.Require().Empty(res.Records)

	for _, req := range []*types.QueryTopUpRecordsRequest{
		nil,
		{Source: "xx/1"},
		{Source: "dr/" + string(make([]byte, 300))},
		{Source: "sr/1", Address: "bad"},
	} {
		_, err := suite.k.TopUpRecords(suite.ctx, req)
		suite.Require().Error(err)
	}
}

// Export then import keeps every top-up record and rebuilds the open-proposal
// index from the proposals: after the import a vote counts the same weight as
// before, and a new top-up during the vote is still recorded.
func (suite *IntegrationTestSuite) TestTopUp_GenesisRoundTrip() {
	for _, src := range stakeSources {
		suite.Run(src.name, func() {
			suite.SetupTest()
			s := suite.createStakeDao()
			stakeInBoth(s, memberB)
			suite.atBlock(5)
			src.join(suite, s, memberA, 100)
			src.join(suite, s, memberC, 40)
			suite.atBlock(10)
			id, err := suite.submit(memberB, 1, false)
			suite.Require().NoError(err)
			suite.atBlock(11)
			src.increase(suite, s, memberA, 50)
			suite.requirePower(memberA, id, 100)

			exported := dao.ExportGenesis(suite.ctx, suite.k)
			suite.Require().Len(exported.TopUpRecords, 1)

			k, ctx := keepertest.DaoKeeper(suite.T(), keepertest.DaoCodec(), suite.router, suite.acc, suite.bank, suite.rewards, suite.trade)
			dao.InitGenesis(ctx, &k, *exported)
			suite.k = &k
			suite.msgServer = keeper.NewMsgServerImpl(suite.k)
			suite.ctx = ctx
			suite.atBlock(12)

			suite.Require().Equal(exported.TopUpRecords, k.GetAllTopUpRecords(suite.ctx))
			suite.requirePower(memberA, id, 100)
			suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
			suite.requireTally(id, 100, 0, 0)

			// the index was rebuilt: memberC's top-up is recorded
			src.increase(suite, s, memberC, 60)
			suite.Require().Equal([]int64{12}, suite.topUpHeights(string(src.source), memberC))
			suite.requirePower(memberC, id, 40)
		})
	}
}

// The boundaries at a submit height. Two top-ups in the block of a
// submission, after it: the first records the stake from before it at that
// height, the second finds that record at the newest open submit height and
// writes nothing. The cleanup keeps the record, because the proposal
// submitted at its height reads it.
func (suite *IntegrationTestSuite) TestTopUp_TwoTopUpsAtTheSubmitHeight() {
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
			src.increase(suite, s, memberA, 10)
			src.increase(suite, s, memberA, 10)

			want := []types.TopUpRecord{{Source: string(src.source), Address: memberA.String(), Height: 10, Amount: math.NewInt(100)}}
			suite.Require().Equal(want, suite.topUpRecords(string(src.source), memberA))
			res := suite.cleanupTopUps(string(src.source), memberA, 0, 0)
			suite.Require().Equal(&types.MsgCleanupTopUpRecordsResponse{Read: 1}, res)
			suite.Require().Equal(want, suite.topUpRecords(string(src.source), memberA))
			suite.requirePower(memberA, id, 100)
		})
	}
}
