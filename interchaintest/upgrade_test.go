package interchaintest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/interchaintest/v10"
	"github.com/cosmos/interchaintest/v10/chain/cosmos"
	"github.com/cosmos/interchaintest/v10/ibc"
	"github.com/cosmos/interchaintest/v10/testutil"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"

	"github.com/bze-alphateam/bze/interchaintest/chain"
	"github.com/bze-alphateam/bze/interchaintest/helpers"
)

const (
	upAdminFunds = 1_000_000_000_000 // 1,000,000 BZE: denoms, pools, a market, rewards, proposals
	upUserFunds  = 10_000_000_000    // 10,000 BZE each

	upValidators = 2
	// upTxGas is the fixed gas limit of every tx: --gas auto does not work on
	// v8.1.1 and older (see the README), and exits charge 1,000,000 extra gas.
	upTxGas = 2_000_000

	upMint = 1_000_000_000_000 // usd, abc and hlt minted by admin

	upPoolUsd    = 50_000_000_000
	upPoolBze    = 200_000_000_000
	upPoolAbc    = 40_000_000_000
	upPoolAbcUsd = 10_000_000_000
	upLpUsd      = 100_000_000 // alice's deposit, at the usd/ubze ratio of 1:4
	upLpBze      = 400_000_000

	upUserUsd = 1_000_000_000 // usd sent to alice, bob and carol
	upBobAbc  = 100_000_000

	// bob's resting orders on abc/usd; the pool prices abc at 0.25 usd
	upOrderAmount = 1_000
	upBuyPrice    = "1"
	upSellPrice   = "3"
	upCarolPrice  = "4"

	// the staking reward pays upSrPrize a day; with alice alone at
	// upSrAliceStake every day adds exactly 1 to its accumulator
	upSrPrize      = 1_000_000
	upSrDuration   = 30
	upSrLock       = 1 // day: 24 hour epochs, about 2 minutes
	upSrAliceStake = 1_000_000
	upSrBobStake   = 500_000 // joined and exited before the upgrade: a pending unlock

	// the denom reward pays upDrDaily a day to alice alone
	upDrDaily    = 1_000_000
	upDrDuration = 30
	upDrStake    = 1_000_000

	upPrzMint = upSrPrize*upSrDuration + upDrDaily*upDrDuration
	upStkMint = upSrAliceStake + upDrStake + upSrBobStake

	upBurnerFund = 1_000_000
	upSmokeMint  = 1_000
	upSmokeSwap  = 1_000_000
	upSmokeBurn  = 1_000

	// upHaltDelta is the number of blocks between submitting the upgrade
	// proposal and its plan height: the 20 s voting period plus a margin.
	upHaltDelta = 30
	// upHaltSettle is how long the halted chain must stay at the plan height.
	upHaltSettle = 5 * time.Second
	// upHaltTimeout bounds the wait for the plan height after the proposal passed.
	upHaltTimeout = 2 * time.Minute
	// upRestartTimeout bounds the wait for the candidate's first blocks.
	upRestartTimeout = 2 * time.Minute
)

// TestChainUpgrade runs a software upgrade on a two-validator network: it
// starts on the previous release (E2E_UPGRADE_FROM), seeds state in the custom
// modules, passes a software-upgrade proposal named E2E_UPGRADE_NAME, swaps the
// validators to the candidate image (E2E_UPGRADE_TO) at the plan height and
// asserts that nothing was lost and everything still works. The candidate's
// handler-specific assertions live in upgradeChecks. Steps 1-3 build on each
// other: the suite stops at the first of them that fails.
func TestChainUpgrade(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: skipped in short mode")
	}
	cfg := chain.UpgradeFromEnvironment()
	check, ok := upgradeChecks[cfg.Name]
	require.True(t, ok, "no per-upgrade checks for %q: add an entry to upgradeChecks", cfg.Name)
	t.Logf("upgrade %s: bze:%s -> bze:%s", cfg.Name, cfg.From, cfg.To)

	ctx := context.Background()
	opts := []chain.Option{
		chain.WithImage(cfg.From),
		chain.WithValidators(upValidators),
		// the param only exists from v8.2.0 on; older genesis would not parse
		chain.WithoutGenesis(chain.DenomRewardLockKey),
	}
	var s *upgradeSuite
	if check.ibc {
		mnemonic, _ := newSimdAccount(t)
		inet := chain.StartIbc(t, ctx, nil, opts...)
		s = setupUpgrade(t, ctx, chain.Network{Chain: inet.Bze, Docker: inet.Docker}, cfg, check)
		s.linkSimd(t, inet, mnemonic)
	} else {
		s = setupUpgrade(t, ctx, chain.Start(t, ctx, opts...), cfg, check)
	}

	for _, step := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"1 seed state on the previous release", s.seed},
		{"2 the plan halts the chain at its height", s.proposeAndHalt},
		{"3 the candidate resumes the chain", s.swapAndResume},
	} {
		if !t.Run(step.name, step.run) {
			t.FailNow()
		}
	}
	t.Run("4 state is preserved across the upgrade block", s.statePreserved)
	t.Run("5 "+cfg.Name+" handler checks", s.handlerChecks)
	t.Run("6 the next day tick pays out", s.nextDayTick)
	t.Run("7 one tx per module", s.smoke)
	t.Run("8 the pending unlock is returned", s.unlockReturned)
	if check.onUpgraded != nil {
		t.Run("9 "+cfg.Name+" features on the upgraded chain", func(t *testing.T) { check.onUpgraded(s, t) })
	}
}

// upgradeCheck holds the assertions of one upgrade handler. before runs on
// the previous release before the proposal and returns what after needs;
// after runs on the candidate once the chain resumed.
type upgradeCheck struct {
	before func(s *upgradeSuite, t *testing.T) any
	after  func(s *upgradeSuite, t *testing.T, before any)
	// moves are the balances the handler moves between s.accounts (by name),
	// the only balance changes step 4 accepts besides a block's own
	moves func(s *upgradeSuite, t *testing.T, before any) []upgradeMove
	// removedParams are the tradebin params the candidate no longer has; step
	// 4 compares every other param of the previous release
	removedParams []string
	// renamedParams are the tradebin params the candidate carries under a new
	// name (old name -> new name, same proto field); step 4 expects the value
	// unchanged under the new name, unless setParams has it
	renamedParams map[string]string
	// setParams are the tradebin params (new name -> JSON value) the
	// migration sets whatever the previous release stored
	setParams map[string]string
	// addedOrderFields are the fields the candidate adds to the entries of the
	// order book queries; step 4 compares the entries without them
	addedOrderFields []string
	// ibc links the network to simd over IBC, for a handler that touches IBC
	ibc bool
	// onUpgraded runs last, after every other step: features the release
	// adds, used once on the upgraded state rather than on a fresh genesis
	onUpgraded func(s *upgradeSuite, t *testing.T)
}

// upgradeMove is a coin the handler moves from one account to another.
type upgradeMove struct {
	from, to string
	coin     sdk.Coin
}

// upgradeChecks is keyed by upgrade name. It holds the entry of the handler
// the code builds; a release line replaces the previous release's entry with
// its own, the way app/upgrades keeps only the current handler.
var upgradeChecks = map[string]upgradeCheck{
	// v8.3.0 runs linked to simd to prove IBC across the ibc-go v10 move
	"v8.3.0": {
		before: (*upgradeSuite).v830Before, after: (*upgradeSuite).v830After, moves: (*upgradeSuite).v830Moves, ibc: true,
		removedParams: []string{"orderBookQueueMessageScanExtraGas"},
		renamedParams: map[string]string{
			"orderBookPerBlockMessages": "maxFillsPerOrder",
			"orderBookExtraGasWindow":   "priceLevelOwnersWindow",
			"orderBookQueueExtraGas":    "priceLevelExtraGas",
		},
		setParams:        map[string]string{"priceLevelOwnersWindow": `"500"`},
		addedOrderFields: []string{"owners"},
		onUpgraded:       (*upgradeSuite).v830GuardianSwitches,
	},
}

// upgradeFeatures are the features of the previous release the seed uses.
type upgradeFeatures struct {
	denomRewards, haltedDenoms, branding bool
}

type upgradeSuite struct {
	ctx    context.Context
	bze    *cosmos.CosmosChain
	docker *client.Client
	cfg    chain.Upgrade
	check  upgradeCheck

	admin, alice, bob, carol ibc.Wallet
	gov                      string
	// accounts are the addresses whose balances must survive the upgrade
	accounts map[string]string

	usd, abc, stk, prz, hlt  string
	usdPool, abcPool, market string

	features upgradeFeatures
	srID     string
	// unlockAt is the hour epoch bob's exited stake unlocks at
	unlockAt       int64
	buyID, sellID  string
	drActive       bool
	plan           int64
	fromVer, toVer string
	handlerBefore  any
	before, after  upgradeSnapshot
	// blackHoleAddr and burnerAddr are the burner modules' accounts
	blackHoleAddr, burnerAddr string
	// ibc is the simd link of a run with upgradeCheck.ibc, nil otherwise; it
	// reuses the IBC suite's transfer helpers
	ibc *ibcSuite
}

// linkSimd prepares the IBC side of a run linked to simd: a funded simd user,
// transfers to and from admin over the channel StartIbc opened.
func (s *upgradeSuite) linkSimd(t *testing.T, net chain.IbcNetwork, simdMnemonic string) {
	simdUser, err := interchaintest.GetAndFundTestUserWithMnemonic(s.ctx, "up-simd", simdMnemonic, sdkmath.NewInt(ibcSimdFunds), net.Simd)
	require.NoError(t, err)
	require.NoError(t, testutil.WaitForBlocks(s.ctx, 2, net.Simd))
	s.ibc = &ibcSuite{ctx: s.ctx, net: net, bze: net.Bze, simd: net.Simd, admin: s.admin, bzeUser: s.admin, simdUser: simdUser, gov: s.gov}
	s.ibc.main = s.ibc.newChannel(t, net.BzeChannel, net.SimdChannel)
}

func setupUpgrade(t *testing.T, ctx context.Context, net chain.Network, cfg chain.Upgrade, check upgradeCheck) *upgradeSuite {
	bze := net.Chain
	s := &upgradeSuite{ctx: ctx, bze: bze, docker: net.Docker, cfg: cfg, check: check}

	s.admin = interchaintest.GetAndFundTestUsers(t, ctx, "up-admin", sdkmath.NewInt(upAdminFunds), bze)[0]
	users := interchaintest.GetAndFundTestUsers(t, ctx, "up", sdkmath.NewInt(upUserFunds), bze, bze, bze)
	s.alice, s.bob, s.carol = users[0], users[1], users[2]
	require.NoError(t, testutil.WaitForBlocks(ctx, 2, bze))

	var err error
	s.gov, err = helpers.GovAuthority(ctx, bze)
	require.NoError(t, err)
	s.accounts = map[string]string{
		"admin": s.admin.FormattedAddress(),
		"alice": s.alice.FormattedAddress(),
		"bob":   s.bob.FormattedAddress(),
		"carol": s.carol.FormattedAddress(),
	}
	for _, module := range []string{"rewards", "tradebin", "burner", "burner_black_hole"} {
		s.accounts[module+" module"], err = helpers.ModuleAddress(ctx, bze, module)
		require.NoError(t, err)
	}
	s.blackHoleAddr, s.burnerAddr = s.accounts["burner_black_hole module"], s.accounts["burner module"]

	factory := "factory/" + s.admin.FormattedAddress() + "/"
	s.usd, s.abc, s.stk, s.prz, s.hlt = factory+"usd", factory+"abc", factory+"stk", factory+"prz", factory+"hlt"
	// pool ids order the denoms alphabetically: "factory/…" sorts before "ubze"
	s.usdPool = s.usd + "_" + chain.Denom
	s.abcPool = s.abc + "_" + s.usd
	s.market = s.abc + "/" + s.usd

	s.features = upgradeFeatures{
		denomRewards: s.hasParam(t, "rewards", "createDenomRewardFee", "create_denom_reward_fee"),
		haltedDenoms: s.supported(t, "tradebin", "halted-denoms"),
		branding:     s.supported(t, "tokenfactory", "all-denom-branding"),
	}
	s.fromVer = s.appVersion(t)
	t.Logf("previous release %s (bze:%s), features %+v", s.fromVer, cfg.From, s.features)
	return s
}

