package interchaintest_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/interchaintest/v10"
	"github.com/cosmos/interchaintest/v10/ibc"
	"github.com/cosmos/interchaintest/v10/testutil"
	"github.com/stretchr/testify/require"

	"github.com/bze-alphateam/bze/interchaintest/chain"
	"github.com/bze-alphateam/bze/interchaintest/helpers"
)

const (
	upGdnFunds     = 10_000_000_000 // ubze for the test guardian's tx fees
	upGdnGas       = 500_000        // fixed gas limit of every tx whose refusal is asserted
	upGdnSend      = 1_000          // ubze sent over the closed channel, far below the quota
	upGdnMultiSend = 1_000          // ubze carol sends alice with MsgMultiSend
	upGdnBankSend  = 1_000          // ubze carol sends alice with MsgSend

	// the tightened ubze quota on the handler's channel: below the handler's 2% / 2%
	upGdnTightSend = 1
	upGdnTightRecv = 1

	upGdnMultiSendURL = "/cosmos.bank.v1beta1.MsgMultiSend"
	upGdnCircuit      = "tx type not allowed" // x/circuit's ante refusal of a disabled message at CheckTx
)

// v830GuardianSwitches runs the guardian's switches once on the upgraded
// chain, where x/guardian, the rate limits and the x/circuit wiring come from
// the v8.3.0 store upgrade and handler on top of v8.2.0 state, not from a
// fresh genesis. The handler sets the mainnet guardian, whose key the suite
// does not hold, so governance first makes a test wallet the guardian. Each
// switch is then checked by its effect: the handler-created ubze rate limit
// on the channel opened before the upgrade, a channel close, a disabled
// message type and the automation pause (undone by governance). It runs last:
// the channel stays closed and MsgMultiSend disabled. The steps build on each
// other and stop at the first failure.
func (s *upgradeSuite) v830GuardianSwitches(t *testing.T) {
	require.NotNil(t, s.ibc, "the v8.3.0 run is linked to simd")
	g := &upGuardianSuite{upgradeSuite: s, channel: s.ibc.main}
	for _, step := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"1 governance makes a test wallet the guardian", g.govSetsGuardian},
		{"2 the guardian tightens the handler's rate limit, a raise is refused", g.tightenRateLimit},
		{"3 the guardian closes the channel, an outbound transfer is refused", g.closeChannel},
		{"4 the guardian disables MsgMultiSend, MsgSend still lands", g.disableMessage},
		{"5 the guardian pauses the automation, governance resumes it", g.pauseAndResume},
	} {
		if !t.Run(step.name, step.run) {
			t.FailNow()
		}
	}
}

type upGuardianSuite struct {
	*upgradeSuite

	guardian ibc.Wallet
	// channel is the transfer channel opened on v8.2.0, rate-limited by the handler
	channel ibcChannel
}

// 1. A governance MsgUpdateParams replaces the mainnet guardian with a test
// wallet.
func (g *upGuardianSuite) govSetsGuardian(t *testing.T) {
	g.guardian = interchaintest.GetAndFundTestUsers(t, g.ctx, "up-guardian", sdkmath.NewInt(upGdnFunds), g.bze)[0]
	require.NoError(t, testutil.WaitForBlocks(g.ctx, 2, g.bze))

	before, err := helpers.QueryGuardian(g.ctx, g.bze)
	require.NoError(t, err)
	require.Equal(t, upV830Guardian, before, "the handler's guardian")

	_, err = helpers.SubmitAndPassProposalWith(g.ctx, g.bze, g.admin, g.txOpts(), helpers.Proposal{
		Messages: []any{map[string]any{
			"@type":     "/bze.guardian.v1.MsgUpdateParams",
			"authority": g.gov,
			"params":    map[string]any{"guardian": g.guardian.FormattedAddress()},
		}},
		Title:   "Set the guardian",
		Summary: "e2e: a test wallet becomes the guardian",
	})
	require.NoError(t, err)

	after, err := helpers.QueryGuardian(g.ctx, g.bze)
	require.NoError(t, err)
	require.Equal(t, g.guardian.FormattedAddress(), after)
}

