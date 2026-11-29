package interchaintest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/interchaintest/v10/ibc"
	"github.com/stretchr/testify/require"

	"github.com/bze-alphateam/bze/interchaintest/chain"
	"github.com/bze-alphateam/bze/interchaintest/helpers"
)

// The stakes of the multi-source case, one distinct amount per source and
// voter, so a share taken from the wrong source cannot match. A is staked in
// all three sources, B only in sr2, C (the witness) in sr1 and sr2.
const (
	dmsA1, dmsA2, dmsAd = 1_000, 2_000, 3_000 // A in sr1, sr2 and dr/stk
	dmsB2               = 500                 // B in sr2
	dmsC1, dmsC2        = 300, 700            // C in sr1 and sr2

	// every stake of the three sources: the pinned denominator of both
	// proposals
	dmsDenominator = dmsA1 + dmsA2 + dmsAd + dmsB2 + dmsC1 + dmsC2 // 7500

	// the quorum both settles are decided by: 0.65 × 7500 = 4875. P2 holds
	// only A's yes and A never revotes on it, so its settle depends on the
	// exit alone: reduced, 4000 < 4875 is REJECTED; unreduced, 6000 ≥ 4875
	// (all yes) would be EXECUTED.
	dmsQuorum = "0.65"
	// long enough for the votes, three exits and a revote, all in voting
	dmsVoting = "120s"

	// the hour epochs of a one-day lock in x/rewards
	dmsLockEpochs = daoSrLock * 24
)

// TestDaoMultiSourceVoter drives a stake DAO whose electorate holds two
// staking rewards and a denom reward through the real binary, with two
// proposals open at once. A, staked in all three sources, casts one ballot
// per proposal with one share per source; B, staked in one, adds its single
// share. A's exit of one source mid-vote takes only that share out of both of
// A's ballots (one EventBallotReduced per proposal), and the stake follows the
// reward's lock. A never revotes on the second proposal (P2), so P2's settle
// is decided by that reduction and the exported vote index shows A's other
// entries on P2 survived the exit. C, a witness staked in two sources, exits
// them one after the other and each exit reduces its ballot. A's revote on P1
// moves its remaining weight to the other option. The invariants I2 and I3
// (tally = sum of ballots, ballot = sum of shares) and I1, I5, I7 run after
// each step. The state carries over between the subtests, which run in order.
func TestDaoMultiSourceVoter(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: skipped in short mode")
	}
	ctx := context.Background()
	net := chain.Start(t, ctx, chain.WithGenesis(daoGenesis()...))
	s := setupDao(t, ctx, net)
	m := &multiSourceSuite{daoSuite: s}

	t.Run("1 a stake DAO on two staking rewards and a denom reward", m.createDao)
	t.Run("2 join records and eligibility before the submits", m.eligibleAtSubmit)
	t.Run("3 the pinned denominators", m.pinnedDenominator)
	t.Run("4 one ballot with one share per source", m.votes)
	t.Run("5 an exit takes out only its source's share, on both proposals", m.partialExit)
	t.Run("6 the witness exits its sources one by one", m.witnessExits)
	t.Run("7 a revote moves the remaining weight", m.revote)
	t.Run("8 the settles decide on the remaining shares", m.settle)
	t.Run("9 the exported vote index", m.exportedVoteIndex)
}

type multiSourceSuite struct {
	*daoSuite
	a, b, c  ibc.Wallet
	sr1, sr2 string
	d        daoRef
	p1, p2   uint64
}

func (m *multiSourceSuite) src1() string { return srSource(m.sr1) }
func (m *multiSourceSuite) src2() string { return srSource(m.sr2) }
func (m *multiSourceSuite) srcD() string { return drSource(m.stk) }

