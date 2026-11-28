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
// all three sources, B only in sr2, C (the witness of the vote index) in
// sr1 and sr2.
const (
	dmsA1, dmsA2, dmsAd = 1_000, 2_000, 3_000 // A in sr1, sr2 and dr/stk
	dmsB2               = 500                 // B in sr2
	dmsC1, dmsC2        = 300, 700            // C in sr1 and sr2

	// every stake of the three sources: the pinned denominator
	dmsDenominator = dmsA1 + dmsA2 + dmsAd + dmsB2 + dmsC1 + dmsC2 // 7500

	// a quorum the final tally misses only because A's exited share is out
	// of it: 0.65 × 7500 = 4875 > 4500 = A's 4000 + B's 500, while with the
	// exited 2000 still counted it would be 6500 and the proposal would pass
	dmsQuorum = "0.65"
	// long enough for the votes, three exits and a revote, all in voting
	dmsVoting = "120s"

	// the hour epochs of a one-day lock in x/rewards
	dmsLockEpochs = daoSrLock * 24
)

// TestDaoMultiSourceVoter drives a stake DAO whose electorate holds two
// staking rewards and a denom reward through the real binary. A, staked in
// all three, casts one ballot with one share per source; B, staked in one,
// adds its single share. A's exit of one source mid-vote takes out only that
// share (EventBallotReduced), the stake follows the reward's lock, and the
// remaining shares and their vote-index entries stay: C, a witness staked in
// two sources, exits one and then the other, and the second exit still finds
// its share. A's revote moves the remaining weight to the other option and
// the settle decides on the remaining shares. The invariants I2 and I3 (tally
// = sum of ballots, ballot = sum of shares) and I1, I5, I7 run after each
// step, and an export at the end shows the vote index exactly. The state
// carries over between the subtests, which run in order.
func TestDaoMultiSourceVoter(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: skipped in short mode")
	}
	ctx := context.Background()
	net := chain.Start(t, ctx, chain.WithGenesis(daoGenesis()...))
	s := setupDao(t, ctx, net)
	m := &multiSourceSuite{daoSuite: s}

	t.Run("1 a stake DAO on two staking rewards and a denom reward", m.createDao)
	t.Run("2 join records and eligibility before the submit", m.eligibleAtSubmit)
	t.Run("3 the pinned denominator", m.pinnedDenominator)
	t.Run("4 one ballot with one share per source", m.votes)
	t.Run("5 an exit takes out only its source's share", m.partialExit)
	t.Run("5 the other vote-index entries stay", m.witnessExits)
	t.Run("6 a revote moves the remaining weight", m.revote)
	t.Run("7 the settle decides on the remaining shares", m.settle)
	t.Run("8 the exported vote index", m.exportedVoteIndex)
}

type multiSourceSuite struct {
	*daoSuite
	a, b, c  ibc.Wallet
	sr1, sr2 string
	d        daoRef
	pid      uint64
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
// block, so all of A's stake and B's counts on the proposal (D3).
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

	m.pid = m.submit(t, m.a, m.d, "multi-source", nil)
	p := m.prop(t, m.pid)
	require.Greater(t, int64(p.SubmitHeight), aJoin.Height, "A's denom reward join is before the submit block")
	require.Greater(t, int64(p.SubmitHeight), bJoin.Height, "B's join is before the submit block")
	require.NotNil(t, p.PinnedElectorate)
	require.Equal(t, *m.dao(t, m.d.id).Electorate, *p.PinnedElectorate)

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
		require.Equal(t, sumShares(c.shares).String(), vp.eligible(t, m.pid).String())
		require.Len(t, vp.Proposals, 1)
		require.Equal(t, c.shares, vp.Proposals[0].Shares, "one eligible share per source of %s", c.w.FormattedAddress())
	}
	m.requireInvariants(t)
}