// 1. Seed what the previous release supports: factory denoms with metadata
// (and branding), two pools with LP holders, a market with resting orders, a
// staking reward with pending rewards and a pending unlock, a denom reward, a
// halted denom and a burner balance.
func (s *upgradeSuite) seed(t *testing.T) {
	subs := []string{"usd", "abc", "stk", "prz"}
	if s.features.haltedDenoms {
		subs = append(subs, "hlt")
	}
	mint := map[string]int64{s.stk: upStkMint, s.prz: upPrzMint}
	for _, sub := range subs {
		denom := "factory/" + s.admin.FormattedAddress() + "/" + sub
		amount, ok := mint[denom]
		if !ok {
			amount = upMint
		}
		s.exec(t, s.admin, "tokenfactory", "create-denom", sub)
		s.exec(t, s.admin, "tokenfactory", "mint", coinStr(amount, denom))
	}
	s.execMsg(t, s.admin, map[string]any{
		"@type":   "/bze.tokenfactory.MsgSetDenomMetadata",
		"creator": s.admin.FormattedAddress(),
		"metadata": map[string]any{
			"description": "USD for the upgrade suite",
			"denom_units": []map[string]any{{"denom": s.usd, "exponent": 0}, {"denom": "USD", "exponent": 6}},
			"base":        s.usd,
			"display":     "USD",
			"name":        "USD",
			"symbol":      "USD",
		},
	})
	if s.features.branding {
		s.execMsg(t, s.admin, map[string]any{
			"@type": "/bze.tokenfactory.MsgSetDenomBranding", "creator": s.admin.FormattedAddress(), "denom": s.usd, "branding": tfBranding("inter"),
		})
	}

	admin := s.admin.FormattedAddress()
	for _, send := range []struct {
		to   ibc.Wallet
		coin string
	}{
		{s.alice, coinStr(upUserUsd, s.usd)},
		{s.alice, coinStr(upSrAliceStake+upDrStake, s.stk)},
		{s.bob, coinStr(upUserUsd, s.usd)},
		{s.bob, coinStr(upBobAbc, s.abc)},
		{s.bob, coinStr(upSrBobStake, s.stk)},
		{s.carol, coinStr(upUserUsd, s.usd)},
	} {
		s.exec(t, s.admin, "bank", "send", admin, send.to.FormattedAddress(), send.coin)
	}

	// AMM: two pools, alice holds LP shares of usd/ubze
	for _, p := range []struct {
		base, quote         string
		initBase, initQuote int64
	}{
		{s.usd, chain.Denom, upPoolUsd, upPoolBze},
		{s.abc, s.usd, upPoolAbc, upPoolAbcUsd},
	} {
		s.exec(t, s.admin, "tradebin", "create-liquidity-pool", p.base, p.quote, ammPoolFee, ammFeeDest, "false",
			sdkmath.NewInt(p.initBase).String(), sdkmath.NewInt(p.initQuote).String())
	}
	s.exec(t, s.alice, "tradebin", "add-liquidity", s.usdPool, sdkmath.NewInt(upLpUsd).String(), sdkmath.NewInt(upLpBze).String(), "1")
	require.True(t, s.balance(t, s.alice.FormattedAddress(), s.pool(t, 0, s.usdPool).LpDenom).IsPositive(), "alice holds usd/ubze LP")

	// order book: bob rests a buy below and a sell above the pool price
	s.exec(t, s.admin, "tradebin", "create-market", s.abc, s.usd)
	s.exec(t, s.bob, "tradebin", "create-order", "buy", strconv.Itoa(upOrderAmount), upBuyPrice, s.market)
	s.exec(t, s.bob, "tradebin", "create-order", "sell", strconv.Itoa(upOrderAmount), upSellPrice, s.market)
	for _, o := range s.userOrders(t, 0, s.bob) {
		switch o.OrderType {
		case "buy":
			s.buyID = o.ID
		case "sell":
			s.sellID = o.ID
		}
	}
	require.NotEmpty(t, s.buyID, "bob's buy order rests")
	require.NotEmpty(t, s.sellID, "bob's sell order rests")

	// staking reward: alice and bob stake
	s.exec(t, s.admin, "rewards", "create-staking-reward",
		strconv.Itoa(upSrPrize), s.prz, s.stk, strconv.Itoa(upSrDuration), "1", strconv.Itoa(upSrLock))
	for _, sr := range s.allStakingRewards(t) {
		if sr.StakingDenom == s.stk {
			s.srID = sr.RewardID
		}
	}
	require.NotEmpty(t, s.srID, "staking reward of %s", s.stk)
	s.exec(t, s.alice, "rewards", "join-staking", s.srID, strconv.Itoa(upSrAliceStake))
	s.exec(t, s.bob, "rewards", "join-staking", s.srID, strconv.Itoa(upSrBobStake))

	if s.features.denomRewards {
		s.createDenomReward(t)
	} else {
		t.Log("the previous release has no denom rewards: the denom reward is created after the upgrade")
	}
	if s.features.haltedDenoms {
		_, err := helpers.SubmitAndPassProposalWith(s.ctx, s.bze, s.admin, s.txOpts(), helpers.Proposal{
			Messages: []any{map[string]any{"@type": "/bze.tradebin.MsgHaltDenoms", "authority": s.gov, "denoms": []string{s.hlt}}},
			Title:    "Halt hlt",
			Summary:  "e2e: a halted denom across the upgrade",
		})
		require.NoError(t, err)
		require.Equal(t, []string{s.hlt}, s.haltedDenoms(t, 0))
	} else {
		t.Log("the previous release has no halted denoms")
	}
	s.exec(t, s.bob, "burner", "fund-burner", coinStr(upBurnerFund, chain.Denom))

	// a payout so that alice has pending rewards, then bob's exit queues his
	// stake for unlock: 24 hour epochs, well after the upgrade height
	s.waitDayTick(t)
	require.Positive(t, int64(s.stakingReward(t, 0).Payouts), "the staking reward paid out")
	res := s.exec(t, s.bob, "rewards", "exit-staking", s.srID)
	hour := s.epoch(t, res.Height, "hour")
	s.unlockAt = hour + upSrLock*24
	_, found := s.pendingUnlock(t, 0, s.unlockIndex())
	require.True(t, found, "bob's stake is queued for unlock at hour %d", s.unlockAt)
}

// 2. The upgrade proposal passes and the previous release halts at exactly
// the plan height; its last state (plan height - 1) is the "before" snapshot.
func (s *upgradeSuite) proposeAndHalt(t *testing.T) {
	s.handlerBefore = s.check.before(s, t)

	height, err := s.bze.Height(s.ctx)
	require.NoError(t, err)
	s.plan = height + upHaltDelta
	_, err = helpers.SubmitAndPassProposalWith(s.ctx, s.bze, s.admin, s.txOpts(), helpers.Proposal{
		Messages: []any{map[string]any{
			"@type":     "/cosmos.upgrade.v1beta1.MsgSoftwareUpgrade",
			"authority": s.gov,
			"plan":      map[string]any{"name": s.cfg.Name, "height": strconv.FormatInt(s.plan, 10), "info": "e2e"},
		}},
		Title:   "Upgrade " + s.cfg.Name,
		Summary: "e2e: software upgrade to " + s.cfg.Name,
	})
	require.NoError(t, err)
	passed, err := s.bze.Height(s.ctx)
	require.NoError(t, err)
	require.Less(t, passed, s.plan, "the proposal passed after its plan height; raise upHaltDelta")

	ctx, cancel := context.WithTimeout(s.ctx, upHaltTimeout)
	defer cancel()
	require.NoError(t, helpers.WaitForHalt(ctx, s.bze, s.plan, upHaltSettle))
	t.Logf("halted at the plan height %d", s.plan)

	s.before = s.snapshot(t, s.plan-1)
}

// 3. The validators restart on the candidate image, which runs the handler at
// the plan height and produces blocks again.
func (s *upgradeSuite) swapAndResume(t *testing.T) {
	require.NoError(t, s.bze.StopAllNodes(s.ctx))
	s.bze.UpgradeVersion(s.ctx, s.docker, chain.ImageRepository, s.cfg.To)
	require.NoError(t, s.bze.StartAllNodes(s.ctx))

	ctx, cancel := context.WithTimeout(s.ctx, upRestartTimeout)
	defer cancel()
	_, err := helpers.WaitForHeight(ctx, s.bze, s.plan+2)
	require.NoError(t, err, "the candidate does not produce blocks after the plan height")

	s.toVer = s.appVersion(t)
	t.Logf("version %s -> %s", s.fromVer, s.toVer)
	require.NotEqual(t, s.fromVer, s.toVer, "bzed version must change")

	applied, err := helpers.Query[struct {
		Height helpers.Int64 `json:"height"`
	}](s.ctx, s.bze, "upgrade", "applied", s.cfg.Name)
	require.NoError(t, err)
	require.Equal(t, s.plan, int64(applied.Height), "upgrade %s applied at the plan height", s.cfg.Name)
}

// 4. The upgrade block changes nothing but what any block changes: inflation
// (and burns), and the day payouts if a day epoch ticked in it.
func (s *upgradeSuite) statePreserved(t *testing.T) {
	s.after = s.snapshot(t, s.plan)
	b, a := s.before, s.after

	// supply: every change is minted or burned by a bank event of the block
	var events []helpers.Event
	for _, typ := range []string{"coinbase", "burn"} {
		e, err := helpers.BlockEvents(s.ctx, s.bze, s.plan, typ)
		require.NoError(t, err)
		events = append(events, e...)
	}
	minted, burned, err := helpers.SupplyChange(events)
	require.NoError(t, err)
	mintModule, err := helpers.ModuleAddress(s.ctx, s.bze, "mint")
	require.NoError(t, err)
	want := b.Supply
	for who, coins := range minted {
		require.Equal(t, mintModule, who, "only the mint module mints in the upgrade block, %s minted %s", who, coins)
		want = want.Add(coins...)
	}
	for who, coins := range burned {
		require.Equal(t, s.burnerAddr, who, "only the burner burns in the upgrade block, %s burned %s", who, coins)
		want = want.Sub(coins...)
	}
	require.Equal(t, want.String(), a.Supply.String(), "supply after = before + minted - burned")
	t.Logf("upgrade block: minted %v, burned %v", minted, burned)

	wantBalances := map[string]string{}
	for name, coins := range b.Balances {
		wantBalances[name] = coins.String()
	}
	if s.check.moves != nil {
		moved := map[string]sdk.Coins{}
		for name, coins := range b.Balances {
			moved[name] = coins
		}
		for _, m := range s.check.moves(s, t, s.handlerBefore) {
			moved[m.from] = moved[m.from].Sub(m.coin)
			moved[m.to] = moved[m.to].Add(m.coin)
			t.Logf("the handler moves %s from %s to %s", m.coin, m.from, m.to)
		}
		for name, coins := range moved {
			wantBalances[name] = coins.String()
		}
	}
	gotBalances := map[string]string{}
	for name, coins := range a.Balances {
		gotBalances[name] = coins.String()
	}
	require.Equal(t, wantBalances, gotBalances, "account and module balances: before, plus the handler's moves")
	require.Equal(t, b.Pools, a.Pools, "pools: reserves and LP denoms")
	require.Equal(t, b.LpSupply, a.LpSupply, "LP supply")
	require.Equal(t, b.Markets, a.Markets, "markets")
	require.Equal(t, b.Orders, withoutFields(a.Orders, s.check.addedOrderFields), "resting orders")
	// compare the admins only: a handler may add fields to the authority
	// record (v8.3.0 adds mintable, asserted in its handler checks)
	require.Equal(t, upAdmins(b.Authorities), upAdmins(a.Authorities), "denom admins")
	require.Equal(t, b.Metadata, a.Metadata, "denom metadata")
	require.Equal(t, b.Branding, a.Branding, "denom branding")
	require.Equal(t, b.Halted, a.Halted, "halted denoms")
	// a handler may add tradebin params, but never changes the ones before it
	// (a release may remove one: upgradeCheck.removedParams, or rename one:
	// upgradeCheck.renamedParams)
	for name, raw := range b.TradebinParams {
		if slices.Contains(s.check.removedParams, name) {
			require.NotContains(t, a.TradebinParams, name, "tradebin param %s removed", name)
			continue
		}
		if renamed, ok := s.check.renamedParams[name]; ok {
			require.NotContains(t, a.TradebinParams, name, "tradebin param %s renamed to %s", name, renamed)
			if set, ok := s.check.setParams[renamed]; ok {
				t.Logf("tradebin param %s (was %s): %s -> %s", renamed, name, raw, set)
				raw = json.RawMessage(set)
			}
			require.JSONEq(t, string(raw), string(a.TradebinParams[renamed]), "tradebin param %s, was %s", renamed, name)
			continue
		}
		require.JSONEq(t, string(raw), string(a.TradebinParams[name]), "tradebin param %s", name)
	}

	ticks := a.Day - b.Day
	require.Contains(t, []int64{0, 1}, ticks, "day epochs ticked in the upgrade block")
	t.Logf("day ticks in the upgrade block: %d, hour %d -> %d", ticks, b.Hour, a.Hour)
	s.requireDayPayouts(t, b.Rewards, a.Rewards, ticks)
	require.Equal(t, b.Rewards.Unlocks, a.Rewards.Unlocks, "pending unlocks (bob's unlocks at hour %d)", s.unlockAt)
}

// 5. The handler-specific checks of upgradeChecks, then a denom reward for
// the next steps if neither the seed nor the handler checks made one.
func (s *upgradeSuite) handlerChecks(t *testing.T) {
	s.check.after(s, t, s.handlerBefore)
	if !s.drActive {
		s.createDenomReward(t)
	}
}

// 6. The first day tick after the upgrade pays the staking reward and the
// denom reward exactly as the previous release would have: the epoch hooks
// are still wired.
func (s *upgradeSuite) nextDayTick(t *testing.T) {
	require.True(t, s.drActive, "a denom reward exists")
	day := s.waitDayTick(t)
	tick := int64(day.CurrentEpochStartHeight)
	require.Greater(t, tick, s.plan)

	s.requireDayPayouts(t, s.rewardsState(t, tick-1), s.rewardsState(t, tick), 1)
	sr, err := helpers.BlockEvents(s.ctx, s.bze, tick, drEventPrefix+"StakingRewardDistributionEvent")
	require.NoError(t, err)
	require.Len(t, helpers.EventsWith(sr, map[string]string{"reward_id": s.srID, "amount": strconv.Itoa(upSrPrize)}), 1,
		"StakingRewardDistributionEvent at height %d", tick)
	dr, err := helpers.BlockEvents(s.ctx, s.bze, tick, drEventPrefix+"DenomRewardDistributionEvent")
	require.NoError(t, err)
	require.Len(t, helpers.EventsWith(dr, map[string]string{"denom": s.stk, "prize_denom": s.prz}), 1,
		"DenomRewardDistributionEvent at height %d", tick)
}

