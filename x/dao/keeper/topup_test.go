package keeper_test

import (
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/bze-alphateam/bze/x/dao/types"
)

// proposalPower is the weight the VotingPower query reports for the address
// on the proposal, the weight a vote would count now; zero when the query
// does not list the proposal.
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

	return math.ZeroInt()
}

// requirePower checks the weight the VotingPower query reports.
func (suite *IntegrationTestSuite) requirePower(addr sdk.AccAddress, proposalId uint64, want int64) {
	suite.Require().Equal(math.NewInt(want).String(), suite.proposalPower(addr, proposalId).String(), "voting power on proposal %d", proposalId)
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
