package amino_test

import (
	"bytes"
	"testing"
	"time"

	"cosmossdk.io/math"
	circuittypes "cosmossdk.io/x/circuit/types"
	feegrant "cosmossdk.io/x/feegrant"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	govv1beta1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1beta1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	gogoproto "github.com/cosmos/gogoproto/proto"
	ratelimittypes "github.com/cosmos/ibc-apps/modules/rate-limiting/v10/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v10/modules/apps/transfer/types"
	clienttypes "github.com/cosmos/ibc-go/v10/modules/core/02-client/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/bze-alphateam/bze/app"
	cointrunktypes "github.com/bze-alphateam/bze/x/cointrunk/types"
	daotypes "github.com/bze-alphateam/bze/x/dao/types"
	guardiantypes "github.com/bze-alphateam/bze/x/guardian/types"
	tokenfactorytypes "github.com/bze-alphateam/bze/x/tokenfactory/types"
	tradebintypes "github.com/bze-alphateam/bze/x/tradebin/types"
)

type handCase struct {
	name string
	msg  sdk.Msg
}

var aminoFixedTime = time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)

func aminoGov() string { return authtypes.NewModuleAddress(govtypes.ModuleName).String() }

func aminoCoins(amounts ...int64) sdk.Coins {
	denoms := []string{"ubze", "factory/" + aminoAddr(0) + "/token", "ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2"}
	coins := sdk.Coins{}
	for i, a := range amounts {
		coins = coins.Add(sdk.NewInt64Coin(denoms[i], a))
	}

	return coins
}

func aminoNestedSend() *banktypes.MsgSend {
	return &banktypes.MsgSend{FromAddress: aminoAddr(0), ToAddress: aminoAddr(1), Amount: aminoCoins(1_000_000)}
}

// handInputs are the hand-written cases: realistic values for the BZE messages that have
// known amino pitfalls, and every cosmos/ibc message the dapps sign or pack in proposals.
// Each one is gogoproto canonical; a "/sparse" twin is added when dropping the empty
// non-nullable sub-messages changes the protobuf bytes.
func handInputs(t *testing.T, bApp *app.App) []aminoInput {
	t.Helper()
	var inputs []aminoInput
	cases := append(bzeHandCases(t), cosmosHandCases(t)...)
	cases = append(cases, nestedSparseCases(t, bApp)...)
	for _, c := range cases {
		typeURL := sdk.MsgTypeURL(c.msg)
		name := typeURL[1:] + "/" + c.name
		canonical, err := gogoproto.Marshal(c.msg)
		require.NoError(t, err, name)
		inputs = append(inputs, aminoInput{name: name, typeURL: typeURL, value: canonical})

		sparse := sparseBytes(t, bApp, typeURL, canonical)
		if !bytes.Equal(sparse, canonical) {
			inputs = append(inputs, aminoInput{name: name + "/sparse", typeURL: typeURL, value: sparse})
		}
	}

	return inputs
}

// sparseBytes re-encodes bz without the zero values gogoproto writes for non-nullable
// fields: "0" decimals and integers of a customtype and sub-messages left empty. That is
// what a proto3 encoder writes when such fields are left unset.
func sparseBytes(t *testing.T, bApp *app.App, typeURL string, bz []byte) []byte {
	t.Helper()
	desc, err := bApp.InterfaceRegistry().FindDescriptorByName(protoreflect.FullName(typeURL[1:]))
	require.NoError(t, err)
	msg := dynamicpb.NewMessage(desc.(protoreflect.MessageDescriptor))
	require.NoError(t, proto.Unmarshal(bz, msg))
	dropEmpty(msg)
	out, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	require.NoError(t, err)

	return out
}

// dropEmpty clears "0" customtype strings and empty singular sub-messages, and reports
// whether msg is itself empty.
func dropEmpty(msg protoreflect.Message) bool {
	msg.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case !fd.IsList() && fd.Kind() == protoreflect.StringKind:
			if v.String() == "0" && gogoCustomType(msg.Descriptor().FullName(), fd.Name()) != "" {
				msg.Clear(fd)
			}
		case fd.IsList() && fd.Kind() == protoreflect.MessageKind:
			for i := 0; i < v.List().Len(); i++ {
				dropEmpty(v.List().Get(i).Message())
			}
		case !fd.IsList() && !fd.IsMap() && fd.Kind() == protoreflect.MessageKind:
			if dropEmpty(v.Message()) {
				msg.Clear(fd)
			}
		}
		return true
	})
	empty := true
	msg.Range(func(protoreflect.FieldDescriptor, protoreflect.Value) bool {
		empty = false
		return false
	})

	return empty
}