// 7. One tx per custom module succeeds on the candidate, each with its
// effect asserted.
func (s *upgradeSuite) smoke(t *testing.T) {
	admin, alice, bob, carol := s.admin.FormattedAddress(), s.alice.FormattedAddress(), s.bob.FormattedAddress(), s.carol.FormattedAddress()

	t.Run("tokenfactory mint", func(t *testing.T) {
		supply, held := s.supply(t, s.usd), s.balance(t, admin, s.usd)
		s.exec(t, s.admin, "tokenfactory", "mint", coinStr(upSmokeMint, s.usd))
		require.Equal(t, supply.AddRaw(upSmokeMint), s.supply(t, s.usd))
		require.Equal(t, held.AddRaw(upSmokeMint), s.balance(t, admin, s.usd))
	})

	t.Run("AMM swap", func(t *testing.T) {
		pool := s.pool(t, 0, s.usdPool)
		q := quoteSwap(sdkmath.NewInt(upSmokeSwap), pool.reserveQuote(), pool.reserveBase())
		before := s.balance(t, carol, s.usd)
		s.exec(t, s.carol, "tradebin", "multi-swap", s.usdPool, coinStr(upSmokeSwap, chain.Denom), coinStr(1, s.usd))
		require.Equal(t, before.Add(q.out), s.balance(t, carol, s.usd), "swap output")
		after := s.pool(t, 0, s.usdPool)
		require.Equal(t, pool.reserveBase().Sub(q.out), after.reserveBase())
		require.Equal(t, pool.reserveQuote().Add(q.inReserveAdd), after.reserveQuote())
	})

	t.Run("resting order executes", func(t *testing.T) {
		abcBefore := s.balance(t, carol, s.abc)
		res, err := helpers.ExecMsgs(s.ctx, s.bze, s.carol, s.txOpts(), map[string]any{
			"@type":      "/bze.tradebin.MsgFillOrders",
			"creator":    carol,
			"market_id":  s.market,
			"order_type": "sell",
			"orders":     []map[string]string{{"price": upSellPrice, "amount": strconv.Itoa(upOrderAmount)}},
		})
		require.NoError(t, err)
		require.Zero(t, res.Code, res.RawLog)
		executed := helpers.TxEvents(res, tradebinEventPrefix+"OrderExecutedEvent")
		require.Len(t, helpers.EventsWith(executed, map[string]string{"market_id": s.market, "maker": bob, "taker": carol}), 1,
			"bob's sell order executes against carol")
		require.Equal(t, abcBefore.AddRaw(upOrderAmount), s.balance(t, carol, s.abc))
		var ids []string
		for _, o := range s.userOrders(t, 0, s.bob) {
			ids = append(ids, o.ID)
		}
		require.Equal(t, []string{s.buyID}, ids, "only bob's buy order still rests")
	})

	t.Run("order create", func(t *testing.T) {
		s.exec(t, s.carol, "tradebin", "create-order", "sell", strconv.Itoa(upOrderAmount), upCarolPrice, s.market)
		orders := s.userOrders(t, 0, s.carol)
		require.Len(t, orders, 1, "carol's sell order rests")
		require.Equal(t, "sell", orders[0].OrderType)
	})

	t.Run("staking reward claim", func(t *testing.T) {
		pending := s.srPending(t, 0, s.alice)
		require.True(t, pending.IsPositive(), "alice has staking rewards to claim")
		before := s.balance(t, alice, s.prz)
		res := s.exec(t, s.alice, "rewards", "claim-staking-rewards", s.srID)
		s.requireEvent(t, res, drEventPrefix+"StakingRewardClaimEvent", map[string]string{"reward_id": s.srID, "address": alice, "amount": pending.String()})
		require.Equal(t, before.Add(pending), s.balance(t, alice, s.prz))
	})

	t.Run("denom reward claim", func(t *testing.T) {
		dr := s.denomReward(t, 0)
		require.True(t, dr.AlicePending.IsAllPositive(), "alice has denom rewards to claim")
		before := s.balance(t, alice, s.prz)
		s.exec(t, s.alice, "rewards", "claim-denom-rewards", s.stk)
		require.Equal(t, before.Add(dr.AlicePending.AmountOf(s.prz)), s.balance(t, alice, s.prz))
		require.True(t, s.denomReward(t, 0).AlicePending.IsZero(), "nothing left to claim")
	})

	t.Run("burner fund", func(t *testing.T) {
		before := s.balance(t, s.burnerAddr, chain.Denom)
		res := s.exec(t, s.carol, "burner", "fund-burner", coinStr(upSmokeBurn, chain.Denom))
		got, err := helpers.Transferred(helpers.TxEvents(res, "transfer"), carol, s.burnerAddr, chain.Denom)
		require.NoError(t, err)
		require.Equal(t, sdkmath.NewInt(upSmokeBurn), got)
		require.True(t, s.balance(t, s.burnerAddr, chain.Denom).GTE(before.AddRaw(upSmokeBurn)), "the burner holds the funds")
	})

	if s.features.haltedDenoms {
		t.Run("halted denom still halted", func(t *testing.T) {
			res, err := helpers.Query[struct {
				Halted bool `json:"halted"`
			}](s.ctx, s.bze, "tradebin", "denom-halted", s.hlt)
			require.NoError(t, err)
			require.True(t, res.Halted)
		})
	}
}

// 8. Bob's stake, queued for unlock before the upgrade, is returned at its
// hour epoch by the candidate.
func (s *upgradeSuite) unlockReturned(t *testing.T) {
	ctx, cancel := context.WithTimeout(s.ctx, unlockTimeout)
	defer cancel()
	// AfterEpochEnd(h) runs when the hour epoch moves to h+1
	require.NoError(t, helpers.WaitForEpoch(ctx, s.bze, "hour", s.unlockAt+1))
	require.Equal(t, sdkmath.NewInt(upSrBobStake), s.balance(t, s.bob.FormattedAddress(), s.stk), "bob's stake is back")
	_, found := s.pendingUnlock(t, 0, s.unlockIndex())
	require.False(t, found, "the pending unlock is removed once paid")
}

// requireDayPayouts asserts that between two rewards states exactly ticks day
// payouts happened and nothing else changed: the staking reward's payouts and
// accumulator, and alice's pending denom rewards, move by ticks payouts.
func (s *upgradeSuite) requireDayPayouts(t *testing.T, b, a upRewardsState, ticks int64) {
	t.Helper()
	require.Equal(t, int64(b.SR.Payouts)+ticks, int64(a.SR.Payouts), "staking reward payouts")
	staked := a.SR.staked()
	require.Equal(t, b.SR.staked(), staked, "staked amount")
	perDay := new(big.Int).Quo(scaled(upSrPrize), staked.BigInt())
	wantS := new(big.Int).Add(decScaled(t, b.SR.DistributedStake), new(big.Int).Mul(perDay, big.NewInt(ticks)))
	require.Equal(t, wantS.String(), decScaled(t, a.SR.DistributedStake).String(), "staking reward accumulator")
	bSR, aSR := b.SR, a.SR
	bSR.Payouts, bSR.DistributedStake, aSR.Payouts, aSR.DistributedStake = 0, "", 0, ""
	require.Equal(t, bSR, aSR, "the rest of the staking reward")
	require.Equal(t, b.SRParticipants, a.SRParticipants, "staking reward participants")

	if b.DR == nil {
		require.Nil(t, a.DR, "no denom reward appeared")
		return
	}
	require.NotNil(t, a.DR, "the denom reward is gone")
	require.Equal(t, b.DR.Reward, a.DR.Reward, "denom reward")
	require.Equal(t, b.DR.AliceStake, a.DR.AliceStake, "alice's denom reward stake")
	require.Len(t, a.DR.Schedules, len(b.DR.Schedules))
	for i := range b.DR.Schedules {
		bs, as := b.DR.Schedules[i], a.DR.Schedules[i]
		require.Equal(t, int64(bs.Payouts)+ticks, int64(as.Payouts), "schedule %s payouts", bs.ScheduleID)
		bs.Payouts, as.Payouts = 0, 0
		require.Equal(t, bs, as, "the rest of schedule %s", bs.ScheduleID)
	}
	want := b.DR.AlicePending.Add(sdk.NewInt64Coin(s.prz, upDrDaily*ticks))
	require.Equal(t, want.String(), a.DR.AlicePending.String(), "alice's pending denom rewards")
}

// createDenomReward creates the denom reward of stk with a prz schedule and
// alice's stake, checking the create, prize and schedule fees.
func (s *upgradeSuite) createDenomReward(t *testing.T) {
	t.Helper()
	params := (&denomRewardsSuite{ctx: s.ctx, bze: s.bze}).queryParams(t)
	admin := s.admin.FormattedAddress()
	before := s.balance(t, admin, chain.Denom)

	created := s.exec(t, s.admin, "rewards", "create-denom-reward", s.stk)
	s.requireEvent(t, created, drEventPrefix+"DenomRewardCreateEvent", map[string]string{"denom": s.stk})
	scheduled := s.exec(t, s.admin, "rewards", "create-denom-reward-schedule", s.stk, s.prz, strconv.Itoa(upDrDaily), strconv.Itoa(upDrDuration))
	s.requireEvent(t, scheduled, drEventPrefix+"DenomRewardScheduleCreateEvent", map[string]string{"denom": s.stk, "prize_denom": s.prz})
	fees := params.CreateDenomRewardFee.Amount.Add(params.CreateDenomRewardPrizeFee.Amount).Add(params.AddDenomRewardScheduleFee.Amount)
	require.Equal(t, before.Sub(fees).Sub(s.txFee(t, created)).Sub(s.txFee(t, scheduled)), s.balance(t, admin, chain.Denom),
		"admin pays the create, prize and schedule fees and the tx fees")

	joined := s.exec(t, s.alice, "rewards", "join-denom-reward", s.stk, strconv.Itoa(upDrStake))
	s.requireEvent(t, joined, drEventPrefix+"DenomRewardJoinEvent", map[string]string{"denom": s.stk, "address": s.alice.FormattedAddress()})
	s.drActive = true
}

// v8.2.0: rewards v4 -> v5 sets the Denom Rewards params, txfeecollector
// v2 -> v3 adds blocked_ibc_inbound, and the Noble USDC wind-down runs as on
// mainnet: the network is beezee-1 and its channel-3 carries simd's uusdc, so
// the voucher and the pool's LP denom are the exact mainnet ones. The handler
// blocks uusdc on channel-3 and hands the black hole's USDC.n/BZE LP shares to
// the wind-down admin, touching nothing else. The Denom Rewards messages work.
// v8.3.0: x/dao, x/guardian and the IBC rate limits are added. x/dao and
// x/guardian start at module version 1, the rate-limiting module at 2, and
// x/dao holds its default params (DAO creation fee 50,000 BZE, burned).
//
// Rewards v5 -> v6 migration: v8.2.0 started an activated trading reward's
// countdown at its activation; the migration resets it (expire_at 0) on every
// active reward that has had no trade yet, and its first trade starts it.
//
// cosmos-sdk v0.53 + ibc-go v10: the capability and feeibc modules
// are gone (their version entries stay frozen: x/upgrade never deletes one),
// ibc-go v10 migrated core (6 -> 8) and transfer (5 -> 6), the rewards migration moved
// rewards (5 -> 6), no other module version moved, and IBC keeps working over the
// channel opened before the upgrade, including the voucher it minted.
//
// The unused x/group and x/nft modules are gone: their stores are
// deleted, their version entries frozen, their CLI queries unknown, and the
// nft module account (left on chain, empty) still refuses funds.
//
// Tokenfactory migrated 3 -> 4. Every denom that has an admin is
// mintable and its admin can still mint; a denom renounced before the
// upgrade is non-mintable. Every denom reads the default DenomConfig, and an
// admin can set one.
type v830State struct {
	versions map[string]int64
	// voucher is the stake voucher bze minted over the main channel before
	// the upgrade
	voucher string
	// kept keeps its admin across the upgrade, renounced is renounced before it
	kept, renounced string
	// queue is the order book queue left at the upgrade height
	queue v830Queue
	// plusSR is a staking reward created on v8.2.0 with a prize amount in a
	// non-canonical integer form (upV830PlusPrize)
	plusSR string
	// dao is the plain account v8.2.0 created at the dao module address,
	// funded with upV830DaoSquat before the upgrade
	dao upAccount
	// burningWeeks is the burner's periodic_burning_weeks on v8.2.0
	burningWeeks int64
	// trReward is the trading reward on s.market v8.2.0 activated with no trade
	trReward string
}

// The trading reward on s.market activated on v8.2.0 with no trade
// (v830TradingRewardBefore): a 30-day countdown is 720 hour epochs, far more
// than the suite runs. Its first trade, after the upgrade, is at a price
// between bob's buy and sell.
const (
	upV830TrPrize    = 1_000 // ubze, one slot
	upV830TrDuration = 30    // days
	upV830TrPrice    = "2"
)