// 1. Two staking rewards and the denom reward of stk, all with the minimum
// lock: max_sr_per_dao (2) staking rewards plus the one denom reward. A and
// C join the staking rewards before the DAO exists, so nothing pins them and
// no join record is written.
func (m *multiSourceSuite) createDao(t *testing.T) {
	m.sr1 = m.newSR(t, daoSrLock, m.stk, daoSrDuration)
	m.sr2 = m.newSR(t, daoSrLock, m.stk, daoSrDuration)
	m.mustExec(t, m.funder, "rewards", "create-denom-reward", m.stk)

	m.a = m.users(t, 1, daoUserFunds, coins(dmsA1+dmsA2+dmsAd, m.stk)...)[0]
	m.b = m.users(t, 1, daoUserFunds, coins(dmsB2, m.stk)...)[0]
	m.c = m.users(t, 1, daoUserFunds, coins(dmsC1+dmsC2, m.stk)...)[0]
	m.joinSR(t, m.a, m.sr1, dmsA1)
	m.joinSR(t, m.a, m.sr2, dmsA2)
	m.joinSR(t, m.c, m.sr1, dmsC1)
	m.joinSR(t, m.c, m.sr2, dmsC2)

	cfg := defaultCfg()
	cfg.quorum, cfg.expQuorum, cfg.voting = dmsQuorum, "0.7", dmsVoting
	el := daoElectorate{SrIDs: []string{m.sr1, m.sr2}, DrDenom: m.stk}
	m.d = m.createStake(t, m.a, cfg, el, "")
	d := m.dao(t, m.d.id)
	require.NotNil(t, d.Electorate)
	require.Equal(t, el, *d.Electorate)
	require.EqualValues(t, daoMaxSr, len(d.Electorate.SrIDs), "as many staking rewards as max_sr_per_dao")
	m.requireInvariants(t)
}

// 2. The sources are pinned now, so A's join of the denom reward and B's
// join of sr2 are recorded at their heights. Both are before the submit
// blocks, so all of A's stake and B's counts on both proposals (D3).
func (m *multiSourceSuite) eligibleAtSubmit(t *testing.T) {
	for _, src := range []string{m.src1(), m.src2()} {
		for _, w := range []ibc.Wallet{m.a, m.c} {
			_, found := m.joinRecord(t, src, w.FormattedAddress())
			require.False(t, found, "%s joined %s before the dao pinned it: no record", w.FormattedAddress(), src)
		}
	}
	aJoin := m.joinDR(t, m.a, m.stk, dmsAd)
	bJoin := m.joinSR(t, m.b, m.sr2, dmsB2)
	h, found := m.joinRecord(t, m.srcD(), m.a.FormattedAddress())
	require.True(t, found, "a join on a pinned source is recorded")
	require.Equal(t, aJoin.Height, h)
	h, found = m.joinRecord(t, m.src2(), m.b.FormattedAddress())
	require.True(t, found)
	require.Equal(t, bJoin.Height, h)

	m.p1 = m.submit(t, m.a, m.d, "multi-source", nil)
	m.p2 = m.submit(t, m.a, m.d, "multi-source, no revote", nil)
	for _, pid := range []uint64{m.p1, m.p2} {
		p := m.prop(t, pid)
		require.Greater(t, int64(p.SubmitHeight), aJoin.Height, "A's denom reward join is before the submit block")
		require.Greater(t, int64(p.SubmitHeight), bJoin.Height, "B's join is before the submit block")
		require.NotNil(t, p.PinnedElectorate)
		require.Equal(t, *m.dao(t, m.d.id).Electorate, *p.PinnedElectorate)
	}

	for _, c := range []struct {
		w      ibc.Wallet
		shares []daoShare
	}{
		{m.a, m.shares(m.src1(), dmsA1, m.src2(), dmsA2, m.srcD(), dmsAd)},
		{m.b, m.shares(m.src2(), dmsB2)},
		{m.c, m.shares(m.src1(), dmsC1, m.src2(), dmsC2)},
	} {
		vp := m.votingPower(t, m.d.id, c.w.FormattedAddress())
		require.Equal(t, sumShares(c.shares).String(), vp.Current)
		require.Len(t, vp.Proposals, 2)
		for i, pid := range []uint64{m.p1, m.p2} {
			require.EqualValues(t, pid, vp.Proposals[i].ProposalID)
			require.Equal(t, sumShares(c.shares).String(), vp.eligible(t, pid).String())
			require.Equal(t, c.shares, vp.Proposals[i].Shares, "one eligible share per source of %s on %d", c.w.FormattedAddress(), pid)
		}
	}
	m.requireInvariants(t)
}