func bzeHandCases(t *testing.T) []handCase {
	t.Helper()
	denom := "factory/" + aminoAddr(0) + "/token"
	tighten0 := &guardiantypes.MsgTightenRateLimit{Signer: aminoGov(), Denom: "ubze", ChannelId: "channel-0", MaxPercentSend: math.ZeroInt(), MaxPercentRecv: math.ZeroInt()}
	nested := []sdk.Msg{
		&tokenfactorytypes.MsgMint{Creator: aminoAddr(2), Coins: "1000" + denom},
		&banktypes.MsgSend{FromAddress: aminoAddr(2), ToAddress: aminoAddr(1), Amount: aminoCoins(40)},
		&guardiantypes.MsgTightenRateLimit{Signer: aminoAddr(2), Denom: "ubze", ChannelId: "channel-0", MaxPercentSend: math.ZeroInt(), MaxPercentRecv: math.ZeroInt()},
	}
	submit, err := daotypes.NewMsgSubmitProposal(aminoAddr(0), 1, "Mint & pay <team>", "Mint, pay the team, stop transfers.", nested, false)
	require.NoError(t, err)
	submitExpedited, err := daotypes.NewMsgSubmitProposal(aminoAddr(0), 18_446_744_073_709_551_615, "", "", nested[1:2], true)
	require.NoError(t, err)
	adminExec, err := daotypes.NewMsgAdminExecute(aminoAddr(0), 3, nested)
	require.NoError(t, err)
	adminNestedDao, err := daotypes.NewMsgAdminExecute(aminoAddr(0), 3, []sdk.Msg{
		&daotypes.MsgVote{Voter: aminoAddr(2), ProposalId: 9, Option: daotypes.VoteOption_VOTE_OPTION_UNSPECIFIED},
		&daotypes.MsgUpdateDaoConfig{Authority: aminoAddr(2), DaoId: 3, Config: zeroEnumDaoConfig()},
	})
	require.NoError(t, err)

	return []handCase{
		{"fee_0.01_surcharge_zero", tokenfactorytypes.NewMsgSetDenomConfig(aminoAddr(0), denom, "", math.LegacyMustNewDecFromStr("0.01"), math.LegacyZeroDec())},
		{"fee_many_digits", tokenfactorytypes.NewMsgSetDenomConfig(aminoAddr(0), denom, aminoAddr(1), math.LegacyMustNewDecFromStr("0.123456789012345678"), math.LegacyMustNewDecFromStr("0.5"))},
		{"quotas_0", tighten0},
		{"quotas_5_1", &guardiantypes.MsgTightenRateLimit{Signer: aminoAddr(0), Denom: denom, ChannelId: "channel-12", MaxPercentSend: math.NewInt(5), MaxPercentRecv: math.NewInt(1)}},
		{"nested_bze_bank_guardian", submit},
		{"expedited_empty_title", submitExpedited},
		{"nested_bze_bank_guardian", adminExec},
		{"nested_dao_zero_enums", adminNestedDao},
		{"static_list_zero_enums", &daotypes.MsgCreateDao{
			Creator: aminoAddr(0), Type: daotypes.DaoType_DAO_TYPE_STATIC_LIST, Name: "builders",
			Config: zeroEnumDaoConfig(), Members: []string{aminoAddr(1), aminoAddr(2)},
		}},
		{"stake_all_set", &daotypes.MsgCreateDao{
			Creator: aminoAddr(0), Admin: aminoAddr(1), Type: daotypes.DaoType_DAO_TYPE_STAKE, Name: "stakers",
			Description: "Ünïcode & <html> \"quotes\"",
			Config: daotypes.DaoConfig{
				MinQuorum: math.LegacyMustNewDecFromStr("0.334"), Threshold: math.LegacyMustNewDecFromStr("0.5"),
				VotingPeriod: 72 * time.Hour, AllowExpedite: true, ExpeditedPeriod: 90 * time.Minute,
				ExpediteQuorum: math.LegacyMustNewDecFromStr("0.666666666666666667"), ExpediteThreshold: math.LegacyOneDec(),
				OpenSubmission: true, ProposalCost: &sdk.Coin{Denom: "ubze", Amount: math.NewInt(100)},
				ProposalDeposit:     &sdk.Coin{Denom: "ubze", Amount: math.ZeroInt()},
				DepositRefundPolicy: daotypes.DepositRefundPolicy_NEVER, CostDestination: daotypes.FundsDestination_TREASURY,
				KeptDepositDestination: daotypes.FundsDestination_TREASURY,
			},
			Electorate: &daotypes.StakeElectorate{SrIds: []string{"1", "2"}, DrDenom: denom},
		}},
		{"zero_enums_false_bools", &daotypes.MsgUpdateDaoConfig{Authority: aminoAddr(0), DaoId: 1, Config: zeroEnumDaoConfig()}},
		{"unspecified", &daotypes.MsgVote{Voter: aminoAddr(0), ProposalId: 1, Option: daotypes.VoteOption_VOTE_OPTION_UNSPECIFIED}},
		{"yes", &daotypes.MsgVote{Voter: aminoAddr(0), ProposalId: 1, Option: daotypes.VoteOption_YES}},
		{"escaped_chars", &cointrunktypes.MsgAddArticle{
			Publisher: aminoAddr(0), Title: "BZE & friends: <v8.3> \"launch\" — ünïcode ✓",
			Url: "https://example.com/a?b=1&c=<2>", Picture: "https://example.com/p.png?x=1&y=2",
		}},
		{"two_denoms", &tradebintypes.MsgUnhaltDenoms{Authority: aminoGov(), Denoms: []string{"ubze", denom}}},
	}
}

