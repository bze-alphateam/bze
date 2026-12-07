package keeper_test

import (
	"fmt"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"go.uber.org/mock/gomock"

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