// 3. The denominator is the stake of the three sources at submit (the DAO
// has none), on both proposals.
func (m *multiSourceSuite) pinnedDenominator(t *testing.T) {
	sum := m.srStaked(t, m.sr1).Add(m.srStaked(t, m.sr2)).Add(m.drStaked(t, m.stk))
	require.Equal(t, strconv.Itoa(dmsDenominator), sum.String(), "the denominator is the sum of the sources' stakes")
	for _, pid := range []uint64{m.p1, m.p2} {
		require.Equal(t, strconv.Itoa(dmsDenominator), m.prop(t, pid).PinnedDenominator)
	}
	require.Equal(t, strconv.Itoa(dmsA1+dmsC1), m.srStaked(t, m.sr1).String())
	require.Equal(t, strconv.Itoa(dmsA2+dmsB2+dmsC2), m.srStaked(t, m.sr2).String())
	require.Equal(t, strconv.Itoa(dmsAd), m.drStaked(t, m.stk).String())
}

// 4. On P1, A votes no with one share per source, B's yes adds only its sr2
// share and C abstains with its two shares. On P2, A alone votes yes with
// its three shares.
func (m *multiSourceSuite) votes(t *testing.T) {
	require.Equal(t, "6000", m.voteWeight(t, m.a, m.p1, "no").String())
	m.requireBallot(t, m.p1, m.a, "NO", m.shares(m.src1(), dmsA1, m.src2(), dmsA2, m.srcD(), dmsAd))
	m.requireTallyOf(t, m.p1, 0, 6000, 0)

	require.Equal(t, "500", m.voteWeight(t, m.b, m.p1, "yes").String())
	m.requireBallot(t, m.p1, m.b, "YES", m.shares(m.src2(), dmsB2))
	m.requireTallyOf(t, m.p1, 500, 6000, 0)

	require.Equal(t, "1000", m.voteWeight(t, m.c, m.p1, "abstain").String())
	m.requireBallot(t, m.p1, m.c, "ABSTAIN", m.shares(m.src1(), dmsC1, m.src2(), dmsC2))
	m.requireTallyOf(t, m.p1, 500, 6000, 1000)

	require.Equal(t, "6000", m.voteWeight(t, m.a, m.p2, "yes").String())
	m.requireBallot(t, m.p2, m.a, "YES", m.shares(m.src1(), dmsA1, m.src2(), dmsA2, m.srcD(), dmsAd))
	m.requireTallyOf(t, m.p2, 6000, 0, 0)
	m.requireInvariants(t)
}