// zeroEnumDaoConfig has every enum at 0, every bool false and no optional coin.
func zeroEnumDaoConfig() daotypes.DaoConfig {
	return daotypes.DaoConfig{
		MinQuorum:         math.LegacyMustNewDecFromStr("0.4"),
		Threshold:         math.LegacyMustNewDecFromStr("0.5"),
		VotingPeriod:      72 * time.Hour,
		ExpeditedPeriod:   24 * time.Hour,
		ExpediteQuorum:    math.LegacyMustNewDecFromStr("0.4"),
		ExpediteThreshold: math.LegacyMustNewDecFromStr("0.5"),
	}
}

func cosmosHandCases(t *testing.T) []handCase {
	t.Helper()
	val0, val1 := aminoValoper(0), aminoValoper(1)
	gov := aminoGov()
	pack := func(m gogoproto.Message) *codectypes.Any {
		a, err := codectypes.NewAnyWithValue(m)
		require.NoError(t, err)
		return a
	}
	rate := math.LegacyMustNewDecFromStr("0.05")
	minSelf := math.NewInt(1_000_000)
	pubKey := &ed25519.PubKey{Key: bytes.Repeat([]byte{0x42}, 32)}
	expiration := aminoFixedTime
	basic := &feegrant.BasicAllowance{SpendLimit: aminoCoins(5_000_000), Expiration: &expiration}

	proposal := func(msgs []sdk.Msg, deposit sdk.Coins, expedited bool) *govv1.MsgSubmitProposal {
		m, err := govv1.NewMsgSubmitProposal(msgs, deposit, aminoAddr(0), "ipfs://meta", "Proposal & <title>", "Summary.", expedited)
		require.NoError(t, err)
		return m
	}
	legacy, err := govv1.NewLegacyContent(govv1beta1.NewTextProposal("Text title", "Text description"), gov)
	require.NoError(t, err)
	stakingParams := stakingtypes.DefaultParams()
	stakingParams.BondDenom = "ubze"
	upgrade := &upgradetypes.MsgSoftwareUpgrade{Authority: gov, Plan: upgradetypes.Plan{Name: "v8.4.0", Height: 12_345_678, Info: `{"binaries":{}}`}}
	resetCircuit := &circuittypes.MsgResetCircuitBreaker{Authority: gov, MsgTypeUrls: []string{"/cosmos.bank.v1beta1.MsgSend"}}
	updateRateLimit := &ratelimittypes.MsgUpdateRateLimit{Authority: gov, Denom: "ubze", ChannelOrClientId: "channel-0", MaxPercentSend: math.NewInt(10), MaxPercentRecv: math.NewInt(0), DurationHours: 24}
	spend := &distrtypes.MsgCommunityPoolSpend{Authority: gov, Recipient: aminoAddr(1), Amount: aminoCoins(42)}
	grantGeneric := func(exp *time.Time) *authz.MsgGrant {
		m, err := authz.NewMsgGrant(sdk.MustAccAddressFromBech32(aminoAddr(0)), sdk.MustAccAddressFromBech32(aminoAddr(1)), authz.NewGenericAuthorization("/bze.tradebin.MsgCreateOrder"), exp)
		require.NoError(t, err)
		return m
	}
	exec := authz.NewMsgExec(sdk.MustAccAddressFromBech32(aminoAddr(1)), []sdk.Msg{
		aminoNestedSend(),
		&stakingtypes.MsgDelegate{DelegatorAddress: aminoAddr(0), ValidatorAddress: val0, Amount: sdk.NewInt64Coin("ubze", 5)},
	})
	grantAllowance := func(a feegrant.FeeAllowanceI) *feegrant.MsgGrantAllowance {
		m, err := feegrant.NewMsgGrantAllowance(a, sdk.MustAccAddressFromBech32(aminoAddr(0)), sdk.MustAccAddressFromBech32(aminoAddr(1)))
		require.NoError(t, err)
		return m
	}
	allowed, err := feegrant.NewAllowedMsgAllowance(basic, []string{"/bze.tradebin.MsgCreateOrder", "/cosmos.bank.v1beta1.MsgSend"})
	require.NoError(t, err)
	description := stakingtypes.Description{Moniker: "bee", Identity: "ID", Website: "https://example.com", SecurityContact: "sec@example.com", Details: "Details & <more>"}

	return []handCase{
		// bank
		{"one_coin", aminoNestedSend()},
		{"three_coins", &banktypes.MsgSend{FromAddress: aminoAddr(0), ToAddress: aminoAddr(1), Amount: aminoCoins(1, 18_446_744_073_709_551, 9_000_000_000_000_000_000)}},
		{"no_coins", &banktypes.MsgSend{FromAddress: aminoAddr(0), ToAddress: aminoAddr(1)}},
		{"two_outputs", &banktypes.MsgMultiSend{
			Inputs:  []banktypes.Input{{Address: aminoAddr(0), Coins: aminoCoins(30)}},
			Outputs: []banktypes.Output{{Address: aminoAddr(1), Coins: aminoCoins(10)}, {Address: aminoAddr(2), Coins: aminoCoins(20)}},
		}},
		// ibc transfer
		{"timestamp_only", &ibctransfertypes.MsgTransfer{
			SourcePort: "transfer", SourceChannel: "channel-0", Token: sdk.NewInt64Coin("ubze", 1_000_000), Sender: aminoAddr(0),
			Receiver: "osmo1qyqszqgpqyqszqgpqyqszqgpqyqszqgp7d4u9w", TimeoutTimestamp: uint64(aminoFixedTime.UnixNano()),
		}},
		{"height_and_memo", &ibctransfertypes.MsgTransfer{
			SourcePort: "transfer", SourceChannel: "channel-12", Token: sdk.NewInt64Coin("ubze", 5), Sender: aminoAddr(0),
			Receiver: "osmo1qyqszqgpqyqszqgpqyqszqgpqyqszqgp7d4u9w", TimeoutHeight: clienttypes.NewHeight(1, 12_345_678),
			Memo: `{"wasm":{"contract":"x","msg":{"a":"<&>"}}}`,
		}},
		{"revision_number_only", &ibctransfertypes.MsgTransfer{
			SourcePort: "transfer", SourceChannel: "channel-0", Token: sdk.NewInt64Coin("ubze", 5), Sender: aminoAddr(0),
			Receiver: "osmo1qyqszqgpqyqszqgpqyqszqgpqyqszqgp7d4u9w", TimeoutHeight: clienttypes.NewHeight(1, 0), TimeoutTimestamp: 1,
		}},
		// staking
		{"basic", &stakingtypes.MsgDelegate{DelegatorAddress: aminoAddr(0), ValidatorAddress: val0, Amount: sdk.NewInt64Coin("ubze", 1_000_000)}},
		{"basic", &stakingtypes.MsgUndelegate{DelegatorAddress: aminoAddr(0), ValidatorAddress: val0, Amount: sdk.NewInt64Coin("ubze", 1)}},
		{"basic", &stakingtypes.MsgBeginRedelegate{DelegatorAddress: aminoAddr(0), ValidatorSrcAddress: val0, ValidatorDstAddress: val1, Amount: sdk.NewInt64Coin("ubze", 1_000_000)}},
		{"basic", &stakingtypes.MsgCancelUnbondingDelegation{DelegatorAddress: aminoAddr(0), ValidatorAddress: val0, Amount: sdk.NewInt64Coin("ubze", 7), CreationHeight: 123_456}},
		{"nil_rate_and_min_self", &stakingtypes.MsgEditValidator{Description: stakingtypes.Description{Moniker: "bee"}, ValidatorAddress: val0}},
		{"rate_and_min_self", &stakingtypes.MsgEditValidator{Description: description, ValidatorAddress: val0, CommissionRate: &rate, MinSelfDelegation: &minSelf}},
		{"basic", &stakingtypes.MsgCreateValidator{
			Description: description,
			Commission: stakingtypes.CommissionRates{
				Rate: math.LegacyMustNewDecFromStr("0.1"), MaxRate: math.LegacyMustNewDecFromStr("0.2"), MaxChangeRate: math.LegacyMustNewDecFromStr("0.01"),
			},
			MinSelfDelegation: math.NewInt(1), ValidatorAddress: val0, Pubkey: pack(pubKey), Value: sdk.NewInt64Coin("ubze", 1_000_000),
		}},
		{"staking", &stakingtypes.MsgUpdateParams{Authority: gov, Params: stakingParams}},
		// distribution
		{"basic", &distrtypes.MsgWithdrawDelegatorReward{DelegatorAddress: aminoAddr(0), ValidatorAddress: val0}},
		{"basic", &distrtypes.MsgSetWithdrawAddress{DelegatorAddress: aminoAddr(0), WithdrawAddress: aminoAddr(1)}},
		{"basic", &distrtypes.MsgWithdrawValidatorCommission{ValidatorAddress: val0}},
		{"basic", &distrtypes.MsgFundCommunityPool{Depositor: aminoAddr(0), Amount: aminoCoins(1_000)}},
		{"basic", spend},
		// gov v1
		{"yes", &govv1.MsgVote{ProposalId: 1, Voter: aminoAddr(0), Option: govv1.OptionYes}},
		{"no_with_veto_metadata", &govv1.MsgVote{ProposalId: 18_446_744_073_709_551_615, Voter: aminoAddr(0), Option: govv1.OptionNoWithVeto, Metadata: "because & <why>"}},
		{"two_options", &govv1.MsgVoteWeighted{ProposalId: 2, Voter: aminoAddr(0), Options: govv1.WeightedVoteOptions{
			{Option: govv1.OptionYes, Weight: math.LegacyMustNewDecFromStr("0.876543210987654322").String()},
			{Option: govv1.OptionAbstain, Weight: math.LegacyMustNewDecFromStr("0.123456789012345678").String()},
		}}},
		{"one_option", &govv1.MsgVoteWeighted{ProposalId: 2, Voter: aminoAddr(0), Options: govv1.WeightedVoteOptions{
			{Option: govv1.OptionNo, Weight: math.LegacyOneDec().String()},
		}}},
		{"basic", &govv1.MsgDeposit{ProposalId: 3, Depositor: aminoAddr(0), Amount: aminoCoins(10_000_000)}},
		{"basic", &govv1.MsgCancelProposal{ProposalId: 3, Proposer: aminoAddr(0)}},
		{"guardian_bank_tradebin", proposal([]sdk.Msg{
			&guardiantypes.MsgUnblockDenom{Authority: gov, Denom: "ubze"},
			&banktypes.MsgSend{FromAddress: gov, ToAddress: aminoAddr(1), Amount: aminoCoins(1)},
			&tradebintypes.MsgUnhaltDenoms{Authority: gov, Denoms: []string{"ubze"}},
		}, aminoCoins(1_000_000), false)},
		{"expedited_no_deposit", proposal([]sdk.Msg{
			&guardiantypes.MsgTightenRateLimit{Signer: gov, Denom: "ubze", ChannelId: "channel-0", MaxPercentSend: math.ZeroInt(), MaxPercentRecv: math.ZeroInt()},
		}, nil, true)},
		{"gov_only_messages", proposal([]sdk.Msg{
			legacy, upgrade, &upgradetypes.MsgCancelUpgrade{Authority: gov}, spend, resetCircuit, updateRateLimit,
			&stakingtypes.MsgUpdateParams{Authority: gov, Params: stakingParams},
			&ibctransfertypes.MsgUpdateParams{Signer: gov, Params: ibctransfertypes.Params{SendEnabled: true, ReceiveEnabled: false}},
		}, aminoCoins(1), false)},
		{"no_messages", proposal(nil, aminoCoins(1), false)},
		{"text", legacy},
		{"basic", upgrade},
		{"basic", &upgradetypes.MsgCancelUpgrade{Authority: gov}},
		{"basic", resetCircuit},
		{"basic", updateRateLimit},
		{"transfer", &ibctransfertypes.MsgUpdateParams{Signer: gov, Params: ibctransfertypes.Params{SendEnabled: true, ReceiveEnabled: false}}},
		// gov v1beta1
		{"v1beta1_yes", &govv1beta1.MsgVote{ProposalId: 1, Voter: aminoAddr(0), Option: govv1beta1.OptionYes}},
		// authz
		{"generic_with_expiration", grantGeneric(&expiration)},
		{"generic_no_expiration", grantGeneric(nil)},
		{"send_and_delegate", &exec},
		{"basic", &authz.MsgRevoke{Granter: aminoAddr(0), Grantee: aminoAddr(1), MsgTypeUrl: "/bze.tradebin.MsgCreateOrder"}},
		// feegrant
		{"basic", grantAllowance(basic)},
		{"basic_empty", grantAllowance(&feegrant.BasicAllowance{})},
		{"allowed_msg_basic", grantAllowance(allowed)},
		{"basic", &feegrant.MsgRevokeAllowance{Granter: aminoAddr(0), Grantee: aminoAddr(1)}},
	}
}