// 3. The denominator is the stake of the three sources at submit (the DAO
// has none), and the event and the stored proposal agree on it.
func (m *multiSourceSuite) pinnedDenominator(t *testing.T) {
	p := m.prop(t, m.pid)
	require.Equal(t, strconv.Itoa(dmsDenominator), p.PinnedDenominator)
	sum := m.srStaked(t, m.sr1).Add(m.srStaked(t, m.sr2)).Add(m.drStaked(t, m.stk))
	require.Equal(t, sum.String(), p.PinnedDenominator, "the denominator is the sum of the sources' stakes")
	require.Equal(t, strconv.Itoa(dmsA1+dmsC1), m.srStaked(t, m.sr1).String())
	require.Equal(t, strconv.Itoa(dmsA2+dmsB2+dmsC2), m.srStaked(t, m.sr2).String())
	require.Equal(t, strconv.Itoa(dmsAd), m.drStaked(t, m.stk).String())
}

// 4. A votes no with one share per source; B's yes adds only its sr2 share;
// C abstains with its two shares.
func (m *multiSourceSuite) votes(t *testing.T) {
	require.Equal(t, "6000", m.voteWeight(t, m.a, m.pid, "no").String())
	m.requireBallot(t, m.a, "NO", m.shares(m.src1(), dmsA1, m.src2(), dmsA2, m.srcD(), dmsAd))
	m.requireTallyOf(t, m.pid, 0, 6000, 0)

	require.Equal(t, "500", m.voteWeight(t, m.b, m.pid, "yes").String())
	m.requireBallot(t, m.b, "YES", m.shares(m.src2(), dmsB2))
	m.requireTallyOf(t, m.pid, 500, 6000, 0)

	require.Equal(t, "1000", m.voteWeight(t, m.c, m.pid, "abstain").String())
	m.requireBallot(t, m.c, "ABSTAIN", m.shares(m.src1(), dmsC1, m.src2(), dmsC2))
	m.requireTallyOf(t, m.pid, 500, 6000, 1000)
	m.requireInvariants(t)
}

// 5. A exits sr2 mid-vote: one EventBallotReduced for that source and share,
// the tally drops by exactly it, A's other shares and B's sr2 share stay,
// and the denominator does not move. The stake is not returned: it waits a
// one-day lock (24 hour epochs) in x/rewards' pending unlocks.
func (m *multiSourceSuite) partialExit(t *testing.T) {
	require.False(t, m.proposal(t, m.pid).VotingEnded, "the exit is within the voting period")
	stkBefore := m.bal(t, m.a.FormattedAddress(), m.stk)
	out := m.exitSR(t, m.a, m.sr2)

	reduced := m.event(t, out, "EventBallotReduced")
	require.Equal(t, map[string]string{
		"proposal_id": daoU64(m.pid),
		"voter":       m.a.FormattedAddress(),
		"source":      m.src2(),
		"amount":      strconv.Itoa(dmsA2),
	}, pick(reduced.Attributes, "proposal_id", "voter", "source", "amount"))
	m.requireBallot(t, m.a, "NO", m.shares(m.src1(), dmsA1, m.srcD(), dmsAd))
	m.requireBallot(t, m.b, "YES", m.shares(m.src2(), dmsB2))
	m.requireTallyOf(t, m.pid, 500, 4000, 1000)
	require.Equal(t, strconv.Itoa(dmsDenominator), m.prop(t, m.pid).PinnedDenominator)

	vp := m.votingPower(t, m.d.id, m.a.FormattedAddress())
	require.Equal(t, "4000", vp.Current)
	require.Equal(t, "4000", vp.eligible(t, m.pid).String())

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

// 5 (vote index). An exit finds the ballots it reduces only through the vote
// index, so the witness C proves that one exit leaves the index entries of
// the other sources: C exits sr1, then sr2, and the second exit still
// reduces its ballot. Each exit takes out exactly its share, from abstain.
func (m *multiSourceSuite) witnessExits(t *testing.T) {
	require.False(t, m.proposal(t, m.pid).VotingEnded)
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
			"proposal_id": daoU64(m.pid),
			"voter":       m.c.FormattedAddress(),
			"source":      c.src,
			"amount":      strconv.Itoa(c.amount),
		}, pick(reduced.Attributes, "proposal_id", "voter", "source", "amount"))
		m.requireBallot(t, m.c, "ABSTAIN", c.left)
		m.requireTallyOf(t, m.pid, 500, 4000, c.abstain)
	}
	// the exits of others leave A's and B's ballots as they were
	m.requireBallot(t, m.a, "NO", m.shares(m.src1(), dmsA1, m.srcD(), dmsAd))
	m.requireBallot(t, m.b, "YES", m.shares(m.src2(), dmsB2))
	m.requireInvariants(t)
}