// 5. A exits sr2 mid-vote: one EventBallotReduced per proposal for that
// source and share, both tallies drop by exactly it, A's other shares and
// B's sr2 share stay, and the denominators do not move. The stake is not
// returned: it waits a one-day lock (24 hour epochs) in x/rewards' pending
// unlocks.
func (m *multiSourceSuite) partialExit(t *testing.T) {
	require.False(t, m.proposal(t, m.p2).VotingEnded, "the exit is within the voting period")
	stkBefore := m.bal(t, m.a.FormattedAddress(), m.stk)
	out := m.exitSR(t, m.a, m.sr2)

	var got []map[string]string
	for _, e := range daoEvents(out, "EventBallotReduced") {
		got = append(got, pick(e.Attributes, "proposal_id", "voter", "source", "amount"))
	}
	want := func(pid uint64) map[string]string {
		return map[string]string{
			"proposal_id": daoU64(pid),
			"voter":       m.a.FormattedAddress(),
			"source":      m.src2(),
			"amount":      strconv.Itoa(dmsA2),
		}
	}
	require.ElementsMatch(t, []map[string]string{want(m.p1), want(m.p2)}, got, "one exit reduces A's ballot on each open proposal")

	m.requireBallot(t, m.p1, m.a, "NO", m.shares(m.src1(), dmsA1, m.srcD(), dmsAd))
	m.requireBallot(t, m.p1, m.b, "YES", m.shares(m.src2(), dmsB2))
	m.requireTallyOf(t, m.p1, 500, 4000, 1000)
	m.requireBallot(t, m.p2, m.a, "YES", m.shares(m.src1(), dmsA1, m.srcD(), dmsAd))
	m.requireTallyOf(t, m.p2, 4000, 0, 0)
	for _, pid := range []uint64{m.p1, m.p2} {
		require.Equal(t, strconv.Itoa(dmsDenominator), m.prop(t, pid).PinnedDenominator)
	}

	vp := m.votingPower(t, m.d.id, m.a.FormattedAddress())
	require.Equal(t, "4000", vp.Current)
	require.Equal(t, "4000", vp.eligible(t, m.p1).String())

	// the lock: the coins stay in x/rewards, queued 24 hour epochs ahead
	require.Equal(t, stkBefore.String(), m.bal(t, m.a.FormattedAddress(), m.stk).String(), "the exited stake is locked, not returned")
	require.Equal(t, strconv.Itoa(dmsB2+dmsC2), m.srStaked(t, m.sr2).String())
	at := m.hourEpoch(t, out.Height) + dmsLockEpochs
	require.Equal(t, []pendingUnlockInfo{{
		Index:   fmt.Sprintf("%d/%s/%s", at, m.sr2, m.a.FormattedAddress()),
		Address: m.a.FormattedAddress(),
		Amount:  strconv.Itoa(dmsA2),
		Denom:   m.stk,
	}}, m.pendingUnlocks(t, m.a.FormattedAddress()), "the stake unlocks %d hour epochs later", dmsLockEpochs)
	m.requireInvariants(t)
}

// 6. C exits sr1, then sr2, and each exit takes exactly its share out of C's
// P1 ballot (from abstain), down to zero. This shows two exits of one voter
// reduce one ballot step by step; the proof that one exit leaves the index
// entries of the other sources is A's P2 entries in step 9. C never voted on
// P2, which stays as it was.
func (m *multiSourceSuite) witnessExits(t *testing.T) {
	require.False(t, m.proposal(t, m.p1).VotingEnded)
	for _, c := range []struct {
		sr, src string
		amount  int
		left    []daoShare
		abstain int64
	}{
		{m.sr1, m.src1(), dmsC1, m.shares(m.src2(), dmsC2), dmsC2},
		{m.sr2, m.src2(), dmsC2, nil, 0},
	} {
		reduced := m.event(t, m.exitSR(t, m.c, c.sr), "EventBallotReduced")
		require.Equal(t, map[string]string{
			"proposal_id": daoU64(m.p1),
			"voter":       m.c.FormattedAddress(),
			"source":      c.src,
			"amount":      strconv.Itoa(c.amount),
		}, pick(reduced.Attributes, "proposal_id", "voter", "source", "amount"))
		m.requireBallot(t, m.p1, m.c, "ABSTAIN", c.left)
		m.requireTallyOf(t, m.p1, 500, 4000, c.abstain)
	}
	// the exits of others leave A's and B's ballots as they were
	m.requireBallot(t, m.p1, m.a, "NO", m.shares(m.src1(), dmsA1, m.srcD(), dmsAd))
	m.requireBallot(t, m.p1, m.b, "YES", m.shares(m.src2(), dmsB2))
	m.requireBallot(t, m.p2, m.a, "YES", m.shares(m.src1(), dmsA1, m.srcD(), dmsAd))
	m.requireTallyOf(t, m.p2, 4000, 0, 0)
	m.requireInvariants(t)
}