// 2. The guardian lowers the ubze quota the handler added (2% / 2%) to
// 1% / 1%: window and flow kept. Raising the send percent back is refused and
// the quota stays.
func (g *upGuardianSuite) tightenRateLimit(t *testing.T) {
	before, err := helpers.QueryRateLimit(g.ctx, g.bze, g.channel.bze, chain.Denom)
	require.NoError(t, err)
	require.True(t, sdkmath.NewInt(upGdnTightSend).LT(before.Quota.MaxPercentSend), "the handler's send quota %s is above the tightened one", before.Quota.MaxPercentSend)
	require.True(t, sdkmath.NewInt(upGdnTightRecv).LT(before.Quota.MaxPercentRecv), "the handler's recv quota %s is above the tightened one", before.Quota.MaxPercentRecv)

	res := g.tx(t, g.guardian, "guardian", "tighten-rate-limit", chain.Denom, g.channel.bze, sdkmath.NewInt(upGdnTightSend).String(), sdkmath.NewInt(upGdnTightRecv).String())
	require.Zero(t, res.Code, res.RawLog)
	tightened, err := helpers.QueryRateLimit(g.ctx, g.bze, g.channel.bze, chain.Denom)
	require.NoError(t, err)
	require.Equal(t, sdkmath.NewInt(upGdnTightSend), tightened.Quota.MaxPercentSend)
	require.Equal(t, sdkmath.NewInt(upGdnTightRecv), tightened.Quota.MaxPercentRecv)
	require.Equal(t, before.Quota.DurationHours, tightened.Quota.DurationHours, "the window is unchanged")
	require.Equal(t, before.Flow.Inflow, tightened.Flow.Inflow, "the flow is kept")
	require.Equal(t, before.Flow.Outflow, tightened.Flow.Outflow, "the flow is kept")

	res = g.tx(t, g.guardian, "guardian", "tighten-rate-limit", chain.Denom, g.channel.bze, sdkmath.NewInt(upGdnTightSend+1).String(), sdkmath.NewInt(upGdnTightRecv).String())
	require.Equal(t, "guardian", res.Codespace, res.RawLog)
	require.EqualValues(t, rlGuardianQuotaRaiseCode, res.Code, res.RawLog)
	again, err := helpers.QueryRateLimit(g.ctx, g.bze, g.channel.bze, chain.Denom)
	require.NoError(t, err)
	require.Equal(t, tightened.Quota, again.Quota, "the quota stays tightened")
}

// 3. The guardian closes the channel opened on v8.2.0. A ubze transfer over
// it, far below the tightened quota, fails as a tx on the closed channel: no
// packet, nothing escrowed, only the fee lost.
func (g *upGuardianSuite) closeChannel(t *testing.T) {
	res := g.tx(t, g.guardian, "guardian", "close-channel", g.channel.bze)
	require.Zero(t, res.Code, res.RawLog)
	closed, err := helpers.Query[struct {
		ChannelIds []string `json:"channel_ids"`
	}](g.ctx, g.bze, "guardian", "closed-channels")
	require.NoError(t, err)
	require.Equal(t, []string{g.channel.bze}, closed.ChannelIds)

	sender := g.admin.FormattedAddress()
	ubze := g.balance(t, sender, chain.Denom)
	escrow := g.balance(t, g.channel.bzeEscrow, chain.Denom)
	res, err = helpers.TrySendIbc(g.ctx, g.bze, g.admin, g.channel.bze, g.ibc.simdUser.FormattedAddress(), sdk.NewInt64Coin(chain.Denom, upGdnSend), upGdnGas)
	require.NoError(t, err)
	require.Equal(t, "txfeecollector", res.Codespace, res.RawLog)
	require.EqualValues(t, gcClosedCode, res.Code, res.RawLog)
	require.Contains(t, res.RawLog, gcClosedMsg)
	require.Empty(t, helpers.TxEvents(res, "send_packet"), "no packet was committed")

	fee, err := helpers.FixedGasFee(g.bze, upGdnGas)
	require.NoError(t, err)
	require.Equal(t, ubze.Sub(fee), g.balance(t, sender, chain.Denom), "only the fee was lost")
	require.Equal(t, escrow, g.balance(t, g.channel.bzeEscrow, chain.Denom), "nothing was escrowed")
}

