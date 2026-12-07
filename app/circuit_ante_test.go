package app_test

import (
	"math/rand"

	"cosmossdk.io/math"
	"testing"

	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/x/auth/ante"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	"github.com/stretchr/testify/require"

	"github.com/bze-alphateam/bze/app"
)

const (
	circuitAnteFee     = 1_000
	circuitAnteFunds   = 1_000_000
	circuitAnteRefusal = "tx type not allowed" // x/circuit's ante decorator error
)

// newCircuitAnteApp is the real app with MsgSend disabled by the guardian and
// a signing key holding ubze for fees.
func newCircuitAnteApp(t *testing.T) (*app.App, sdk.Context, daoAnteKey) {
	t.Helper()
	bApp, ctx, _, _ := newCircuitApp(t)
	ctx = ctx.WithBlockHeight(10).WithChainID(daoAnteChainId)
	require.NoError(t, bApp.AccountKeeper.Params.Set(ctx, authtypes.DefaultParams()))

	sender := newDaoAnteKey(bApp, ctx, "circuit_ante_sender")
	funds := sdk.NewCoins(sdk.NewInt64Coin("ubze", circuitAnteFunds))
	require.NoError(t, bApp.BankKeeper.MintCoins(ctx, minttypes.ModuleName, funds))
	require.NoError(t, bApp.BankKeeper.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, sender.addr, funds))

	disableSend(t, bApp, ctx, guardianSigner)
	return bApp, ctx, sender
}

// circuitAnte signs msg with key, paying circuitAnteFee ubze, and runs it
// through the app's ante handler in deliver mode on ctx itself, so whatever a
// decorator writes before a refusal stays visible.
func circuitAnte(t *testing.T, bApp *app.App, ctx sdk.Context, key daoAnteKey, msg sdk.Msg) (sdk.Context, error) {
	t.Helper()
	acc := bApp.AccountKeeper.GetAccount(ctx, key.addr)
	fee := sdk.NewCoins(sdk.NewInt64Coin("ubze", circuitAnteFee))
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), bApp.TxConfig(), []sdk.Msg{msg}, fee, 1_000_000,
		daoAnteChainId, []uint64{key.number}, []uint64{acc.GetSequence()}, key.priv)
	require.NoError(t, err)

	return bApp.AnteHandler()(ctx, tx, false)
}

func circuitAnteState(bApp *app.App, ctx sdk.Context, key daoAnteKey) (sdk.Coin, uint64) {
	return bApp.BankKeeper.GetBalance(ctx, key.addr, "ubze"), bApp.AccountKeeper.GetAccount(ctx, key.addr).GetSequence()
}

// A tx whose message type the guardian disabled is refused by the ante
// handler, before the fee is deducted: the sender keeps the fee and its
// sequence, so the tx never reaches a block.
func TestCircuitAnte_DisabledMsgRefusedBeforeFee(t *testing.T) {
	bApp, ctx, sender := newCircuitAnteApp(t)
	balance, seq := circuitAnteState(bApp, ctx, sender)

	_, err := circuitAnte(t, bApp, ctx, sender, banktypes.NewMsgSend(sender.addr, sdk.AccAddress("circuit_recipient___"), sdk.NewCoins(sdk.NewInt64Coin("ubze", 1))))
	require.ErrorContains(t, err, circuitAnteRefusal)

	gotBalance, gotSeq := circuitAnteState(bApp, ctx, sender)
	require.Equal(t, balance, gotBalance, "no fee was charged")
	require.Equal(t, seq, gotSeq, "the sequence did not move")
}

// The control of the case above: a message type that is not disabled passes
// the same ante handler, which charges the fee and increments the sequence.
func TestCircuitAnte_AllowedMsgPassesAndPaysFee(t *testing.T) {
	bApp, ctx, sender := newCircuitAnteApp(t)
	balance, seq := circuitAnteState(bApp, ctx, sender)
	coins := sdk.NewCoins(sdk.NewInt64Coin("ubze", 1))
	multiSend := &banktypes.MsgMultiSend{
		Inputs:  []banktypes.Input{{Address: sender.addr.String(), Coins: coins}},
		Outputs: []banktypes.Output{{Address: sdk.AccAddress("circuit_recipient___").String(), Coins: coins}},
	}

	_, err := circuitAnte(t, bApp, ctx, sender, multiSend)
	require.NoError(t, err)

	gotBalance, gotSeq := circuitAnteState(bApp, ctx, sender)
	require.Equal(t, balance.SubAmount(math.NewInt(circuitAnteFee)), gotBalance, "the fee was charged")
	require.Equal(t, seq+1, gotSeq)
}

// The ante handler checks a tx's top-level messages only. A disabled message
// nested in an authz MsgExec passes it and is refused by the message router,
// which checks the same disable list for every dispatched message.
func TestCircuitAnte_NestedDisabledMsgRefusedByRouter(t *testing.T) {
	bApp, ctx, sender := newCircuitAnteApp(t)
	send := banktypes.NewMsgSend(sender.addr, sdk.AccAddress("circuit_recipient___"), sdk.NewCoins(sdk.NewInt64Coin("ubze", 1)))
	exec := authz.NewMsgExec(sender.addr, []sdk.Msg{send})

	txCtx, err := circuitAnte(t, bApp, ctx, sender, &exec)
	require.NoError(t, err)
	require.ErrorContains(t, handle(bApp, txCtx, &exec), circuitRefusalMsg)
}

// The ante builder requires the circuit keeper, like the other keepers.
func TestCircuitAnte_BuilderRequiresCircuitKeeper(t *testing.T) {
	bApp, _, _, _ := newCircuitApp(t)
	options := ante.HandlerOptions{
		AccountKeeper:   bApp.AccountKeeper,
		BankKeeper:      bApp.BankKeeper,
		SignModeHandler: bApp.TxConfig().SignModeHandler(),
	}

	_, err := app.NewAnteHandler(options, app.AnteHandlerOptions{TradeKeeper: bApp.TradebinKeeper})
	require.ErrorIs(t, err, sdkerrors.ErrLogic)
	require.ErrorContains(t, err, "circuit keeper is required")
}