// upV830DaoParams are the x/dao defaults the v8.3.0 handler stores
// (InitGenesis of the new module).
var upV830DaoParams = daoParams{
	MaxSrPerDao:               5,
	MaxStaticMembers:          128,
	MaxOpenProposals:          10,
	MaxMsgsPerProposal:        16,
	MaxProposalBytes:          20_000,
	MaxTitleLen:               140,
	MaxSummaryLen:             5_000,
	MinVotingPeriod:           time.Hour.String(),
	MaxVotingPeriod:           (90 * 24 * time.Hour).String(),
	ExecutionWindow:           (14 * 24 * time.Hour).String(),
	CleanupBatchSize:          100,
	DaoCreationFee:            sdk.NewInt64Coin("ubze", 50_000_000_000),
	DaoCreationFeeDestination: "burner",
	MinElectorateLockDays:     5,
	MinExpediteDelay:          (24 * time.Hour).String(),
}

// upV830DaoName is the s.accounts name of the dao module address: v8.2.0 has
// no dao module, so a plain transfer creates a plain account there, which
// the v8.3.0 handler turns into the dao module account in place.
const (
	upV830DaoName  = "dao module address"
	upV830DaoSquat = 1_234_567
	// the deposit of the DAO proposal submitted after the upgrade
	upV830DaoDeposit = 1_000
)

// A staking reward created on v8.2.0 with its prize amount written with a
// plus sign: v8.2.0 accepts and stores the string as sent, the v8.3.0
// handler rewrites it to the canonical form of the same integer. Nobody
// stakes, and its duration outlasts the suite.
const (
	upV830PlusPrize      = "+1000"
	upV830PlusPrizeCanon = "1000"
	upV830PlusDuration   = 1000 // days
)

// The v8.2.0 order book queue at the upgrade height: with
// orderBookPerBlockMessages lowered to 1, admin queues upV830Backlog sell
// orders and, behind them, the cancel of a resting sell in one tx. The queue
// drains one message per block, slower than the upgrade proposal passes, so
// the tail of the backlog and the cancel are still queued when the chain
// halts. The v8.3.0 migration refunds every queued order once and executes
// none of them; the cancel refunds nothing and its order still rests.
const (
	upV830Backlog       = 80
	upV830BacklogAmount = 10   // abc each
	upV830BacklogPrice  = "15" // usd per abc, above every other sell: nothing fills them
	upV830CancelPrice   = "16"
	upV830BacklogGas    = 60_000_000
)

type v830Queue struct {
	creates  []string        // the backlog's queue message ids, in queue order
	cancelID string          // the resting order the queued cancel targets
	perBlock json.RawMessage // orderBookPerBlockMessages before the suite lowered it, restored as maxFillsPerOrder
	// queueKeys and ownerPriceKeys count the Qm/ and Tb/op/ keys once the
	// backlog is queued, on v8.2.0 (a subspace query reads only the latest state)
	queueKeys, ownerPriceKeys int
}

// upV830Deleted are the stores the v8.3.0 store loader deletes: x/capability
// and the ICS-29 fee middleware (both removed with ibc-go v10), x/group and
// x/nft (removed from the app).
var upV830Deleted = []string{"capability", "feeibc", "group", "nft"}

// upV830Frozen are the version entries of the removed modules: x/upgrade never
// deletes one, so they keep their v8.2.0 values.
var upV830Frozen = map[string]int64{"capability": 1, "feeibc": 2, "group": 2, "nft": 1}

// upV830BurnerFees is the s.accounts name of txfeecollector_burner, removed in
// v8.3.0: the handler sweeps whatever it holds to the burner module.
const upV830BurnerFees = "txfeecollector_burner"

const (
	upV830In  = 300_000 // stake simd -> bze over the main channel, before and after
	upV830Out = 100_000 // stake vouchers bze -> simd after the upgrade
)

func (s *upgradeSuite) v830Before(t *testing.T) any {
	st := v830State{versions: s.moduleVersions(t, 0)}
	for name, want := range map[string]int64{"ibc": 6, "transfer": 5, "interchainaccounts": 3} {
		require.Equal(t, want, st.versions[name], "%s module version before", name)
	}
	for name, want := range upV830Frozen {
		require.Equal(t, want, st.versions[name], "%s module version before", name)
	}
	require.True(t, s.supported(t, "ibc-fee", "packets"), "the fee module answers before the upgrade")
	require.True(t, s.supported(t, "group", "groups"), "x/group answers before the upgrade")
	require.True(t, s.supported(t, "nft", "classes"), "x/nft answers before the upgrade")
	s.requireAccountBlocked(t, "nft")
	// the removed burner fee collector joins the snapshots: its balance at
	// the plan height moves to the burner (v830Moves)
	s.requireAccountBlocked(t, upV830BurnerFees)
	burnerFees, err := helpers.ModuleAddress(s.ctx, s.bze, upV830BurnerFees)
	require.NoError(t, err)
	s.accounts[upV830BurnerFees] = burnerFees
	for _, store := range upV830Deleted {
		res, err := helpers.StoreQuery(s.ctx, s.bze, store, 0)
		require.NoError(t, err)
		require.Zero(t, res.Code, "the %s store is mounted before the upgrade: %s", store, res.Log)
	}

	s.ibc.transferIn(t, chain.SimdDenom, upV830In).requireAccepted(t)
	st.voucher = helpers.IbcDenom(s.ibc.main.bze, chain.SimdDenom)

	// tokenfactory 3 -> 4: one denom keeps its admin, one is renounced
	admin := s.admin.FormattedAddress()
	st.kept, st.renounced = "factory/"+admin+"/kept", "factory/"+admin+"/gone"
	s.exec(t, s.admin, "tokenfactory", "create-denom", "kept")
	s.exec(t, s.admin, "tokenfactory", "create-denom", "gone")
	s.exec(t, s.admin, "tokenfactory", "mint", coinStr(upSmokeMint, st.renounced))
	s.execMsg(t, s.admin, map[string]any{
		"@type": "/bze.tokenfactory.MsgChangeAdmin", "creator": admin, "denom": st.renounced, "newAdmin": "",
	})
	require.Equal(t, admin, s.denomAuthority(t, 0, st.kept).Admin)
	require.Empty(t, s.denomAuthority(t, 0, st.renounced).Admin)

	// the LP share denoms of the seeded pools have no name or symbol on
	// v8.2.0; the handler fills them (v830LpMetadata)
	for _, p := range s.pools(t, 0) {
		md := s.lpMetadata(t, 0, p.LpDenom)
		require.Empty(t, md.Name, "pool %s LP name before the upgrade", p.ID)
		require.Empty(t, md.Symbol, "pool %s LP symbol before the upgrade", p.ID)
	}

	// a staking reward whose prize amount is stored as "+1000"
	s.exec(t, s.admin, "rewards", "create-staking-reward",
		upV830PlusPrize, chain.Denom, s.abc, strconv.Itoa(upV830PlusDuration), "1", "1")
	for _, sr := range s.allStakingRewards(t) {
		if sr.StakingDenom == s.abc {
			st.plusSR = sr.RewardID
			require.Equal(t, upV830PlusPrize, sr.PrizeAmount, "v8.2.0 stores the prize amount as sent")
		}
	}
	require.NotEmpty(t, st.plusSR, "staking reward of %s", s.abc)

	s.v830DaoAccountBefore(t, &st)

	// the burner has one param on v8.2.0; the v4 -> v5 migration adds the
	// two IBC move params at their defaults
	require.Equal(t, int64(4), st.versions["burner"], "burner module version before")
	burner := s.params(t, 0, "burner")
	require.NotContains(t, burner, "ibc_move_max_reserve_ratio", "no IBC move cap on v8.2.0")
	require.NotContains(t, burner, "ibc_move_cooldown_blocks", "no IBC move cooldown on v8.2.0")
	var weeks helpers.Int64
	require.NoError(t, json.Unmarshal(burner["periodic_burning_weeks"], &weeks))
	st.burningWeeks = int64(weeks)

	for _, name := range []string{"dao", "guardian", "ratelimit"} {
		require.NotContains(t, st.versions, name, "no %s module on v8.2.0", name)
	}

	st.trReward = s.v830TradingRewardBefore(t)

	// last: the queue must still hold messages when the plan height is reached
	st.queue = s.v830QueueBacklog(t)
	return st
}

// v830TradingRewardBefore creates a trading reward on s.market and activates
// it by gov with no trade: v8.2.0 starts its countdown at the activation,
// expire_at = the activation block's hour epoch + duration × 24. Nothing
// trades on s.market until v830TradingReward: the backlog's sells rest above
// every buy.
func (s *upgradeSuite) v830TradingRewardBefore(t *testing.T) string {
	res := s.exec(t, s.admin, "rewards", "create-trading-reward",
		strconv.Itoa(upV830TrPrize), chain.Denom, strconv.Itoa(upV830TrDuration), s.market, "1")
	created := helpers.EventsWith(helpers.TxEvents(res, drEventPrefix+"TradingRewardCreateEvent"), map[string]string{"market_id": s.market})
	require.Len(t, created, 1, "TradingRewardCreateEvent of %s", s.market)
	id := created[0].Attributes["reward_id"]
	require.NotEmpty(t, id)

	_, err := helpers.SubmitAndPassProposalWith(s.ctx, s.bze, s.admin, s.txOpts(), helpers.Proposal{
		Messages: []any{map[string]any{"@type": "/bze.rewards.MsgActivateTradingReward", "creator": s.gov, "reward_id": id}},
		Title:    "Activate a trading reward",
		Summary:  "e2e: a trading reward activated with no trade across the upgrade",
	})
	require.NoError(t, err)

	cur, err := s.bze.Height(s.ctx)
	require.NoError(t, err)
	var activated []helpers.Event
	var height int64
	for h := cur; h > cur-20 && h > 0 && len(activated) == 0; h-- {
		activated, err = helpers.BlockEvents(s.ctx, s.bze, h, drEventPrefix+"TradingRewardActivationEvent")
		require.NoError(t, err)
		height = h
	}
	require.Len(t, activated, 1, "one TradingRewardActivationEvent in the 20 blocks up to %d", cur)
	require.Equal(t, id, activated[0].Attributes["reward_id"])

	want := s.epoch(t, height, "hour") + upV830TrDuration*24
	r := s.tradingReward(t, id)
	require.Equal(t, s.market, r.MarketID)
	require.Equal(t, want, int64(r.ExpireAt), "v8.2.0 starts the countdown at the activation")
	require.Positive(t, int64(r.ExpireAt))
	require.Equal(t, []string{id}, s.activeTradingRewards(t), "the reward is active")
	return id
}

// v830TradingReward checks the rewards v6 migration: the reward v8.2.0
// activated with no trade is still active with expire_at 0, and the first
// trade on s.market starts its countdown. Admin rests a sell between bob's
// orders and carol takes it whole, so step 7 finds the book as it was.
func (s *upgradeSuite) v830TradingReward(t *testing.T, b v830State) {
	require.Equal(t, []string{b.trReward}, s.activeTradingRewards(t), "the reward is still active")
	require.Zero(t, int64(s.tradingReward(t, b.trReward).ExpireAt), "the migration reset the countdown")

	carol := s.carol.FormattedAddress()
	s.exec(t, s.admin, "tradebin", "create-order", "sell", strconv.Itoa(upOrderAmount), upV830TrPrice, s.market)
	res := s.execMsg(t, s.carol, map[string]any{
		"@type":      "/bze.tradebin.MsgFillOrders",
		"creator":    carol,
		"market_id":  s.market,
		"order_type": "sell",
		"orders":     []map[string]string{{"price": upV830TrPrice, "amount": strconv.Itoa(upOrderAmount)}},
	})
	executed := helpers.TxEvents(res, tradebinEventPrefix+"OrderExecutedEvent")
	require.Len(t, helpers.EventsWith(executed, map[string]string{"market_id": s.market, "maker": s.admin.FormattedAddress(), "taker": carol}), 1,
		"admin's sell executes against carol")
	require.Empty(t, s.userOrders(t, 0, s.carol), "carol has no resting order")

	want := s.epoch(t, res.Height, "hour") + upV830TrDuration*24
	started := helpers.TxEvents(res, drEventPrefix+"TradingRewardStartEvent")
	require.Len(t, started, 1, "TradingRewardStartEvent: %+v", started)
	require.Equal(t, b.trReward, started[0].Attributes["reward_id"])
	require.Equal(t, strconv.FormatInt(want, 10), started[0].Attributes["expire_at"])
	require.Equal(t, want, int64(s.tradingReward(t, b.trReward).ExpireAt), "the first trade starts the countdown")
}

func (s *upgradeSuite) tradingReward(t *testing.T, id string) trReward {
	t.Helper()
	return query[struct {
		TradingReward trReward `json:"trading_reward"`
	}](t, s, 0, "rewards", "trading-reward", id).TradingReward
}

// activeTradingRewards lists the ids of the active trading rewards.
func (s *upgradeSuite) activeTradingRewards(t *testing.T) []string {
	t.Helper()
	var ids []string
	for _, r := range query[struct {
		List []trReward `json:"list"`
	}](t, s, 0, "rewards", "all-trading-rewards", "--state", "active").List {
		ids = append(ids, r.RewardID)
	}
	return ids
}

