package keeper_test

import (
	"fmt"
	"math/rand"
	"slices"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	keepertest "github.com/bze-alphateam/bze/testutil/keeper"
	"github.com/bze-alphateam/bze/x/dao/keeper"
	dao "github.com/bze-alphateam/bze/x/dao/module"
	"github.com/bze-alphateam/bze/x/dao/types"
)

// modelBallot is a ballot as the model expects it: its option and its share
// per source.
type modelBallot struct {
	option types.VoteOption
	shares map[string]int64
}

// modelProposal is what the model keeps of a proposal in voting: the stake of
// every address in every source at its submission, the shares an exit or a
// join after the submission zeroed, and the ballots.
type modelProposal struct {
	id, daoId   uint64
	stake       map[string]map[string]int64
	zeroed      map[string]map[string]bool
	ballots     map[string]modelBallot
	denominator int64
}

// weight is the model's weight of the address on the proposal: per source,
// the stake at the submission, or 0 after an exit or a join since then.
func (p modelProposal) weight(addr string) (int64, map[string]int64) {
	total, shares := int64(0), map[string]int64{}
	for source, amount := range p.stake[addr] {
		if amount <= 0 || p.zeroed[addr][source] {
			continue
		}
		total += amount
		shares[source] = amount
	}

	return total, shares
}

// tally is the model's yes, no and abstain sums.
func (p modelProposal) tally() (yes, no, abstain int64) {
	for _, ballot := range p.ballots {
		weight := int64(0)
		for _, amount := range ballot.shares {
			weight += amount
		}
		switch ballot.option {
		case types.VoteOption_YES:
			yes += weight
		case types.VoteOption_NO:
			no += weight
		case types.VoteOption_ABSTAIN:
			abstain += weight
		}
	}

	return yes, no, abstain
}

// stakeIn is the address's stake in the source and whether it participates.
func stakeIn(s stakes, src stakeSource, addr sdk.AccAddress) (int64, bool) {
	if src.name == stakeSources[0].name {
		amount, ok := s.sr["1"][addr.String()]
		return amount, ok
	}
	amount, ok := s.dr[stakeDenom][addr.String()]

	return amount, ok
}