// 4. MsgMultiSend works, the guardian disables it, and the same message is
// then refused by the circuit breaker while carol's MsgSend still lands.
func (g *upGuardianSuite) disableMessage(t *testing.T) {
	carol, alice := g.carol.FormattedAddress(), g.alice.FormattedAddress()
	multiSend := map[string]any{
		"@type":   upGdnMultiSendURL,
		"inputs":  []map[string]any{{"address": carol, "coins": []map[string]string{{"denom": chain.Denom, "amount": sdkmath.NewInt(upGdnMultiSend).String()}}}},
		"outputs": []map[string]any{{"address": alice, "coins": []map[string]string{{"denom": chain.Denom, "amount": sdkmath.NewInt(upGdnMultiSend).String()}}}},
	}

	before := g.balance(t, alice, chain.Denom)
	g.execMsg(t, g.carol, multiSend)
	require.Equal(t, before.AddRaw(upGdnMultiSend), g.balance(t, alice, chain.Denom), "MsgMultiSend works before the breaker")

	res := g.tx(t, g.guardian, "guardian", "disable-messages", upGdnMultiSendURL)
	require.Zero(t, res.Code, res.RawLog)
	disabled, err := helpers.Query[struct {
		DisabledList []string `json:"disabled_list"`
	}](g.ctx, g.bze, "circuit", "disabled-list")
	require.NoError(t, err)
	require.Equal(t, []string{upGdnMultiSendURL}, disabled.DisabledList)

	before = g.balance(t, alice, chain.Denom)
	carolBefore := g.balance(t, carol, chain.Denom)
	res, err = helpers.ExecMsgs(g.ctx, g.bze, g.carol, []helpers.TxOption{helpers.WithGas(upGdnGas)}, multiSend)
	reason, err := helpers.RejectionReason(res, err)
	require.NoError(t, err)
	require.Contains(t, reason, upGdnCircuit)
	require.Zero(t, res.Height, "refused at CheckTx, not included in a block")
	require.Equal(t, before, g.balance(t, alice, chain.Denom), "the disabled MsgMultiSend sent nothing")
	require.Equal(t, carolBefore, g.balance(t, carol, chain.Denom), "carol paid no fee")

	g.exec(t, g.carol, "bank", "send", carol, alice, coinStr(upGdnBankSend, chain.Denom))
	require.Equal(t, before.AddRaw(upGdnBankSend), g.balance(t, alice, chain.Denom), "MsgSend still lands")
}

// 5. The guardian pauses the protocol automation; a governance
// MsgResumeAutomation resumes it.
func (g *upGuardianSuite) pauseAndResume(t *testing.T) {
	require.False(t, g.paused(t), "not paused after the upgrade")
	res := g.tx(t, g.guardian, "guardian", "pause-automation")
	require.Zero(t, res.Code, res.RawLog)
	require.Len(t, helpers.TxEvents(res, "bze.guardian.v1.AutomationPausedEvent"), 1)
	require.True(t, g.paused(t))

	_, err := helpers.SubmitAndPassProposalWith(g.ctx, g.bze, g.admin, g.txOpts(), helpers.Proposal{
		Messages: []any{map[string]any{"@type": "/bze.guardian.v1.MsgResumeAutomation", "authority": g.gov}},
		Title:    "Resume protocol automation",
		Summary:  "e2e: governance resumes the protocol automation",
	})
	require.NoError(t, err)
	require.False(t, g.paused(t))
}

// tx sends a CLI tx with a fixed gas limit, so a refusal is included and
// comes back with its code and codespace.
func (g *upGuardianSuite) tx(t *testing.T, user ibc.Wallet, args ...string) helpers.TxResult {
	t.Helper()
	res, err := helpers.ExecTxWith(g.ctx, g.bze, user, []helpers.TxOption{helpers.WithGas(upGdnGas)}, args...)
	require.NoError(t, err)
	return res
}

func (g *upGuardianSuite) paused(t *testing.T) bool {
	t.Helper()
	res, err := helpers.Query[struct {
		Paused bool `json:"paused"`
	}](g.ctx, g.bze, "guardian", "automation-paused")
	require.NoError(t, err)
	return res.Paused
}