// 6. A's same vote is refused (1125); its revote to yes counts its remaining
// shares, at their current weight, and moves them from no to yes.
func (m *multiSourceSuite) revote(t *testing.T) {
	require.False(t, m.proposal(t, m.pid).VotingEnded)
	m.refuse(t, m.a, daoCode(1125), "dao", "vote", daoU64(m.pid), "no")
	require.Equal(t, "4000", m.voteWeight(t, m.a, m.pid, "yes").String())
	m.requireBallot(t, m.a, "YES", m.shares(m.src1(), dmsA1, m.srcD(), dmsAd))
	m.requireTallyOf(t, m.pid, 4500, 0, 0)
	require.False(t, m.proposal(t, m.pid).VotingEnded, "every step of the case ran within the voting period")
	m.requireInvariants(t)
}

// 7. At the voting end the decided tally is the remaining shares: yes 4500
// of 7500 misses the 0.65 quorum (4875), so the proposal is REJECTED although
// it is all yes. With A's exited share still in it, it would have passed.
func (m *multiSourceSuite) settle(t *testing.T) {
	m.waitVotingEnd(t, m.pid)
	p := m.prop(t, m.pid)
	require.False(t, passes(t, p))
	res := m.settleFirst(t, m.anyone(t), m.pid, "REJECTED")
	settled := m.event(t, res, "EventProposalSettled")
	require.Equal(t, map[string]string{
		"id":          daoU64(m.pid),
		"yes":         "4500",
		"no":          "0",
		"abstain":     "0",
		"denominator": strconv.Itoa(dmsDenominator),
	}, pick(settled.Attributes, "id", "yes", "no", "abstain", "denominator"))
	m.requireTallyOf(t, m.pid, 4500, 0, 0)
	m.requireInvariants(t)
}

// 8. The export (the node stops for good) holds the vote index exactly: A's
// sr1 and denom reward entries, B's sr2 entry, none of A's sr2 and none of
// C. A settle leaves the entries for the cleanup, which has not run.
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
	pid := daoU64(m.pid)
	require.ElementsMatch(t, []string{
		pid + " " + m.src1() + " " + m.a.FormattedAddress(),
		pid + " " + m.srcD() + " " + m.a.FormattedAddress(),
		pid + " " + m.src2() + " " + m.b.FormattedAddress(),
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
func (m *multiSourceSuite) requireBallot(t *testing.T, voter ibc.Wallet, option string, shares []daoShare) {
	t.Helper()
	b := m.mustBallot(t, m.pid, voter.FormattedAddress())
	require.Equal(t, option, b.Option, "ballot of %s", voter.FormattedAddress())
	if len(shares) == 0 {
		require.Empty(t, b.Shares, "ballot of %s", voter.FormattedAddress())
	} else {
		require.Equal(t, shares, b.Shares, "ballot of %s", voter.FormattedAddress())
	}
	require.Equal(t, sumShares(shares).String(), b.Weight, "ballot of %s weighs the sum of its shares", voter.FormattedAddress())
}

func (m *multiSourceSuite) anyone(t *testing.T) ibc.Wallet {
	t.Helper()
	return m.user(t)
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