// v830DaoAccountBefore sends ubze to the dao module address on v8.2.0, where
// nothing blocks it: x/bank creates a plain account without a public key
// there. The address joins s.accounts, so step 4 checks the balance survives.
func (s *upgradeSuite) v830DaoAccountBefore(t *testing.T, st *v830State) {
	addr, err := helpers.ModuleAddress(s.ctx, s.bze, "dao")
	require.NoError(t, err)
	_, found := s.account(t, addr)
	require.False(t, found, "no account at the dao module address yet")
	res := s.exec(t, s.admin, "bank", "send", s.admin.FormattedAddress(), addr, coinStr(upV830DaoSquat, chain.Denom))
	got, err := helpers.Transferred(helpers.TxEvents(res, "transfer"), s.admin.FormattedAddress(), addr, chain.Denom)
	require.NoError(t, err)
	require.Equal(t, sdkmath.NewInt(upV830DaoSquat), got, "ubze sent to the dao module address")

	acc, found := s.account(t, addr)
	require.True(t, found, "x/bank created an account at the dao module address")
	require.Equal(t, "/cosmos.auth.v1beta1.BaseAccount", acc.Type, "a plain account")
	require.Equal(t, addr, acc.Address)
	require.False(t, acc.HasPubKey, "the account has no public key")
	st.dao = acc
	s.accounts[upV830DaoName] = addr
}

// v830QueueBacklog builds the queue the v8.3.0 migration refunds (see
// upV830Backlog).
func (s *upgradeSuite) v830QueueBacklog(t *testing.T) v830Queue {
	admin := s.admin.FormattedAddress()
	var q v830Queue
	s.exec(t, s.admin, "tradebin", "create-order", "sell", strconv.Itoa(upV830BacklogAmount), upV830CancelPrice, s.market)
	require.NoError(t, testutil.WaitForBlocks(s.ctx, 1, s.bze))
	orders := s.userOrders(t, 0, s.admin)
	require.Len(t, orders, 1, "admin's sell to cancel rests")
	q.cancelID = orders[0].ID

	q.perBlock = s.params(t, 0, "tradebin")["orderBookPerBlockMessages"]
	require.NotEmpty(t, q.perBlock)
	s.setTradebinParam(t, "orderBookPerBlockMessages", json.RawMessage(`"1"`))

	msgs := make([]any, 0, upV830Backlog+1)
	for range upV830Backlog {
		msgs = append(msgs, map[string]any{
			"@type": "/bze.tradebin.MsgCreateOrder", "creator": admin, "order_type": "sell",
			"amount": strconv.Itoa(upV830BacklogAmount), "price": upV830BacklogPrice, "market_id": s.market,
		})
	}
	msgs = append(msgs, map[string]any{
		"@type": "/bze.tradebin.MsgCancelOrder", "creator": admin, "market_id": s.market, "order_id": q.cancelID, "order_type": "sell",
	})
	res, err := helpers.ExecMsgs(s.ctx, s.bze, s.admin, []helpers.TxOption{helpers.WithGas(upV830BacklogGas)}, msgs...)
	require.NoError(t, err)
	require.Zero(t, res.Code, res.RawLog)
	for _, e := range helpers.TxEvents(res, tradebinEventPrefix+"OrderCreateMessageEvent") {
		q.creates = append(q.creates, e.Attributes["message_id"])
	}
	require.Len(t, q.creates, upV830Backlog, "one queued message per order")
	s.requireEvent(t, res, tradebinEventPrefix+"OrderCancelMessageEvent", map[string]string{"orderId": q.cancelID})
	t.Logf("queued %d orders and a cancel at height %d", upV830Backlog, res.Height)

	q.queueKeys, err = helpers.StorePrefixKeys(s.ctx, s.bze, "tradebin", []byte("Qm/"))
	require.NoError(t, err)
	require.Positive(t, q.queueKeys, "queue keys on v8.2.0")
	q.ownerPriceKeys, err = helpers.StorePrefixKeys(s.ctx, s.bze, "tradebin", []byte("Tb/op/"))
	require.NoError(t, err)
	require.Zero(t, q.ownerPriceKeys, "no owner-price index on v8.2.0")
	return q
}

// v830Queued is the number of backlog orders still queued at the plan height:
// the others rest on the book at plan - 1, next to the cancel's target.
func (s *upgradeSuite) v830Queued(t *testing.T, q v830Queue) int {
	t.Helper()
	resting := len(s.userOrders(t, s.plan-1, s.admin)) - 1
	queued := upV830Backlog - resting
	require.Positive(t, queued, "the backlog drained before the plan height (%d orders rest): raise upV830Backlog", resting)
	require.Less(t, queued, upV830Backlog, "no backlog order executed before the plan height")
	return queued
}

// v830Moves: the migration sends the abc of every queued order from the
// tradebin module back to admin, and the handler sweeps every coin left at
// txfeecollector_burner to the burner module. v8.2.0's EndBlock empties the
// collector of what it can swap, so the sweep may move nothing here; the app
// tests seed every denom kind.
func (s *upgradeSuite) v830Moves(t *testing.T, before any) []upgradeMove {
	queued := s.v830Queued(t, before.(v830State).queue)
	moves := []upgradeMove{{from: "tradebin module", to: "admin", coin: sdk.NewInt64Coin(s.abc, int64(queued*upV830BacklogAmount))}}
	left := s.before.Balances[upV830BurnerFees]
	t.Logf("%s holds %s at the plan height - 1", upV830BurnerFees, left)
	for _, c := range left {
		moves = append(moves, upgradeMove{from: upV830BurnerFees, to: "burner module", coin: c})
	}
	return moves
}

// v830QueueRefunded checks the tradebin 4 -> 5 migration: every
// order still queued at the plan height is refunded once, with reason
// upgrade, in queue order; nothing is executed or cancelled; the cancel's
// order still rests and no queue key is left in the store. Param field 11 is
// read as maxFillsPerOrder and keeps the lowered value (the migration sets
// the default only over a 0); the value before the suite lowered it is
// restored afterwards under the new name.
func (s *upgradeSuite) v830QueueRefunded(t *testing.T, q v830Queue) {
	admin := s.admin.FormattedAddress()
	queued := s.v830Queued(t, q)

	refunds, err := helpers.BlockEvents(s.ctx, s.bze, s.plan, tradebinEventPrefix+"OrderMessageRefundedEvent")
	require.NoError(t, err)
	require.Len(t, refunds, queued, "one refund per queued order, none for the cancel")
	amount := strconv.Itoa(upV830BacklogAmount)
	for i, e := range refunds {
		a := e.Attributes
		require.Equal(t,
			[]string{q.creates[upV830Backlog-queued+i], s.market, "sell", admin, amount, amount + s.abc, "upgrade"},
			[]string{a["order_id"], a["market_id"], a["order_type"], a["owner"], a["amount"], a["refund"], a["reason"]},
			"refund %d", i)
	}
	for _, typ := range []string{"OrderSavedEvent", "OrderExecutedEvent", "OrderCanceledEvent"} {
		events, err := helpers.BlockEvents(s.ctx, s.bze, s.plan, tradebinEventPrefix+typ)
		require.NoError(t, err)
		require.Empty(t, events, "no %s at the plan height: the migration executes nothing", typ)
	}

	var ids []string
	for _, o := range s.userOrders(t, s.plan, s.admin) {
		ids = append(ids, o.ID)
	}
	require.Contains(t, ids, q.cancelID, "the queued cancel's order still rests")
	require.Len(t, ids, upV830Backlog-queued+1, "the backlog orders saved before the upgrade still rest")

	// the count on v8.2.0 was taken with the backlog (v830QueueBacklog)
	require.Positive(t, q.queueKeys, "queue keys before the upgrade")
	keys, err := helpers.StorePrefixKeys(s.ctx, s.bze, "tradebin", []byte("Qm/"))
	require.NoError(t, err)
	require.Zero(t, keys, "no queue key left after the migration")

	require.JSONEq(t, `"1"`, string(s.params(t, s.plan, "tradebin")["maxFillsPerOrder"]), "field 11 kept its stored value")
	s.setTradebinParam(t, "maxFillsPerOrder", q.perBlock)
}

