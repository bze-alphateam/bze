package keeper_test

import (
	"strings"

	"cosmossdk.io/math"

	"github.com/bze-alphateam/bze/x/dao/types"
)

// x/rewards reports addresses in their standard lowercase spelling. An Exit
// hook carrying any other spelling of an address (bech32 also decodes the
// all-uppercase form to the same account) is ignored: the join records,
// ballots and tallies of the account stay as they are.
func (suite *IntegrationTestSuite) TestExitHook_NonStandardAddressIgnored() {
	s := suite.createStakeDao()
	s.joinSr("1", memberA, 30)
	s.joinDr(stakeDenom, memberA, 20)
	suite.atBlock(5)
	suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardJoin(suite.ctx, "1", memberA.String(), math.NewInt(30), stakeDenom))
	suite.Require().NoError(suite.k.DenomRewardHooks().AfterDenomRewardJoin(suite.ctx, stakeDenom, memberA.String(), math.NewInt(20)))

	suite.atBlock(10)
	id, err := suite.submit(memberA, 1, false)
	suite.Require().NoError(err)
	suite.Require().NoError(suite.vote(memberA, id, types.VoteOption_YES))
	before, found := suite.k.GetProposal(suite.ctx, id)
	suite.Require().True(found)

	upper := strings.ToUpper(memberA.String())
	suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardExit(suite.ctx, "1", upper, math.NewInt(30), stakeDenom))
	suite.Require().NoError(suite.k.DenomRewardHooks().AfterDenomRewardExit(suite.ctx, stakeDenom, upper, math.NewInt(20)))

	srRecord, found := suite.k.GetJoinRecord(suite.ctx, srSource, memberA)
	suite.Require().True(found)
	suite.Require().Equal(int64(5), srRecord.Height)
	drRecord, found := suite.k.GetJoinRecord(suite.ctx, drSource, memberA)
	suite.Require().True(found)
	suite.Require().Equal(int64(5), drRecord.Height)
	suite.Require().True(suite.k.HasVoteIndex(suite.ctx, srSource, memberA, id))
	suite.Require().True(suite.k.HasVoteIndex(suite.ctx, drSource, memberA, id))
	after, _ := suite.k.GetProposal(suite.ctx, id)
	suite.Require().True(before.Yes.IsPositive())
	suite.Require().Equal(before.Yes, after.Yes)
	suite.Require().Equal(0, suite.ballotReducedEvents())

	// the standard spelling still exits
	suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardExit(suite.ctx, "1", memberA.String(), math.NewInt(30), stakeDenom))
	_, found = suite.k.GetJoinRecord(suite.ctx, srSource, memberA)
	suite.Require().False(found)
	suite.Require().Equal(1, suite.ballotReducedEvents())
}

// A Join reported with a non-standard spelling still refreshes the decoded
// account's join record, and a top-up reported that way is recorded for the
// decoded account: the exit hook ignores such a spelling, but a top-up hook
// that recorded nothing would let the added stake count in full on the open
// proposals.
func (suite *IntegrationTestSuite) TestJoinHook_NonStandardAddressStillRecordsJoin() {
	s := suite.createStakeDao()
	s.joinSr("1", memberA, 30)
	s.joinDr(stakeDenom, memberA, 20)
	s.joinSr("1", memberB, 1) // no record: proposes and stays eligible
	suite.atBlock(5)
	suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardJoin(suite.ctx, "1", memberA.String(), math.NewInt(30), stakeDenom))
	suite.Require().NoError(suite.k.DenomRewardHooks().AfterDenomRewardJoin(suite.ctx, stakeDenom, memberA.String(), math.NewInt(20)))

	suite.atBlock(6)
	id, err := suite.submit(memberB, 1, false)
	suite.Require().NoError(err)

	upper := strings.ToUpper(memberA.String())
	suite.atBlock(8)
	s.joinSr("1", memberA, 31)
	suite.Require().NoError(suite.k.StakingRewardHooks().AfterStakingRewardIncrease(suite.ctx, "1", upper, math.NewInt(1), math.NewInt(31), stakeDenom))
	s.joinDr(stakeDenom, memberA, 21)
	suite.Require().NoError(suite.k.DenomRewardHooks().AfterDenomRewardIncrease(suite.ctx, stakeDenom, upper, math.NewInt(1), math.NewInt(21)))
	suite.Require().Equal([]types.TopUpRecord{{Source: "dr/" + stakeDenom, Address: memberA.String(), Height: 8, Amount: math.NewInt(20)}}, suite.topUpRecords("dr/"+stakeDenom, memberA))
	suite.Require().NoError(suite.k.DenomRewardHooks().AfterDenomRewardJoin(suite.ctx, stakeDenom, upper, math.NewInt(1)))

	srRecord, found := suite.k.GetJoinRecord(suite.ctx, srSource, memberA)
	suite.Require().True(found)
	suite.Require().Equal(int64(5), srRecord.Height)
	suite.Require().Equal([]types.TopUpRecord{{Source: "sr/1", Address: memberA.String(), Height: 8, Amount: math.NewInt(30)}}, suite.topUpRecords("sr/1", memberA))
	drRecord, found := suite.k.GetJoinRecord(suite.ctx, drSource, memberA)
	suite.Require().True(found)
	suite.Require().Equal(int64(8), drRecord.Height)

	// the staking reward counts the stake from before the top-up, the Denom
	// Reward nothing: it was joined again after the submission
	suite.requirePower(memberA, id, 30)
}
