package interchaintest_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/interchaintest/v10"
	"github.com/cosmos/interchaintest/v10/chain/cosmos"
	"github.com/cosmos/interchaintest/v10/ibc"
	"github.com/stretchr/testify/require"

	"github.com/bze-alphateam/bze/interchaintest/chain"
	"github.com/bze-alphateam/bze/interchaintest/helpers"
)

const (
	ghrValidators = 3
	ghrSend       = 1_000_000 // ubze the user sends the stranger in every "a tx lands" check

	// ghrPastHalt is how many blocks past a halt height every validator must
	// reach after a restart
	ghrPastHalt = 3
	// ghrRestartTimeout bounds the wait for blocks after a restart
	ghrRestartTimeout = 3 * time.Minute
	// ghrPlanTimeout bounds the wait for the governance halt plan: the
	// voting period plus a margin
	ghrPlanTimeout = 2 * time.Minute
	ghrPoll        = 500 * time.Millisecond

	ghrGovReason = "e2e: governance emergency halt"
)

// TestGuardianHaltChainRestart proves the skip-height path of the chain halt
// runbook on a three-validator network. The guardian's MsgHaltChain replaces a
// release plan and stops every validator at H. All nodes restart on the same
// image and `--unsafe-skip-upgrades H`: the chain produces blocks past H, the
// plan is gone (the release plan too, governance has to schedule it again),
// state is the one before the halt and txs land. A second restart without the
// skip keeps producing blocks. Then a governance proposal halts the chain at
// H2, and the same restart skipping H2 brings it back. The steps build on each
// other: the test stops at the first one that fails. The new-binary restart
// path (a handler named after the plan) is covered by unit tests only.
func TestGuardianHaltChainRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: skipped in short mode")
	}
	ctx := context.Background()

	guardianMnemonic, guardianAddr := newAccount(t, chain.Bech32Prefix)
	net := chain.Start(t, ctx,
		chain.WithValidators(ghrValidators),
		chain.WithSkipUpgradesSlot(),
		chain.WithGenesis(cosmos.NewGenesisKV("app_state.guardian.params.guardian", guardianAddr)),
	)
	s := &guardianHaltRestartSuite{guardianChainHaltSuite: setupGuardianChainHalt(t, ctx, net.Chain, guardianMnemonic, guardianAddr)}
	s.user = interchaintest.GetAndFundTestUsers(t, ctx, "ghr-user", sdkmath.NewInt(gchFunds), net.Chain)[0]
	require.Len(t, s.bze.Validators, ghrValidators)

	for _, step := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"1 baseline: a release plan, a tx and the balances", s.baseline},
		{"2 the guardian halts every validator at H", s.guardianHalts},
		{"3 a restart skipping H resumes the chain", s.restartSkippingH},
		{"4 a restart without the skip keeps producing blocks", s.restartWithoutSkip},
		{"5 governance halts at H2, a restart skipping H2 resumes", s.govHaltAndRestart},
	} {
		if !t.Run(step.name, step.run) {
			t.FailNow()
		}
	}
}

type guardianHaltRestartSuite struct {
	*guardianChainHaltSuite

	user ibc.Wallet
	// halt is the height the guardian's halt stopped the chain at
	halt int64
	// balances are the user's and the stranger's ubze, which no block changes
	// but their own txs
	balances map[string]sdkmath.Int
}

// 1. Governance schedules a release plan far ahead (the halt replaces it),
// the user's send lands, and the balances are recorded.
func (s *guardianHaltRestartSuite) baseline(t *testing.T) {
	s.scheduleRelease(t)
	s.requireSendLands(t, 0)
	s.balances = s.ubzeBalances(t)
}

// 2. The guardian's halt schedules emergency-halt-H at its tx height + 1 and
// all three validators stop at H.
func (s *guardianHaltRestartSuite) guardianHalts(t *testing.T) {
	res := s.haltTx(t, s.guardian)
	require.Zero(t, res.Code, res.RawLog)
	s.halt = res.Height + 1

	s.requireAllHaltedAt(t, s.halt)
	p := s.plan(t)
	require.Equal(t, haltPlanName(s.halt), p.Plan.Name, "the halt replaced the release plan")
	require.Equal(t, s.halt, int64(p.Plan.Height))
}

// 3. Every node restarts the same image with `--unsafe-skip-upgrades H`.
// x/upgrade clears the plan at H instead of stopping: every validator goes
// past H, no plan is left (the release plan the halt replaced is gone too),
// the halt plan is not recorded as applied, the balances are the ones before
// the halt and a new tx lands.
func (s *guardianHaltRestartSuite) restartSkippingH(t *testing.T) {
	require.NoError(t, chain.RestartSkippingUpgrades(s.ctx, s.bze, s.halt))
	s.requireAllAtLeast(t, s.halt+ghrPastHalt)
	s.requireResumed(t, s.halt)
}