// v830OwnerPriceIndex checks that the tradebin 4 -> 5 migration builds the
// owner-price index: there was no Tb/op/ key on v8.2.0 and there
// are some after the upgrade. The backlog orders still resting are several
// orders of admin at one price (placed before v8.3.0): they stay separate and
// the index points at the lowest id of them, so admin's next sell at that
// price is merged with that order (OrderAmendedEvent, no new order): the
// merged order rests under the sell's new id and the lowest id is gone;
// the other backlog orders are untouched.
func (s *upgradeSuite) v830OwnerPriceIndex(t *testing.T, q v830Queue) {
	// the count on v8.2.0 was taken with the backlog (v830QueueBacklog)
	require.Zero(t, q.ownerPriceKeys, "no owner-price index before the migration")
	keys, err := helpers.StorePrefixKeys(s.ctx, s.bze, "tradebin", []byte("Tb/op/"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, keys, 2, "owner-price index of admin's sells at %s and %s", upV830BacklogPrice, upV830CancelPrice)

	var backlog []string
	for _, o := range s.userOrders(t, s.plan, s.admin) {
		if o.ID != q.cancelID {
			backlog = append(backlog, o.ID)
		}
	}
	require.Greater(t, len(backlog), 1, "several backlog orders of admin rest at one price")
	lowest := slices.Min(backlog)

	amount := strconv.Itoa(upV830BacklogAmount)
	res := s.exec(t, s.admin, "tradebin", "create-order", "sell", amount, upV830BacklogPrice, s.market)
	amended := helpers.TxEvents(res, tradebinEventPrefix+"OrderAmendedEvent")
	require.Len(t, amended, 1, "the sell is added to a resting order")
	a := amended[0].Attributes
	require.Equal(t,
		[]string{lowest, s.market, "sell", upV830BacklogPrice, s.admin.FormattedAddress(), amount, strconv.Itoa(2 * upV830BacklogAmount)},
		[]string{a["previous_id"], a["market_id"], a["order_type"], a["price"], a["owner"], a["added_amount"], a["amount"]},
		"the sell is merged with the lowest backlog id")
	merged := a["id"]
	require.NotContains(t, backlog, merged, "the merged order rests under a new id")
	require.NotEqual(t, q.cancelID, merged, "the merged order rests under a new id")
	require.Empty(t, helpers.TxEvents(res, tradebinEventPrefix+"OrderSavedEvent"), "no new order")

	var after []string
	for _, o := range s.userOrders(t, 0, s.admin) {
		after = append(after, o.ID)
	}
	require.Len(t, after, len(backlog)+1, "the other backlog orders still rest apart")
	require.NotContains(t, after, lowest, "the lowest backlog id is replaced")
	require.Contains(t, after, merged)
	for _, id := range backlog {
		if id != lowest {
			require.Contains(t, after, id, "backlog order %s untouched", id)
		}
	}
}

// v830PriceLevelOwners checks that the tradebin 4 -> 5 migration wrote the
// distinct-owner count of every price level: no aggregate counts
// owners at plan - 1, and at the plan height every one counts the distinct
// owners resting at its price, admin's several backlog orders at one price
// once.
func (s *upgradeSuite) v830PriceLevelOwners(t *testing.T) {
	type level struct{ typ, price string }
	resting := map[level][]string{}
	for _, u := range []ibc.Wallet{s.admin, s.alice, s.bob, s.carol} {
		for _, ref := range s.userOrders(t, s.plan, u) {
			order := query[struct {
				Order struct {
					Price string `json:"price"`
					Owner string `json:"owner"`
				} `json:"order"`
			}](t, s, s.plan, "tradebin", "market-order", s.market, ref.OrderType, ref.ID).Order
			l := level{ref.OrderType, sdkmath.LegacyMustNewDecFromStr(order.Price).String()}
			if !slices.Contains(resting[l], order.Owner) {
				resting[l] = append(resting[l], order.Owner)
			}
		}
	}

	levels := 0
	for _, typ := range []string{"buy", "sell"} {
		for _, agg := range s.rawList(t, s.plan-1, "list", "tradebin", "market-aggregated-orders", s.market, typ) {
			require.Contains(t, []any{nil, "0"}, agg["owners"], "no owner count before the migration")
		}
		for _, agg := range s.rawList(t, s.plan, "list", "tradebin", "market-aggregated-orders", s.market, typ) {
			price, _ := agg["price"].(string)
			l := level{typ, sdkmath.LegacyMustNewDecFromStr(price).String()}
			require.NotEmpty(t, resting[l], "orders resting at the %s level %s", typ, price)
			owners, _ := agg["owners"].(string)
			require.Equal(t, strconv.Itoa(len(resting[l])), owners, "distinct owners at the %s level %s", typ, price)
			levels++
		}
	}
	require.Positive(t, levels, "aggregated levels at the plan height")
	backlog, err := sdkmath.LegacyNewDecFromStr(upV830BacklogPrice)
	require.NoError(t, err)
	require.Equal(t, []string{s.admin.FormattedAddress()}, resting[level{"sell", backlog.String()}], "admin alone at the backlog price")
}

// withoutFields returns the order book lists without the given fields.
func withoutFields(lists map[string][]map[string]any, fields []string) map[string][]map[string]any {
	if len(fields) == 0 {
		return lists
	}
	out := make(map[string][]map[string]any, len(lists))
	for name, list := range lists {
		if list == nil {
			out[name] = nil
			continue
		}
		stripped := make([]map[string]any, 0, len(list))
		for _, entry := range list {
			e := make(map[string]any, len(entry))
			for k, v := range entry {
				if !slices.Contains(fields, k) {
					e[k] = v
				}
			}
			stripped = append(stripped, e)
		}
		out[name] = stripped
	}
	return out
}

// setTradebinParam passes a tradebin MsgUpdateParams that changes one param.
func (s *upgradeSuite) setTradebinParam(t *testing.T, name string, value json.RawMessage) {
	t.Helper()
	params := s.params(t, 0, "tradebin")
	require.Contains(t, params, name, "tradebin param %s", name)
	requireDecimalDecParams(t, params)
	require.NoError(t, helpers.DecParamsForTx(params, helpers.TradebinDecParams...))
	params[name] = value
	_, err := helpers.SubmitAndPassProposalWith(s.ctx, s.bze, s.admin, s.txOpts(), helpers.Proposal{
		Messages: []any{map[string]any{"@type": "/bze.tradebin.MsgUpdateParams", "authority": s.gov, "params": params}},
		Title:    "Set tradebin " + name,
		Summary:  "e2e: tradebin " + name,
	})
	require.NoError(t, err)
	require.JSONEq(t, string(value), string(s.params(t, 0, "tradebin")[name]), "tradebin %s", name)
}

func (s *upgradeSuite) v830After(t *testing.T, before any) {
	b := before.(v830State)

	// module versions: the ibc-go v10 migrations, the rewards v5 -> v6
	// trading reward countdown reset and the tradebin v4 -> v5
	// order book queue removal ran, everything else as before. x/upgrade never deletes a version entry, so the removed
	// capability, feeibc, group and nft modules keep their last versions; their
	// stores are deleted by the store loader and their CLI is gone (checked below)
	versions := s.moduleVersions(t, s.plan)
	t.Logf("module versions before %v, after %v", b.versions, versions)
	for name, want := range upV830Frozen {
		require.Equal(t, want, versions[name], "%s entry frozen, no migration", name)
	}
	require.Equal(t, int64(8), versions["ibc"], "ibc core migrated 6 -> 8")
	require.Equal(t, int64(6), versions["transfer"], "transfer migrated 5 -> 6")
	require.Equal(t, int64(6), versions["rewards"], "rewards migrated 5 -> 6")
	require.Equal(t, int64(4), versions["tokenfactory"], "tokenfactory migrated 3 -> 4")
	require.Equal(t, int64(5), versions["tradebin"], "tradebin migrated 4 -> 5")
	require.Equal(t, int64(5), versions["burner"], "burner migrated 4 -> 5")
	require.Equal(t, int64(1), versions["dao"], "the new dao module starts at version 1")
	require.Equal(t, int64(1), versions["guardian"], "the new guardian module starts at version 1")
	require.Equal(t, int64(2), versions["ratelimit"], "the new rate-limiting module starts at its consensus version 2")
	for name, v := range b.versions {
		switch name {
		case "ibc", "transfer", "rewards", "tokenfactory", "tradebin", "burner":
			continue
		}
		require.Equal(t, v, versions[name], "%s module version unchanged", name)
	}
	require.False(t, s.supported(t, "ibc-fee", "packets"), "the fee module is gone from the CLI")
	require.False(t, s.supported(t, "group", "groups"), "x/group is gone from the CLI")
	require.False(t, s.supported(t, "nft", "classes"), "x/nft is gone from the CLI")
	// both removed modules' addresses refuse funds. v8.2.0 never blocked the
	// feeibc account, so that check is after the upgrade only
	s.requireAccountBlocked(t, "nft")
	s.requireAccountBlocked(t, "feeibc")

	// the store loader deleted the four stores: a raw query fails with the
	// multistore's own error, while a kept store (ibc) still answers
	for _, store := range upV830Deleted {
		res, err := helpers.StoreQuery(s.ctx, s.bze, store, 0)
		require.NoError(t, err)
		require.NotZero(t, res.Code, "the %s store is gone after the upgrade", store)
		require.Contains(t, res.Log, "no such store: "+store, "the %s store is gone after the upgrade", store)
	}
	res, err := helpers.StoreQuery(s.ctx, s.bze, "ibc", 0)
	require.NoError(t, err)
	require.Zero(t, res.Code, "the ibc store still answers: %s", res.Log)

	// the channel opened before the upgrade is still open on both ends
	s.ibc.requireChannelOpen(t, s.ibc.main)

	// the transfer migration turned the voucher's denom trace into a denom
	denom := query[struct {
		Denom struct {
			Base  string `json:"base"`
			Trace []struct {
				PortID    string `json:"port_id"`
				ChannelID string `json:"channel_id"`
			} `json:"trace"`
		} `json:"denom"`
	}](t, s, 0, "ibc-transfer", "denom", b.voucher).Denom
	require.Equal(t, chain.SimdDenom, denom.Base, "voucher base denom")
	require.Len(t, denom.Trace, 1, "voucher trace")
	require.Equal(t, chain.TransferPort, denom.Trace[0].PortID)
	require.Equal(t, s.ibc.main.bze, denom.Trace[0].ChannelID)

	s.v830RateLimits(t)

	// IBC keeps working on the same channel: stake arrives, vouchers leave
	s.ibc.transferIn(t, chain.SimdDenom, upV830In).requireAccepted(t)
	vouchers := s.ibc.balance(t, s.bze, s.ibc.bzeUser, b.voucher)
	out, err := helpers.SendIbc(s.ctx, s.bze, s.ibc.bzeUser, s.ibc.main.bze, s.ibc.simdUser.FormattedAddress(), sdk.NewInt64Coin(b.voucher, upV830Out))
	require.NoError(t, err)
	_, err = helpers.WaitForRecv(s.ctx, s.ibc.simd, s.ibc.main.simd, out.Sequence)
	require.NoError(t, err)
	_, err = helpers.WaitForAck(s.ctx, s.bze, out)
	require.NoError(t, err)
	require.Equal(t, vouchers.SubRaw(upV830Out), s.ibc.balance(t, s.bze, s.ibc.bzeUser, b.voucher), "stake vouchers left bze")

	// the ICA host still answers
	require.True(t, s.supported(t, "interchain-accounts", "host", "params"), "ICA host params")

	s.v830MintableFlags(t, b)
	s.v830PoolPriceAverages(t)
	s.v830LpMetadata(t)
	s.v830PrizeAmounts(t, b)
	s.v830QueueRefunded(t, b.queue)
	s.v830PriceLevelOwners(t)
	s.v830OwnerPriceIndex(t, b.queue)

	s.v830BurnerParams(t, b)
	s.v830DaoParams(t)
	s.v830DaoAccount(t, b)
	s.v830TradingReward(t, b)

	// the sweep left txfeecollector_burner empty (step 4 checked the moves),
	// and its retired address still refuses funds
	s.requireAccountBlocked(t, upV830BurnerFees)
	require.True(t, s.balances(t, 0, s.accounts[upV830BurnerFees]).IsZero(), "%s stays empty", upV830BurnerFees)
}

// v830BurnerParams checks the burner v5 migration: the two IBC move params
// at their defaults, the burning interval as v8.2.0 left it.
func (s *upgradeSuite) v830BurnerParams(t *testing.T, b v830State) {
	res := query[struct {
		Params struct {
			PeriodicBurningWeeks   helpers.Int64 `json:"periodic_burning_weeks"`
			IbcMoveMaxReserveRatio string        `json:"ibc_move_max_reserve_ratio"`
			IbcMoveCooldownBlocks  helpers.Int64 `json:"ibc_move_cooldown_blocks"`
		} `json:"params"`
	}](t, s, 0, "burner", "params").Params
	require.Equal(t, b.burningWeeks, int64(res.PeriodicBurningWeeks), "periodic_burning_weeks unchanged")
	ratio, err := helpers.ParseDec(res.IbcMoveMaxReserveRatio)
	require.NoError(t, err)
	require.Equal(t, sdkmath.LegacyMustNewDecFromStr("0.03").String(), ratio.String(), "ibc_move_max_reserve_ratio default")
	require.Equal(t, int64(1000), int64(res.IbcMoveCooldownBlocks), "ibc_move_cooldown_blocks default")
}

// v830DaoParams checks x/dao holds exactly its default params. The CLI
// prints durations as seconds ("3600s"), compared as Go durations.
func (s *upgradeSuite) v830DaoParams(t *testing.T) {
	got := query[struct {
		Params daoParams `json:"params"`
	}](t, s, 0, "dao", "params").Params
	for _, d := range []*string{&got.MinVotingPeriod, &got.MaxVotingPeriod, &got.ExecutionWindow, &got.MinExpediteDelay} {
		v, err := time.ParseDuration(*d)
		require.NoError(t, err)
		*d = v.String()
	}
	require.Equal(t, mustJSON(upV830DaoParams), mustJSON(got), "x/dao default params")
}

// v830DaoAccount checks the handler turned the plain account v8.2.0 left at
// the dao module address into the dao module account in place (same address,
// account number and sequence, no permissions, the balance kept: step 4), that
// the address now refuses funds, and that a DAO proposal's deposit goes into
// the escrow, which needs that module account.
func (s *upgradeSuite) v830DaoAccount(t *testing.T, b v830State) {
	addr := s.accounts[upV830DaoName]
	acc, found := s.account(t, addr)
	require.True(t, found, "account at the dao module address")
	require.Equal(t, upAccount{
		Type: "/cosmos.auth.v1beta1.ModuleAccount", Address: addr, Number: b.dao.Number, Sequence: b.dao.Sequence,
		Name: "dao", Permissions: []string{},
	}, acc, "the plain account became the dao module account in place")
	squat := sdk.NewCoins(sdk.NewInt64Coin(chain.Denom, upV830DaoSquat))
	require.Equal(t, squat.String(), s.balances(t, 0, addr).String(), "the dao module account keeps the coins sent on v8.2.0")
	s.requireAccountBlocked(t, "dao")

	// a static DAO of admin alone, with a deposit; the dao params are the
	// defaults, so the periods are at least min_voting_period (1 hour)
	cfg := map[string]any{
		"min_quorum": "0.5", "threshold": "0.5", "voting_period": "7200s",
		"allow_expedite": false, "expedited_period": "3600s", "expedite_quorum": "0.6", "expedite_threshold": "0.6",
		"open_submission": false, "deposit_refund_policy": "ALWAYS", "cost_destination": "BURN", "kept_deposit_destination": "BURN",
		"proposal_deposit": map[string]string{"denom": chain.Denom, "amount": strconv.Itoa(upV830DaoDeposit)},
	}
	admin := s.admin.FormattedAddress()
	res := s.exec(t, s.admin, "dao", "create-dao", "static-list", "upgrade dao", mustJSON(cfg), "--members", admin)
	created := helpers.TxEvents(res, "bze.dao.EventDaoCreated")
	require.Len(t, created, 1, "EventDaoCreated")
	treasury := created[0].Attributes["address"]
	require.NotEmpty(t, treasury)

	escrow := s.balance(t, addr, chain.Denom)
	res = s.exec(t, s.admin, "dao", "submit-proposal", created[0].Attributes["id"], "after the upgrade",
		msgArgs(bankSend(treasury, admin, sdk.NewCoins(sdk.NewInt64Coin(chain.Denom, 1))))[0])
	submitted := helpers.TxEvents(res, "bze.dao.EventProposalSubmitted")
	require.Len(t, submitted, 1, "EventProposalSubmitted")
	got, err := helpers.Transferred(helpers.TxEvents(res, "transfer"), admin, addr, chain.Denom)
	require.NoError(t, err)
	require.Equal(t, sdkmath.NewInt(upV830DaoDeposit), got, "the deposit goes into the dao escrow")
	require.Equal(t, escrow.AddRaw(upV830DaoDeposit), s.balance(t, addr, chain.Denom), "the escrow holds the coins sent on v8.2.0 and the deposit")

	// the proposer cancels: the ALWAYS policy refunds the deposit, paid out of
	// the converted module account while it still holds the coins sent on
	// v8.2.0, which stay where they are
	pid := submitted[0].Attributes["id"]
	adminBefore := s.balance(t, admin, chain.Denom)
	res = s.exec(t, s.admin, "dao", "cancel-proposal", pid)
	cancelled := helpers.TxEvents(res, "bze.dao.EventProposalCancelled")
	require.Len(t, cancelled, 1, "EventProposalCancelled")
	require.Equal(t, pid, cancelled[0].Attributes["id"])
	got, err = helpers.Transferred(helpers.TxEvents(res, "transfer"), addr, admin, chain.Denom)
	require.NoError(t, err)
	require.Equal(t, sdkmath.NewInt(upV830DaoDeposit), got, "the deposit is refunded from the dao escrow")
	require.Equal(t, squat.String(), s.balances(t, 0, addr).String(), "the escrow is back to exactly the coins sent on v8.2.0")
	fee, err := helpers.TxFee(res, chain.Denom)
	require.NoError(t, err)
	require.Equal(t, adminBefore.AddRaw(upV830DaoDeposit).Sub(fee), s.balance(t, admin, chain.Denom), "the proposer gets the deposit back and pays only the fee")
	status := query[struct {
		Proposal struct {
			Status string `json:"status"`
		} `json:"proposal"`
	}](t, s, 0, "dao", "proposal", pid).Proposal.Status
	require.Equal(t, "CANCELLED", status)
}

// upAccount is an x/auth account as `q auth account` prints it.
type upAccount struct {
	Type             string
	Address          string
	Number, Sequence int64
	HasPubKey        bool
	// Name and Permissions are a module account's
	Name        string
	Permissions []string
}

// account reads the account at addr; found is false when there is none. The
// CLI prints the account either as a proto JSON Any ("@type" beside the
// fields) or in amino JSON ("type" and "value"); both are read.
func (s *upgradeSuite) account(t *testing.T, addr string) (upAccount, bool) {
	t.Helper()
	res, err := helpers.Query[struct {
		Account json.RawMessage `json:"account"`
	}](s.ctx, s.bze, "auth", "account", addr)
	if err != nil && strings.Contains(err.Error(), "not found") {
		return upAccount{}, false
	}
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(res.Account, &fields))
	var typ string
	if raw, ok := fields["@type"]; ok {
		require.NoError(t, json.Unmarshal(raw, &typ))
	} else {
		require.NoError(t, json.Unmarshal(fields["type"], &typ))
		value := fields["value"]
		fields = nil
		require.NoError(t, json.Unmarshal(value, &fields))
	}
	if proto, ok := map[string]string{
		"cosmos-sdk/BaseAccount":   "/cosmos.auth.v1beta1.BaseAccount",
		"cosmos-sdk/ModuleAccount": "/cosmos.auth.v1beta1.ModuleAccount",
	}[typ]; ok {
		typ = proto
	}
	var base struct {
		Address       string          `json:"address"`
		AccountNumber helpers.Int64   `json:"account_number"`
		Sequence      helpers.Int64   `json:"sequence"`
		PubKey        json.RawMessage `json:"pub_key"`
	}
	acc := upAccount{Type: typ}
	if raw, ok := fields["base_account"]; ok {
		require.NoError(t, json.Unmarshal(raw, &base))
	} else {
		bz, err := json.Marshal(fields)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(bz, &base))
	}
	// a module account's name and permissions sit beside base_account in the
	// proto JSON, and beside the flattened base fields in the "type"/"value"
	// form the CLI prints (the module account's own JSON encoding)
	if typ == "/cosmos.auth.v1beta1.ModuleAccount" {
		if raw, ok := fields["name"]; ok {
			require.NoError(t, json.Unmarshal(raw, &acc.Name))
		}
		if raw, ok := fields["permissions"]; ok {
			require.NoError(t, json.Unmarshal(raw, &acc.Permissions))
		}
		if acc.Permissions == nil {
			acc.Permissions = []string{}
		}
	}
	acc.Address, acc.Number, acc.Sequence = base.Address, int64(base.AccountNumber), int64(base.Sequence)
	acc.HasPubKey = len(base.PubKey) > 0 && string(base.PubKey) != "null"
	return acc, true
}