// 7. A's same vote on P1 is refused (1125); its revote to yes counts its
// remaining shares, at their current weight, and moves them from no to yes.
// A revote recomputes the ballot from the current stake, so P1's tally from
// here on no longer shows whether the exit reduced it: P2 does.
func (m *multiSourceSuite) revote(t *testing.T) {
	require.False(t, m.proposal(t, m.p1).VotingEnded)
	m.refuse(t, m.a, daoCode(1125), "dao", "vote", daoU64(m.p1), "no")
	require.Equal(t, "4000", m.voteWeight(t, m.a, m.p1, "yes").String())
	m.requireBallot(t, m.p1, m.a, "YES", m.shares(m.src1(), dmsA1, m.srcD(), dmsAd))
	m.requireTallyOf(t, m.p1, 4500, 0, 0)
	m.requireTallyOf(t, m.p2, 4000, 0, 0)
	require.False(t, m.proposal(t, m.p1).VotingEnded, "every step of the case ran within the voting period")
	m.requireInvariants(t)
}

// 8. At the voting ends the decided tallies are the remaining shares, against
// the 0.65 quorum of 7500 (4875):
//   - P2, A's yes only and never revoted, is 4000 yes: REJECTED. Had the exit
//     not reduced A's P2 ballot it would hold 6000 ≥ 4875, all yes, and be
//     EXECUTED: this settle proves the exit.
//   - P1 is 4500 yes, 0 no, 0 abstain: REJECTED. It proves the revote (A's
//     4000 moved from no to yes) and the quorum arithmetic, not A's exit: the
//     revote counts A's current weight either way. Its result also depends on
//     C's exits: with C's 1000 abstain still in it, 5500 ≥ 4875 would meet the
//     quorum and the all-yes decided votes would pass.
func (m *multiSourceSuite) settle(t *testing.T) {
	m.waitVotingEnd(t, m.p2)
	anyone := m.user(t)
	for _, c := range []struct {
		pid           uint64
		yes, no, abst string
	}{
		{m.p1, "4500", "0", "0"},
		{m.p2, "4000", "0", "0"},
	} {
		require.False(t, passes(t, m.prop(t, c.pid)))
		res := m.settleFirst(t, anyone, c.pid, "REJECTED")
		settled := m.event(t, res, "EventProposalSettled")
		require.Equal(t, map[string]string{
			"id":          daoU64(c.pid),
			"yes":         c.yes,
			"no":          c.no,
			"abstain":     c.abst,
			"denominator": strconv.Itoa(dmsDenominator),
		}, pick(settled.Attributes, "id", "yes", "no", "abstain", "denominator"))
	}
	m.requireInvariants(t)
}