// 4. The runbook removes the flag on the next restart: started without it,
// every validator keeps producing blocks.
func (s *guardianHaltRestartSuite) restartWithoutSkip(t *testing.T) {
	height, err := s.bze.Height(s.ctx)
	require.NoError(t, err)
	require.NoError(t, chain.RestartSkippingUpgrades(s.ctx, s.bze))
	s.requireAllAtLeast(t, height+ghrPastHalt)
	require.Nil(t, s.currentPlan(t).Plan, "still no plan")
	s.requireSendLands(t, height)
	s.balances = s.ubzeBalances(t)
}

// 5. A proposal carrying MsgHaltChain signed by the gov authority passes. Its
// execution at height P schedules emergency-halt-H2 at H2 = P + 1 and every
// validator stops there, so the test waits for the plan and the halt, never
// for the proposal status. A restart skipping H2 resumes the chain as in
// step 3, after which the proposal reads PASSED and the halt event of block
// P names the gov authority as signer.
func (s *guardianHaltRestartSuite) govHaltAndRestart(t *testing.T) {
	// the guardian proposes: its deposit and fee leave the checked balances alone
	id, err := helpers.SubmitAndVoteProposal(s.ctx, s.bze, s.guardian, nil, helpers.Proposal{
		Messages: []any{map[string]any{
			"@type":  "/bze.guardian.v1.MsgHaltChain",
			"signer": s.gov,
			"reason": ghrGovReason,
		}},
		Title:   "Emergency halt",
		Summary: "e2e: governance halts the chain",
	})
	require.NoError(t, err)

	h2 := s.waitForHaltPlan(t)
	require.Greater(t, h2, s.halt)
	s.requireAllHaltedAt(t, h2)

	require.NoError(t, chain.RestartSkippingUpgrades(s.ctx, s.bze, h2))
	s.requireAllAtLeast(t, h2+ghrPastHalt)
	s.requireResumed(t, h2)

	status, err := helpers.Query[struct {
		Proposal struct {
			Status string `json:"status"`
		} `json:"proposal"`
	}](s.ctx, s.bze, "gov", "proposal", strconv.FormatUint(id, 10))
	require.NoError(t, err)
	require.Equal(t, "PROPOSAL_STATUS_PASSED", status.Proposal.Status)

	events, err := helpers.BlockEvents(s.ctx, s.bze, h2-1, gchEventType)
	require.NoError(t, err)
	require.Len(t, events, 1, "the proposal ran at H2 - 1 = %d", h2-1)
	got := map[string]string{}
	for _, k := range []string{"signer", "name", "height", "reason"} {
		got[k] = helpers.Unquote(events[0].Attributes[k])
	}
	require.Equal(t, map[string]string{
		"signer": s.gov,
		"name":   haltPlanName(h2),
		"height": strconv.FormatInt(h2, 10),
		"reason": ghrGovReason,
	}, got)
}

// ---------------------------------------------------------------------------
// assertions and queries

func haltPlanName(height int64) string {
	return "emergency-halt-" + strconv.FormatInt(height, 10)
}

// requireResumed checks a chain restarted past the halt height: no plan, the
// halt plan not applied, the balances unchanged and a new tx lands after it.
func (s *guardianHaltRestartSuite) requireResumed(t *testing.T, halt int64) {
	t.Helper()
	require.Nil(t, s.currentPlan(t).Plan, "the skipped halt plan is cleared, and the release plan it replaced stays gone")

	applied, err := helpers.Query[struct {
		Height helpers.Int64 `json:"height"`
	}](s.ctx, s.bze, "upgrade", "applied", haltPlanName(halt))
	require.NoError(t, err)
	require.Zero(t, int64(applied.Height), "a skipped plan is not applied")

	require.Equal(t, s.balances, s.ubzeBalances(t), "state is the one before the halt")
	s.requireSendLands(t, halt)
	s.balances = s.ubzeBalances(t)
}