// v830PoolPriceAverages checks the tradebin v5 migration's pool price
// guard: the three new params at their defaults, and one moving average
// record per pool, seeded in the upgrade block with the pool's price as the
// last block of the previous release left it.
func (s *upgradeSuite) v830PoolPriceAverages(t *testing.T) {
	params, err := helpers.QueryPriceDriftParams(s.ctx, s.bze)
	require.NoError(t, err)
	require.EqualValues(t, 20, params.HalfLifeBlocks, "poolPriceHalfLifeBlocks default")
	require.Equal(t, sdkmath.LegacyMustNewDecFromStr("0.1").String(), params.FeeMaxDrift.String(), "feeMaxPriceDrift default")
	require.Equal(t, sdkmath.LegacyMustNewDecFromStr("0.03").String(), params.ModuleMaxDrift.String(), "moduleMaxPriceDrift default")

	pools := s.pools(t, s.plan)
	require.NotEmpty(t, pools)
	for _, p := range pools {
		avg, err := helpers.QueryPoolPriceAverageAt(s.ctx, s.bze, p.ID, s.plan)
		require.NoError(t, err, "pool %s has a moving average record", p.ID)
		require.Equal(t, s.plan, avg.LastHeight, "pool %s average seeded at the upgrade height", p.ID)
		// the migration seeds from the pools as the previous block left them
		price, err := helpers.QueryPoolPriceAt(s.ctx, s.bze, p.ID, s.plan-1)
		require.NoError(t, err)
		require.Equal(t, price.String(), avg.AvgPrice.String(), "pool %s average is its price before the upgrade", p.ID)
	}
	// the record does not exist on v8.2.0
	_, err = helpers.QueryPoolPriceAverageAt(s.ctx, s.bze, pools[0].ID, s.plan-1)
	require.ErrorContains(t, err, "not found", "no pool price average before the upgrade")
}

// v830LpMetadata checks the LP share metadata backfill: every pool's LP
// denom has the name, symbol and description a new pool gets, and keeps its
// base, display and units.
func (s *upgradeSuite) v830LpMetadata(t *testing.T) {
	for _, p := range s.pools(t, 0) {
		before, after := s.lpMetadata(t, s.plan-1, p.LpDenom), s.lpMetadata(t, 0, p.LpDenom)
		want := lpDenomMetadata(p.ID)
		require.Equal(t, want.name, after.Name, "pool %s LP name", p.ID)
		require.Equal(t, want.symbol, after.Symbol, "pool %s LP symbol", p.ID)
		require.Equal(t, want.description, after.Description, "pool %s LP description", p.ID)
		require.Equal(t, before.Base, after.Base, "pool %s LP base", p.ID)
		require.Equal(t, before.Display, after.Display, "pool %s LP display", p.ID)
		require.Equal(t, before.DenomUnits, after.DenomUnits, "pool %s LP units", p.ID)
	}
}

// v830PrizeAmounts checks the staking reward prize amounts are stored in
// canonical form after the upgrade: "+1000" becomes "1000", and the
// reward seeded with a canonical amount is untouched (step 4).
func (s *upgradeSuite) v830PrizeAmounts(t *testing.T, b v830State) {
	get := func(height int64) srInfo {
		return query[struct {
			StakingReward srInfo `json:"staking_reward"`
		}](t, s, height, "rewards", "get-staking-reward", b.plusSR).StakingReward
	}
	require.Equal(t, upV830PlusPrize, get(s.plan-1).PrizeAmount, "before the upgrade")
	after := get(0)
	require.Equal(t, upV830PlusPrizeCanon, after.PrizeAmount, "canonical after the upgrade")
	require.Equal(t, chain.Denom, after.PrizeDenom)
	require.EqualValues(t, upV830PlusDuration, after.Duration)
}

// upLpMetadata is the bank metadata of an LP share denom.
type upLpMetadata struct {
	Name        string `json:"name"`
	Symbol      string `json:"symbol"`
	Description string `json:"description"`
	Base        string `json:"base"`
	Display     string `json:"display"`
	DenomUnits  []struct {
		Denom    string        `json:"denom"`
		Exponent helpers.Int64 `json:"exponent"`
	} `json:"denom_units"`
}

func (s *upgradeSuite) lpMetadata(t *testing.T, height int64, denom string) upLpMetadata {
	t.Helper()
	return query[struct {
		Metadata upLpMetadata `json:"metadata"`
	}](t, s, height, "bank", "denom-metadata", denom).Metadata
}

// upV830Guardian is the guardian the v8.3.0 handler sets (the project lead's
// address, hard-coded because the e2e module does not import the chain).
const upV830Guardian = "bze1jx4x3kn8mlz2s03zdpf2a38x9gl66llvjqdd55"

// v830RateLimits checks the IBC rate limiting the v8.3.0 handler sets up:
// the guardian is the mainnet constant, and of the initial
// rate limits only the ones whose path exists on this network were added.
// The network has one channel, channel-0, which carries ubze: it gets
// the 2% / 2% quota in a 24 h window with an empty flow; every other row of
// the handler's list (other channels, USDC.n) is skipped and logged, not
// added, and the upgrade went on. No blocked denoms.
func (s *upgradeSuite) v830RateLimits(t *testing.T) {
	guardian, err := helpers.QueryGuardian(s.ctx, s.bze)
	require.NoError(t, err)
	require.Equal(t, upV830Guardian, guardian, "the guardian is the mainnet constant")

	limits, err := helpers.QueryRateLimits(s.ctx, s.bze)
	require.NoError(t, err)
	require.Len(t, limits, 1, "only the path that exists on this network was added: %+v", limits)
	rl := limits[0]
	require.Equal(t, chain.Denom, rl.Path.Denom)
	require.Equal(t, "channel-0", rl.Path.ChannelOrClientID)
	require.Equal(t, s.ibc.main.bze, rl.Path.ChannelOrClientID, "channel-0 is the channel of the network")
	require.Equal(t, sdkmath.NewInt(2), rl.Quota.MaxPercentSend)
	require.Equal(t, sdkmath.NewInt(2), rl.Quota.MaxPercentRecv)
	require.EqualValues(t, 24, rl.Quota.DurationHours)
	require.True(t, rl.FlowIs(sdkmath.ZeroInt(), sdkmath.ZeroInt()), "empty flow")
	require.True(t, rl.Flow.ChannelValue.IsPositive(), "channel value is the ubze supply")

	blocked, err := helpers.QueryBlockedDenoms(s.ctx, s.bze)
	require.NoError(t, err)
	require.Empty(t, blocked)
}

// v830MintableFlags checks the tokenfactory 3 -> 4 migration: every
// seeded denom and kept keep their admin and are mintable, renounced is not,
// and kept's admin can still mint it. All of them read the default
// DenomConfig, and kept's admin can set one.
func (s *upgradeSuite) v830MintableFlags(t *testing.T, b v830State) {
	admin := s.admin.FormattedAddress()
	denoms := []string{s.usd, s.abc, s.stk, s.prz, b.kept}
	if s.features.haltedDenoms {
		denoms = append(denoms, s.hlt)
	}
	for _, d := range denoms {
		auth := s.denomAuthority(t, s.plan, d)
		require.Equal(t, admin, auth.Admin, "%s admin", d)
		require.True(t, auth.Mintable, "%s has an admin, so it is mintable", d)
	}
	gone := s.denomAuthority(t, s.plan, b.renounced)
	require.Empty(t, gone.Admin)
	require.False(t, gone.Mintable, "a renounced denom is not mintable")

	supply := s.supply(t, b.kept)
	s.exec(t, s.admin, "tokenfactory", "mint", coinStr(upSmokeMint, b.kept))
	require.Equal(t, supply.AddRaw(upSmokeMint), s.supply(t, b.kept), "the kept denom's admin still mints")

	// DenomConfig has no migration: every existing denom reads as the
	// defaults, and the kept denom's admin can set one
	for _, d := range append(denoms, b.renounced) {
		require.Equal(t, upDenomConfig{TransferFee: "0.000000000000000000", GasSurcharge: "0.000000000000000000"}, s.denomConfig(t, s.plan, d), "%s config", d)
	}
	s.exec(t, s.admin, "tokenfactory", "set-denom-config", b.kept, admin, "0.001", "0.5")
	require.Equal(t, upDenomConfig{CommunityPool: admin, TransferFee: "0.001000000000000000", GasSurcharge: "0.500000000000000000"}, s.denomConfig(t, 0, b.kept))
}

// upDenomConfig is a denom config with normalised decimal rates.
type upDenomConfig struct {
	CommunityPool, TransferFee, GasSurcharge string
}

// denomConfig reads the denom's config at height (0 = latest), whichever form
// the query prints the rates in.
func (s *upgradeSuite) denomConfig(t *testing.T, height int64, denom string) upDenomConfig {
	t.Helper()
	res := query[struct {
		Config struct {
			CommunityPool string `json:"community_pool"`
			TransferFee   string `json:"transfer_fee"`
			GasSurcharge  string `json:"gas_surcharge"`
		} `json:"config"`
	}](t, s, height, "tokenfactory", "denom-config", denom)
	return upDenomConfig{
		CommunityPool: res.Config.CommunityPool,
		TransferFee:   ratio(t, res.Config.TransferFee).String(),
		GasSurcharge:  ratio(t, res.Config.GasSurcharge).String(),
	}
}

type upDenomAuthority struct {
	Admin string `json:"admin"`
	// the query may omit a false flag, which reads as false
	Mintable bool `json:"mintable"`
}

func (s *upgradeSuite) denomAuthority(t *testing.T, height int64, denom string) upDenomAuthority {
	t.Helper()
	return query[struct {
		DenomAuthority upDenomAuthority `json:"denomAuthority"`
	}](t, s, height, "tokenfactory", "denom-authority", denom).DenomAuthority
}

// upAdmins maps each denom of an authorities snapshot to its admin.
func upAdmins(authorities map[string]map[string]any) map[string]any {
	admins := make(map[string]any, len(authorities))
	for denom, auth := range authorities {
		admins[denom] = auth["admin"]
	}
	return admins
}

// upgradeSnapshot is the state that must survive the upgrade, read at one height.
type upgradeSnapshot struct {
	Day, Hour   int64
	Supply      sdk.Coins
	Balances    map[string]sdk.Coins
	Pools       []poolInfo
	LpSupply    map[string]string
	Markets     []map[string]any
	Orders      map[string][]map[string]any
	Authorities map[string]map[string]any
	Metadata    map[string]any
	Branding    *brandingInfo
	Halted      []string
	Rewards     upRewardsState
	// TradebinParams are the tradebin params as the query prints them
	TradebinParams map[string]json.RawMessage
}

// upRewardsState is the rewards state the day payouts move.
type upRewardsState struct {
	SR             srInfo
	SRParticipants map[string][]srParticipant
	Unlocks        []pendingUnlockInfo
	DR             *upDenomReward
}