// 9. The export (the node stops for good) holds the vote index exactly. A
// settle leaves the entries for the cleanup, which has not run. On P2, where
// A never revoted, A's sr1 and denom reward entries are the ones A's vote
// wrote before the exit, so they prove one exit leaves the entries of the
// other sources; the missing sr2 entry proves the exit removed its own. On
// P1, A's entries were written again by the revote; B's sr2 entry stays after
// A's exit of the same source, and C has none after its two exits.
func (m *multiSourceSuite) exportedVoteIndex(t *testing.T) {
	node := m.bze.Validators[0]
	require.NoError(t, m.bze.StopAllNodes(m.ctx))
	exported, err := node.ExportState(m.ctx, -1)
	require.NoError(t, err)
	var doc struct {
		AppState struct {
			Dao struct {
				VoteIndex []struct {
					Source     string        `json:"source"`
					Address    string        `json:"address"`
					ProposalID helpers.Int64 `json:"proposal_id"`
				} `json:"vote_index"`
			} `json:"dao"`
		} `json:"app_state"`
	}
	require.NoError(t, json.Unmarshal([]byte(exported), &doc))
	var got []string
	for _, e := range doc.AppState.Dao.VoteIndex {
		got = append(got, fmt.Sprintf("%d %s %s", e.ProposalID, e.Source, e.Address))
	}
	entry := func(pid uint64, src string, w ibc.Wallet) string {
		return fmt.Sprintf("%d %s %s", pid, src, w.FormattedAddress())
	}
	require.Contains(t, got, entry(m.p2, m.src1(), m.a), "A's P2 sr1 entry survived the sr2 exit")
	require.Contains(t, got, entry(m.p2, m.srcD(), m.a), "A's P2 denom reward entry survived the sr2 exit")
	require.NotContains(t, got, entry(m.p2, m.src2(), m.a), "A's P2 sr2 entry was removed by the exit")
	require.ElementsMatch(t, []string{
		entry(m.p1, m.src1(), m.a),
		entry(m.p1, m.srcD(), m.a),
		entry(m.p1, m.src2(), m.b),
		entry(m.p2, m.src1(), m.a),
		entry(m.p2, m.srcD(), m.a),
	}, got)
}

// shares builds the ballot shares of source, amount pairs, in the order the
// chain writes them: the electorate's staking rewards, then its denom reward.
func (m *multiSourceSuite) shares(kv ...any) []daoShare {
	var out []daoShare
	for i := 0; i < len(kv); i += 2 {
		out = append(out, daoShare{Source: kv[i].(string), Amount: strconv.Itoa(kv[i+1].(int))})
	}
	return out
}

func sumShares(shares []daoShare) sdkmath.Int {
	sum := sdkmath.ZeroInt()
	for _, sh := range shares {
		sum = sum.Add(parseInt(sh.Amount))
	}
	return sum
}

// requireBallot checks a ballot's option, shares and weight (the sum of the
// shares).
func (m *multiSourceSuite) requireBallot(t *testing.T, pid uint64, voter ibc.Wallet, option string, shares []daoShare) {
	t.Helper()
	b := m.mustBallot(t, pid, voter.FormattedAddress())
	require.Equal(t, option, b.Option, "ballot of %s on %d", voter.FormattedAddress(), pid)
	if len(shares) == 0 {
		require.Empty(t, b.Shares, "ballot of %s on %d", voter.FormattedAddress(), pid)
	} else {
		require.Equal(t, shares, b.Shares, "ballot of %s on %d", voter.FormattedAddress(), pid)
	}
	require.Equal(t, sumShares(shares).String(), b.Weight, "ballot of %s on %d weighs the sum of its shares", voter.FormattedAddress(), pid)
}

// pendingUnlocks returns x/rewards' pending unlocks of addr.
func (m *multiSourceSuite) pendingUnlocks(t *testing.T, addr string) []pendingUnlockInfo {
	t.Helper()
	res, err := helpers.Query[struct {
		List []pendingUnlockInfo `json:"list"`
	}](m.ctx, m.bze, "rewards", "all-pending-unlock-participants")
	require.NoError(t, err)
	var out []pendingUnlockInfo
	for _, e := range res.List {
		if e.Address == addr {
			out = append(out, e)
		}
	}
	return out
}

// hourEpoch is the hour epoch count at height, the one x/rewards locks from.
func (m *multiSourceSuite) hourEpoch(t *testing.T, height int64) int64 {
	t.Helper()
	res, err := helpers.Query[struct {
		CurrentEpoch helpers.Int64 `json:"current_epoch"`
	}](m.ctx, m.bze, "epochs", "identifier", "hour", "--height", strconv.FormatInt(height, 10))
	require.NoError(t, err)
	return int64(res.CurrentEpoch)
}

// pick returns the attributes named by keys.
func pick(attrs map[string]string, keys ...string) map[string]string {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		out[k] = attrs[k]
	}
	return out
}