// requireSendLands sends ghrSend ubze from the user to the stranger and
// requires it included after height after.
func (s *guardianHaltRestartSuite) requireSendLands(t *testing.T, after int64) {
	t.Helper()
	before := s.ubzeBalances(t)
	res, err := helpers.ExecTxWith(s.ctx, s.bze, s.user, []helpers.TxOption{helpers.WithGas(gchGas)},
		"bank", "send", s.user.FormattedAddress(), s.stranger.FormattedAddress(), coinStr(ghrSend, chain.Denom))
	require.NoError(t, err)
	require.Zero(t, res.Code, res.RawLog)
	require.Greater(t, res.Height, after, "the tx is in a block after %d", after)

	fee, err := helpers.TxFee(res, chain.Denom)
	require.NoError(t, err)
	user, stranger := s.user.FormattedAddress(), s.stranger.FormattedAddress()
	require.Equal(t, map[string]sdkmath.Int{
		user:     before[user].SubRaw(ghrSend).Sub(fee),
		stranger: before[stranger].AddRaw(ghrSend),
	}, s.ubzeBalances(t))
}

func (s *guardianHaltRestartSuite) ubzeBalances(t *testing.T) map[string]sdkmath.Int {
	t.Helper()
	out := map[string]sdkmath.Int{}
	for _, addr := range []string{s.user.FormattedAddress(), s.stranger.FormattedAddress()} {
		b, err := helpers.Balance(s.ctx, s.bze, addr, chain.Denom)
		require.NoError(t, err)
		out[addr] = b
	}
	return out
}

// currentPlan is `q upgrade plan`, with a nil Plan when none is scheduled.
func (s *guardianHaltRestartSuite) currentPlan(t *testing.T) gchPlan {
	t.Helper()
	p, err := helpers.Query[gchPlan](s.ctx, s.bze, "upgrade", "plan")
	require.NoError(t, err)
	return p
}

// waitForHaltPlan polls the upgrade plan until an emergency halt plan shows
// up and returns its height. The plan stays readable once the chain stopped:
// the last state holds it.
func (s *guardianHaltRestartSuite) waitForHaltPlan(t *testing.T) int64 {
	t.Helper()
	deadline := time.Now().Add(ghrPlanTimeout)
	for time.Now().Before(deadline) {
		p, err := helpers.Query[gchPlan](s.ctx, s.bze, "upgrade", "plan")
		if err == nil && p.Plan != nil {
			require.True(t, strings.HasPrefix(p.Plan.Name, "emergency-halt-"), "plan %q", p.Plan.Name)
			h := int64(p.Plan.Height)
			require.Equal(t, haltPlanName(h), p.Plan.Name)
			require.Equal(t, "emergency halt", p.Plan.Info)
			return h
		}
		time.Sleep(ghrPoll)
	}
	t.Fatalf("no halt plan within %s", ghrPlanTimeout)
	return 0
}

// requireAllHaltedAt waits until every validator's block store reaches h,
// then requires all of them still at h after gchHaltSettle.
func (s *guardianHaltRestartSuite) requireAllHaltedAt(t *testing.T, h int64) {
	t.Helper()
	heights := s.requireAllAtLeast(t, h)
	for name, got := range heights {
		require.Equal(t, h, got, "%s went past the halt height", name)
	}
	time.Sleep(gchHaltSettle)
	for name, got := range s.validatorHeights(t) {
		require.Equal(t, h, got, "%s did not stop at %d", name, h)
	}
	t.Logf("all %d validators halted at %d", len(heights), h)
}

// requireAllAtLeast waits until every validator's latest height is at least
// h and returns the heights.
func (s *guardianHaltRestartSuite) requireAllAtLeast(t *testing.T, h int64) map[string]int64 {
	t.Helper()
	deadline := time.Now().Add(ghrRestartTimeout)
	var heights map[string]int64
	for {
		var err error
		heights, err = s.validatorHeightsErr()
		if err == nil && allAtLeast(heights, h) {
			return heights
		}
		if time.Now().After(deadline) {
			t.Fatalf("validators did not reach %d within %s: %v (last error %v)", h, ghrRestartTimeout, heights, err)
		}
		time.Sleep(ghrPoll)
	}
}

func allAtLeast(heights map[string]int64, h int64) bool {
	for _, got := range heights {
		if got < h {
			return false
		}
	}
	return true
}

func (s *guardianHaltRestartSuite) validatorHeights(t *testing.T) map[string]int64 {
	t.Helper()
	heights, err := s.validatorHeightsErr()
	require.NoError(t, err)
	return heights
}

// validatorHeightsErr reads each validator's latest height from its own RPC.
func (s *guardianHaltRestartSuite) validatorHeightsErr() (map[string]int64, error) {
	heights := make(map[string]int64, len(s.bze.Validators))
	for _, v := range s.bze.Validators {
		h, err := v.Height(s.ctx)
		if err != nil {
			return heights, fmt.Errorf("%s: %w", v.Name(), err)
		}
		heights[v.Name()] = h
	}
	return heights, nil
}