type upDenomReward struct {
	Reward       denomRewardInfo
	Schedules    []scheduleInfo
	AliceStake   string
	AlicePending sdk.Coins
}

func (s *upgradeSuite) snapshot(t *testing.T, height int64) upgradeSnapshot {
	t.Helper()
	snap := upgradeSnapshot{
		Day:         s.epoch(t, height, "day"),
		Hour:        s.epoch(t, height, "hour"),
		Supply:      s.totalSupply(t, height),
		Balances:    map[string]sdk.Coins{},
		Pools:       s.pools(t, height),
		LpSupply:    map[string]string{},
		Markets:     s.rawList(t, height, "market", "tradebin", "all-markets"),
		Orders:      map[string][]map[string]any{},
		Authorities: map[string]map[string]any{},
		Rewards:     s.rewardsState(t, height),

		TradebinParams: s.params(t, height, "tradebin"),
	}
	for name, addr := range s.accounts {
		snap.Balances[name] = s.balances(t, height, addr)
	}
	for _, p := range snap.Pools {
		snap.LpSupply[p.LpDenom] = snap.Supply.AmountOf(p.LpDenom).String()
	}
	for _, typ := range []string{"buy", "sell"} {
		snap.Orders["aggregated "+typ] = s.rawList(t, height, "list", "tradebin", "market-aggregated-orders", s.market, typ)
	}
	snap.Orders["bob"] = s.rawList(t, height, "list", "tradebin", "user-market-orders", s.bob.FormattedAddress(), s.market)
	denoms := []string{s.usd, s.abc, s.stk, s.prz}
	if s.features.haltedDenoms {
		denoms = append(denoms, s.hlt)
	}
	for _, d := range denoms {
		res := query[struct {
			DenomAuthority map[string]any `json:"denomAuthority"`
		}](t, s, height, "tokenfactory", "denom-authority", d)
		snap.Authorities[d] = res.DenomAuthority
	}
	snap.Metadata = query[struct {
		Metadata map[string]any `json:"metadata"`
	}](t, s, height, "bank", "denom-metadata", s.usd).Metadata
	if s.features.branding {
		snap.Branding = query[struct {
			Branding *brandingInfo `json:"branding"`
		}](t, s, height, "tokenfactory", "denom-branding", s.usd).Branding
		require.NotNil(t, snap.Branding, "usd branding")
	}
	if s.features.haltedDenoms {
		snap.Halted = s.haltedDenoms(t, height)
	}
	return snap
}

func (s *upgradeSuite) rewardsState(t *testing.T, height int64) upRewardsState {
	t.Helper()
	st := upRewardsState{
		SR:             s.stakingReward(t, height),
		SRParticipants: map[string][]srParticipant{},
		Unlocks: query[struct {
			List []pendingUnlockInfo `json:"list"`
		}](t, s, height, "rewards", "all-pending-unlock-participants").List,
	}
	for name, user := range map[string]ibc.Wallet{"alice": s.alice, "bob": s.bob} {
		st.SRParticipants[name] = query[struct {
			List []srParticipant `json:"list"`
		}](t, s, height, "rewards", "staking-reward-participant", user.FormattedAddress()).List
	}
	if s.drActive {
		dr := s.denomReward(t, height)
		st.DR = &dr
	}
	return st
}

func (s *upgradeSuite) denomReward(t *testing.T, height int64) upDenomReward {
	t.Helper()
	p := query[struct {
		Participant struct {
			Amount string `json:"amount"`
		} `json:"participant"`
		Pending sdk.Coins `json:"pending"`
	}](t, s, height, "rewards", "denom-reward-participant", s.alice.FormattedAddress(), s.stk)
	return upDenomReward{
		Reward: query[struct {
			DenomReward denomRewardInfo `json:"denom_reward"`
		}](t, s, height, "rewards", "denom-reward", s.stk).DenomReward,
		Schedules: query[struct {
			List []scheduleInfo `json:"list"`
		}](t, s, height, "rewards", "denom-reward-schedules", s.stk).List,
		AliceStake:   p.Participant.Amount,
		AlicePending: sdk.NewCoins(p.Pending...),
	}
}

// srPending is what the user can claim from the staking reward: stake × (S − S0).
func (s *upgradeSuite) srPending(t *testing.T, height int64, user ibc.Wallet) sdkmath.Int {
	t.Helper()
	sr := s.stakingReward(t, height)
	for _, p := range query[struct {
		List []srParticipant `json:"list"`
	}](t, s, height, "rewards", "staking-reward-participant", user.FormattedAddress()).List {
		if p.RewardID == s.srID {
			delta := new(big.Int).Sub(decScaled(t, sr.DistributedStake), decScaled(t, p.JoinedAt))
			return sdkmath.NewInt(mulFloor(parseInt(p.Amount).Int64(), delta))
		}
	}
	t.Fatalf("%s does not stake in reward %s", user.KeyName(), s.srID)
	return sdkmath.Int{}
}

func (s *upgradeSuite) stakingReward(t *testing.T, height int64) srInfo {
	t.Helper()
	return query[struct {
		StakingReward srInfo `json:"staking_reward"`
	}](t, s, height, "rewards", "get-staking-reward", s.srID).StakingReward
}

func (s *upgradeSuite) allStakingRewards(t *testing.T) []srInfo {
	t.Helper()
	return query[struct {
		List []srInfo `json:"list"`
	}](t, s, 0, "rewards", "all-staking-rewards").List
}

func (s *upgradeSuite) unlockIndex() string {
	return fmt.Sprintf("%d/%s/%s", s.unlockAt, s.srID, s.bob.FormattedAddress())
}

func (s *upgradeSuite) pendingUnlock(t *testing.T, height int64, index string) (pendingUnlockInfo, bool) {
	t.Helper()
	for _, e := range s.rewardsState(t, height).Unlocks {
		if e.Index == index {
			return e, true
		}
	}
	return pendingUnlockInfo{}, false
}

func (s *upgradeSuite) userOrders(t *testing.T, height int64, user ibc.Wallet) []haltOrder {
	t.Helper()
	return query[struct {
		List []haltOrder `json:"list"`
	}](t, s, height, "tradebin", "user-market-orders", user.FormattedAddress(), s.market).List
}

func (s *upgradeSuite) pools(t *testing.T, height int64) []poolInfo {
	t.Helper()
	return query[struct {
		List []poolInfo `json:"list"`
	}](t, s, height, "tradebin", "all-liquidity-pools").List
}

func (s *upgradeSuite) pool(t *testing.T, height int64, id string) poolInfo {
	t.Helper()
	for _, p := range s.pools(t, height) {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("pool %s not found", id)
	return poolInfo{}
}

func (s *upgradeSuite) haltedDenoms(t *testing.T, height int64) []string {
	t.Helper()
	return query[struct {
		Denoms []string `json:"denoms"`
	}](t, s, height, "tradebin", "halted-denoms").Denoms
}

func (s *upgradeSuite) totalSupply(t *testing.T, height int64) sdk.Coins {
	t.Helper()
	res := query[struct {
		Supply     sdk.Coins `json:"supply"`
		Pagination struct {
			NextKey *string `json:"next_key"`
		} `json:"pagination"`
	}](t, s, height, "bank", "total-supply")
	require.True(t, res.Pagination.NextKey == nil || *res.Pagination.NextKey == "", "the supply has more than one page")
	return sdk.NewCoins(res.Supply...)
}

func (s *upgradeSuite) balances(t *testing.T, height int64, addr string) sdk.Coins {
	t.Helper()
	return sdk.NewCoins(query[struct {
		Balances sdk.Coins `json:"balances"`
	}](t, s, height, "bank", "balances", addr).Balances...)
}

func (s *upgradeSuite) moduleVersions(t *testing.T, height int64) map[string]int64 {
	t.Helper()
	res := query[struct {
		ModuleVersions []struct {
			Name    string        `json:"name"`
			Version helpers.Int64 `json:"version"`
		} `json:"module_versions"`
	}](t, s, height, "upgrade", "module-versions")
	out := map[string]int64{}
	for _, m := range res.ModuleVersions {
		out[m.Name] = int64(m.Version)
	}
	require.NotEmpty(t, out, "module versions")
	return out
}

func (s *upgradeSuite) params(t *testing.T, height int64, module string) map[string]json.RawMessage {
	t.Helper()
	return query[struct {
		Params map[string]json.RawMessage `json:"params"`
	}](t, s, height, module, "params").Params
}

func (s *upgradeSuite) epoch(t *testing.T, height int64, identifier string) int64 {
	t.Helper()
	return int64(query[struct {
		CurrentEpoch helpers.Int64 `json:"current_epoch"`
	}](t, s, height, "epochs", "identifier", identifier).CurrentEpoch)
}

// rawList returns the list under key of a query response, as generic JSON
// values so that the previous release's and the candidate's answers compare.
func (s *upgradeSuite) rawList(t *testing.T, height int64, key string, args ...string) []map[string]any {
	t.Helper()
	res := query[map[string]json.RawMessage](t, s, height, args...)
	var list []map[string]any
	if raw, ok := res[key]; ok {
		require.NoError(t, json.Unmarshal(raw, &list), "%v: %s", args, raw)
	}
	return list
}

// query runs a query at height (0: the latest).
func query[T any](t *testing.T, s *upgradeSuite, height int64, args ...string) T {
	t.Helper()
	if height > 0 {
		args = append(args, "--height", strconv.FormatInt(height, 10))
	}
	res, err := helpers.Query[T](s.ctx, s.bze, args...)
	require.NoError(t, err)
	return res
}

// requireAccountBlocked checks that the module address of the named module
// refuses funds: as a blocked module account, or as a blocked address kept
// for a removed module.
func (s *upgradeSuite) requireAccountBlocked(t *testing.T, module string) {
	t.Helper()
	addr, err := sdk.Bech32ifyAddressBytes(chain.Bech32Prefix, authtypes.NewModuleAddress(module))
	require.NoError(t, err)
	res, err := helpers.ExecTxWith(s.ctx, s.bze, s.admin, s.txOpts(), "bank", "send", s.admin.FormattedAddress(), addr, coinStr(1, chain.Denom))
	require.NoError(t, err)
	require.NotZero(t, res.Code, "sending to the %s module address must fail", module)
	require.Contains(t, res.RawLog, addr+" is not allowed to receive funds")
}

// supported reports whether the running release has the query; an unknown
// command means it does not.
func (s *upgradeSuite) supported(t *testing.T, args ...string) bool {
	t.Helper()
	_, err := helpers.Query[json.RawMessage](s.ctx, s.bze, args...)
	if err != nil && (strings.Contains(err.Error(), "unknown command") || strings.Contains(err.Error(), "Available Commands")) {
		return false
	}
	require.NoError(t, err, "query %v", args)
	return true
}

func (s *upgradeSuite) hasParam(t *testing.T, module string, names ...string) bool {
	t.Helper()
	params := s.params(t, 0, module)
	for _, n := range names {
		if _, ok := params[n]; ok {
			return true
		}
	}
	return false
}

func (s *upgradeSuite) appVersion(t *testing.T) string {
	t.Helper()
	v, err := helpers.AppVersion(s.ctx, s.bze)
	require.NoError(t, err)
	require.NotEmpty(t, v)
	return v
}

func (s *upgradeSuite) waitDayTick(t *testing.T) helpers.EpochInfo {
	t.Helper()
	return (&denomRewardsSuite{ctx: s.ctx, bze: s.bze}).waitDayTick(t)
}

func (s *upgradeSuite) txOpts() []helpers.TxOption {
	return []helpers.TxOption{helpers.WithGas(upTxGas)}
}

func (s *upgradeSuite) exec(t *testing.T, user ibc.Wallet, args ...string) helpers.TxResult {
	t.Helper()
	res, err := helpers.ExecTxWith(s.ctx, s.bze, user, s.txOpts(), args...)
	require.NoError(t, err)
	require.Zero(t, res.Code, "tx %v failed: %s", args, res.RawLog)
	return res
}

func (s *upgradeSuite) execMsg(t *testing.T, user ibc.Wallet, msg any) helpers.TxResult {
	t.Helper()
	res, err := helpers.ExecMsgs(s.ctx, s.bze, user, s.txOpts(), msg)
	require.NoError(t, err)
	require.Zero(t, res.Code, "tx %v failed: %s", msg, res.RawLog)
	return res
}

func (s *upgradeSuite) requireEvent(t *testing.T, res helpers.TxResult, typ string, attrs map[string]string) {
	t.Helper()
	require.Len(t, helpers.EventsWith(helpers.TxEvents(res, typ), attrs), 1, "want one %s with %v in tx %s, got %+v", typ, attrs, res.TxHash, helpers.TxEvents(res, typ))
}

func (s *upgradeSuite) txFee(t *testing.T, res helpers.TxResult) sdkmath.Int {
	t.Helper()
	fee, err := helpers.TxFee(res, chain.Denom)
	require.NoError(t, err)
	return fee
}

func (s *upgradeSuite) balance(t *testing.T, addr, denom string) sdkmath.Int {
	t.Helper()
	b, err := helpers.Balance(s.ctx, s.bze, addr, denom)
	require.NoError(t, err)
	return b
}

func (s *upgradeSuite) supply(t *testing.T, denom string) sdkmath.Int {
	t.Helper()
	return s.totalSupply(t, 0).AmountOf(denom)
}