// A seeded random sequence over two DAOs sharing staking reward 1 and the
// Denom Reward, one action per block (so the accepted same-block cases stay
// out): join, top-up, exit, submit, cancel, settle, vote, cleanup and
// export/import. After every action each voter's weight on each proposal in
// voting is the model's ("the stake at the submission, 0 after an exit or a
// join at or after it"), each tally is the model's ballots, and yes + no +
// abstain stays within the pinned denominator. A cleanup is checked like any
// other action, so it never changes a weight.
// Each seed must reach the interesting cases: at least one top-up recorded
// while a proposal was in voting and one cleanup that deleted a record.
// Catches any mistake in the record, index or cleanup code that makes a
// weight differ from the rule in some sequence, beyond the fixed scenarios.
func (suite *IntegrationTestSuite) TestTopUp_RandomSequencesMatchTheModel() {
	stakers := []sdk.AccAddress{memberA, memberC, attackerAddr}
	voters := []sdk.AccAddress{memberA, memberC, attackerAddr, memberB}
	options := []types.VoteOption{types.VoteOption_YES, types.VoteOption_NO, types.VoteOption_ABSTAIN}

	for _, seed := range []int64{1, 2, 3, 5} {
		suite.Run(fmt.Sprintf("seed %d", seed), func() {
			suite.SetupTest()
			rng := rand.New(rand.NewSource(seed)) //nolint:gosec // a fixed seed: a reproducible sequence, not a secret
			s := suite.createLiveStakeDao(1, []string{"1"}, stakeDenom)
			suite.createLiveStakeDao(2, []string{"1"}, stakeDenom)
			var open []*modelProposal
			recordedTopUps, deletingCleanups := 0, 0
			// how often each action ran, for the failure message
			ran := map[string]int{}

			openOf := func(daoId uint64) int {
				count := 0
				for _, p := range open {
					if p.daoId == daoId {
						count++
					}
				}
				return count
			}
			closeAt := func(i int) {
				open = slices.Delete(open, i, i+1)
			}

			check := func(step int, action string) {
				msg := fmt.Sprintf("step %d (%s)", step, action)
				for _, daoId := range []uint64{1, 2} {
					var want []uint64
					for _, p := range open {
						if p.daoId == daoId {
							want = append(want, p.id)
						}
					}
					slices.Sort(want)
					for _, voter := range voters {
						res := suite.votingPower(daoId, voter.String())
						var listed []uint64
						for _, power := range res.Proposals {
							listed = append(listed, power.ProposalId)
							i := slices.IndexFunc(open, func(p *modelProposal) bool { return p.id == power.ProposalId })
							suite.Require().GreaterOrEqual(i, 0, "%s: proposal %d is listed but not in voting", msg, power.ProposalId)
							weight, _ := open[i].weight(voter.String())
							suite.Require().Equal(math.NewInt(weight).String(), power.EligibleWeight.String(), "%s: weight of %s on proposal %d", msg, voter, power.ProposalId)
						}
						slices.Sort(listed)
						suite.Require().Equal(want, listed, "%s: proposals in voting of dao %d", msg, daoId)
					}
				}
				for _, p := range open {
					yes, no, abstain := p.tally()
					proposal, found := suite.k.GetProposal(suite.ctx, p.id)
					suite.Require().True(found)
					suite.Require().Equal([]string{math.NewInt(yes).String(), math.NewInt(no).String(), math.NewInt(abstain).String()},
						[]string{proposal.Yes.String(), proposal.No.String(), proposal.Abstain.String()}, "%s: tally of proposal %d", msg, p.id)
					suite.requireDenominator(p.id, p.denominator)
					suite.requireInvariants(p.id, voters...)
				}
			}

			height := int64(10)
			for step := 0; step < 100; step++ {
				height++
				suite.atBlock(height)
				action := ""
				switch roll := rng.Intn(100); {
				case roll < 30: // join or top up
					addr := stakers[rng.Intn(len(stakers))]
					src := stakeSources[rng.Intn(len(stakeSources))]
					if _, ok := stakeIn(s, src, addr); ok {
						action = "top-up"
						before := len(suite.topUpRecords(string(src.source), addr))
						src.increase(suite, s, addr, 1+rng.Int63n(50))
						if len(suite.topUpRecords(string(src.source), addr)) > before {
							suite.Require().NotEmpty(open, "a top-up with no proposal in voting wrote a record")
							recordedTopUps++
						}
						break
					}
					action = "join"
					src.join(suite, s, addr, 1+rng.Int63n(100))
					for _, p := range open {
						if p.zeroed[addr.String()] == nil {
							p.zeroed[addr.String()] = map[string]bool{}
						}
						p.zeroed[addr.String()][string(src.source)] = true
					}
				case roll < 38: // exit
					addr := stakers[rng.Intn(len(stakers))]
					src := stakeSources[rng.Intn(len(stakeSources))]
					if _, ok := stakeIn(s, src, addr); !ok {
						action = "nothing"
						break
					}
					action = "exit"
					src.exit(suite, s, addr)
					for _, p := range open {
						if p.zeroed[addr.String()] == nil {
							p.zeroed[addr.String()] = map[string]bool{}
						}
						p.zeroed[addr.String()][string(src.source)] = true
						if ballot, ok := p.ballots[addr.String()]; ok {
							delete(ballot.shares, string(src.source))
						}
					}
				case roll < 50: // submit
					daoId := uint64(1 + rng.Intn(2))
					if openOf(daoId) >= 10 {
						action = "nothing"
						break
					}
					action = "submit"
					id, err := suite.submit(memberB, daoId, false)
					suite.Require().NoError(err)
					p := &modelProposal{id: id, daoId: daoId, stake: map[string]map[string]int64{}, zeroed: map[string]map[string]bool{}, ballots: map[string]modelBallot{}}
					for _, voter := range voters {
						p.stake[voter.String()] = map[string]int64{}
						for _, src := range stakeSources {
							amount, _ := stakeIn(s, src, voter)
							p.stake[voter.String()][string(src.source)] = amount
							p.denominator += amount
						}
					}
					open = append(open, p)
				case roll < 55: // cancel
					if len(open) == 0 {
						action = "nothing"
						break
					}
					action = "cancel"
					i := rng.Intn(len(open))
					suite.Require().NoError(suite.cancel(memberB, open[i].id))
					closeAt(i)
				case roll < 60: // settle
					if len(open) == 0 {
						action = "nothing"
						break
					}
					action = "settle"
					i := rng.Intn(len(open))
					suite.endVoting(open[i].id, 0)
					_, err := suite.settle(open[i].id)
					suite.Require().NoError(err)
					closeAt(i)
					suite.atBlock(height)
				case roll < 85: // vote
					if len(open) == 0 {
						action = "nothing"
						break
					}
					action = "vote"
					p := open[rng.Intn(len(open))]
					voter := voters[rng.Intn(len(voters))]
					option := options[rng.Intn(len(options))]
					weight, shares := p.weight(voter.String())
					previous, revote := p.ballots[voter.String()]
					previousWeight := int64(0)
					for _, amount := range previous.shares {
						previousWeight += amount
					}
					err := suite.vote(voter, p.id, option)
					switch {
					case revote && previous.option == option && previousWeight > 0:
						suite.Require().ErrorIs(err, types.ErrSameVote)
					case weight == 0:
						suite.Require().ErrorIs(err, types.ErrNoVotingPower)
					default:
						suite.Require().NoError(err)
						p.ballots[voter.String()] = modelBallot{option: option, shares: shares}
					}
				case roll < 97: // cleanup
					action = "cleanup"
					// a pair holding records, when there is one: a cleanup of
					// a pair without any proves nothing
					type pair struct {
						addr sdk.AccAddress
						src  stakeSource
					}
					var withRecords []pair
					for _, addr := range stakers {
						for _, src := range stakeSources {
							if len(suite.topUpRecords(string(src.source), addr)) > 0 {
								withRecords = append(withRecords, pair{addr: addr, src: src})
							}
						}
					}
					addr := stakers[rng.Intn(len(stakers))]
					src := stakeSources[rng.Intn(len(stakeSources))]
					if len(withRecords) > 0 {
						picked := withRecords[rng.Intn(len(withRecords))]
						addr, src = picked.addr, picked.src
					}
					start := int64(0)
					if rng.Intn(3) == 0 {
						start = rng.Int63n(height + 1)
					}
					if res := suite.cleanupTopUps(string(src.source), addr, start, uint64(rng.Intn(4))); res.Deleted > 0 {
						deletingCleanups++
					}
				default: // export and import
					action = "export/import"
					exported := dao.ExportGenesis(suite.ctx, suite.k)
					suite.Require().NoError(exported.Validate())
					k, ctx := keepertest.DaoKeeper(suite.T(), keepertest.DaoCodec(), suite.router, suite.acc, suite.bank, suite.rewards, suite.trade)
					dao.InitGenesis(ctx, &k, *exported)
					suite.k = &k
					suite.msgServer = keeper.NewMsgServerImpl(suite.k)
					suite.ctx = ctx
					suite.atBlock(height)
				}

				check(step, action)
				ran[action]++
			}

			suite.Require().Positive(recordedTopUps, "no top-up was recorded while a proposal was in voting; actions run: %v", ran)
			suite.Require().Positive(deletingCleanups, "no cleanup deleted a record; actions run: %v", ran)
		})
	}
}