// nestedSparseCases pack messages whose own bytes are sparse (no "0" decimals and
// integers, no empty sub-messages) in the four messages that carry other messages, next to
// the same messages packed with their gogoproto canonical bytes.
func nestedSparseCases(t *testing.T, bApp *app.App) []handCase {
	t.Helper()
	inner := []sdk.Msg{
		tokenfactorytypes.NewMsgSetDenomConfig(aminoAddr(2), "factory/"+aminoAddr(2)+"/token", "", math.LegacyZeroDec(), math.LegacyZeroDec()),
		&daotypes.MsgUpdateDaoConfig{Authority: aminoAddr(2), DaoId: 1, Config: daotypes.DaoConfig{}},
		&guardiantypes.MsgTightenRateLimit{Signer: aminoAddr(2), Denom: "ubze", ChannelId: "channel-0", MaxPercentSend: math.ZeroInt(), MaxPercentRecv: math.ZeroInt()},
		&ibctransfertypes.MsgTransfer{
			SourcePort: "transfer", SourceChannel: "channel-0", Token: sdk.NewInt64Coin("ubze", 1), Sender: aminoAddr(2),
			Receiver: "osmo1qyqszqgpqyqszqgpqyqszqgpqyqszqgp7d4u9w", TimeoutTimestamp: uint64(aminoFixedTime.UnixNano()),
		},
	}
	pack := func(sparse bool) []*codectypes.Any {
		out := make([]*codectypes.Any, len(inner))
		for i, m := range inner {
			typeURL := sdk.MsgTypeURL(m)
			bz, err := gogoproto.Marshal(m)
			require.NoError(t, err)
			if sparse {
				sparseBz := sparseBytes(t, bApp, typeURL, bz)
				require.NotEqual(t, bz, sparseBz, typeURL)
				bz = sparseBz
			}
			out[i] = &codectypes.Any{TypeUrl: typeURL, Value: bz}
		}
		return out
	}
	var cases []handCase
	for _, sparse := range []bool{false, true} {
		variant := map[bool]string{false: "nested_canonical", true: "nested_sparse"}[sparse]
		cases = append(cases,
			handCase{variant, &daotypes.MsgAdminExecute{Admin: aminoAddr(0), DaoId: 1, Msgs: pack(sparse)}},
			handCase{variant, &daotypes.MsgSubmitProposal{Proposer: aminoAddr(0), DaoId: 1, Title: "t", Msgs: pack(sparse)}},
			handCase{variant, &authz.MsgExec{Grantee: aminoAddr(0), Msgs: pack(sparse)}},
			handCase{variant, &govv1.MsgSubmitProposal{Messages: pack(sparse), InitialDeposit: aminoCoins(1), Proposer: aminoAddr(0), Title: "t", Summary: "s"}},
		)
	}

	return cases
}
