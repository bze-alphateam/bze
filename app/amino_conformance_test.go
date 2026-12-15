package app_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	aminov1 "cosmossdk.io/api/amino"
	msgv1 "cosmossdk.io/api/cosmos/msg/v1"
	"cosmossdk.io/log"
	dbm "github.com/cosmos/cosmos-db"
	cosmos_proto "github.com/cosmos/cosmos-proto"
	"github.com/cosmos/cosmos-sdk/client/flags"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	signingtypes "github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	gogoproto "github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/bze-alphateam/bze/app"
)

// The amino JSON conformance fixtures: for every message a client may sign, the exact
// SIGN_MODE_LEGACY_AMINO_JSON sign bytes the app's own sign-mode handler (the one the ante
// handler verifies signatures with) builds from the message's protobuf bytes. Clients that
// sign in amino mode (every Ledger user) must produce these bytes byte for byte.
//
// `go test` rebuilds the fixtures in memory and fails on any difference from the committed
// file; UPDATE_AMINO_FIXTURES=1 rewrites the file instead. See testdata/amino-json/README.md.
const (
	aminoFixtureFile = "testdata/amino-json/sign_docs.json"
	aminoUpdateEnv   = "UPDATE_AMINO_FIXTURES"

	aminoChainID       = "beezee-1"
	aminoAccountNumber = 4242
	aminoSequence      = 17
	aminoMemo          = "amino conformance"
	aminoFeeDenom      = "ubze"
	aminoFeeAmount     = 25_000
	aminoGasLimit      = 250_000
)

type aminoFixture struct {
	Signer aminoFixtureSigner `json:"signer"`
	Fee    json.RawMessage    `json:"fee"`
	Memo   string             `json:"memo"`
	Cases  []aminoFixtureCase `json:"cases"`
}

type aminoFixtureSigner struct {
	ChainID       string `json:"chain_id"`
	AccountNumber string `json:"account_number"`
	Sequence      string `json:"sequence"`
}

type aminoFixtureCase struct {
	Name     string          `json:"name"`
	TypeURL  string          `json:"type_url"`
	ProtoB64 string          `json:"proto_b64"`
	AminoMsg json.RawMessage `json:"amino_msg"`
	SignDoc  string          `json:"sign_doc"`
}

// aminoInput is one case before signing: a message as its type URL and protobuf bytes.
type aminoInput struct {
	name    string
	typeURL string
	value   []byte
}

func TestAminoJSONSignDocFixtures(t *testing.T) {
	bApp := newAminoApp(t)
	required := bzeAminoMsgNames(t, bApp)

	inputs := genericBzeInputs(t, bApp, required)
	inputs = append(inputs, handInputs(t, bApp)...)
	sort.Slice(inputs, func(i, j int) bool { return inputs[i].name < inputs[j].name })

	fixture := aminoFixture{
		Signer: aminoFixtureSigner{
			ChainID:       aminoChainID,
			AccountNumber: fmt.Sprint(aminoAccountNumber),
			Sequence:      fmt.Sprint(aminoSequence),
		},
		Memo: aminoMemo,
	}
	seen := map[string]bool{}
	var encodeErrs []string
	for _, in := range inputs {
		require.False(t, seen[in.name], "duplicate case name %s", in.name)
		seen[in.name] = true

		signDoc, err := aminoSignBytes(bApp, in.typeURL, in.value)
		if err != nil {
			encodeErrs = append(encodeErrs, fmt.Sprintf("%s: %v", in.name, err))
			continue
		}
		var doc struct {
			Fee  json.RawMessage   `json:"fee"`
			Memo string            `json:"memo"`
			Msgs []json.RawMessage `json:"msgs"`
		}
		require.NoError(t, json.Unmarshal(signDoc, &doc), in.name)
		require.Len(t, doc.Msgs, 1, in.name)
		require.Equal(t, aminoMemo, doc.Memo, in.name)
		if fixture.Fee == nil {
			fixture.Fee = doc.Fee
		}
		require.Equal(t, string(fixture.Fee), string(doc.Fee), in.name)

		fixture.Cases = append(fixture.Cases, aminoFixtureCase{
			Name:     in.name,
			TypeURL:  in.typeURL,
			ProtoB64: base64.StdEncoding.EncodeToString(in.value),
			AminoMsg: doc.Msgs[0],
			SignDoc:  string(signDoc),
		})
	}
	require.Empty(t, encodeErrs, "the chain's amino JSON sign-mode handler failed on these cases")

	requireAminoCoverage(t, fixture.Cases, required)
	requireSparseTwinsMatch(t, fixture.Cases)

	got := encodeAminoFixture(t, fixture)
	path := filepath.FromSlash(aminoFixtureFile)
	if os.Getenv(aminoUpdateEnv) == "1" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s=1 is refused under CI: the fixtures are regenerated locally and committed", aminoUpdateEnv)
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, got, 0o644))
		t.Logf("wrote %d cases to %s", len(fixture.Cases), path)
		return
	}

	want, err := os.ReadFile(path)
	require.NoError(t, err, "missing fixture file: run with %s=1 to create it", aminoUpdateEnv)
	if bytes.Equal(want, got) {
		return
	}
	var committed aminoFixture
	require.NoError(t, json.Unmarshal(want, &committed))
	committedByName := map[string]aminoFixtureCase{}
	for _, c := range committed.Cases {
		committedByName[c.Name] = c
	}
	var diffs []string
	for _, c := range fixture.Cases {
		old, ok := committedByName[c.Name]
		switch {
		case !ok:
			diffs = append(diffs, "new case "+c.Name)
		case old.SignDoc != c.SignDoc || old.ProtoB64 != c.ProtoB64 || old.TypeURL != c.TypeURL || !sameJSON(old.AminoMsg, c.AminoMsg):
			diffs = append(diffs, fmt.Sprintf("changed %s:\n  committed: %s\n  chain:     %s", c.Name, old.SignDoc, c.SignDoc))
		}
		delete(committedByName, c.Name)
	}
	for name := range committedByName {
		diffs = append(diffs, "removed case "+name)
	}
	if len(diffs) == 0 {
		diffs = append(diffs, "the signer, fee, memo or the file's formatting differ")
	}
	sort.Strings(diffs)
	t.Fatalf("the chain's amino JSON sign docs differ from %s (%d differences). If the change is intended, "+
		"run the test with %s=1 and ship the new file to the clients.\n%s",
		aminoFixtureFile, len(diffs), aminoUpdateEnv, strings.Join(diffs, "\n"))
}

func sameJSON(a, b json.RawMessage) bool {
	var ca, cb bytes.Buffer
	if json.Compact(&ca, a) != nil || json.Compact(&cb, b) != nil {
		return false
	}

	return bytes.Equal(ca.Bytes(), cb.Bytes())
}

func newAminoApp(t *testing.T) *app.App {
	t.Helper()
	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = t.TempDir()
	bApp, err := app.New(log.NewNopLogger(), dbm.NewMemDB(), nil, true, appOptions)
	require.NoError(t, err)

	return bApp
}

// aminoSignBytes builds an unsigned tx carrying one message with exactly these protobuf
// bytes, decodes it with the app's TxDecoder and returns the legacy amino JSON sign bytes
// the app's sign-mode handler map produces for the fixed signer.
func aminoSignBytes(bApp *app.App, typeURL string, value []byte) ([]byte, error) {
	body := txtypes.TxBody{Messages: []*codectypes.Any{{TypeUrl: typeURL, Value: value}}, Memo: aminoMemo}
	bodyBz, err := body.Marshal()
	if err != nil {
		return nil, err
	}
	authInfo := txtypes.AuthInfo{Fee: &txtypes.Fee{
		Amount:   sdk.NewCoins(sdk.NewInt64Coin(aminoFeeDenom, aminoFeeAmount)),
		GasLimit: aminoGasLimit,
	}}
	authInfoBz, err := authInfo.Marshal()
	if err != nil {
		return nil, err
	}
	rawBz, err := (&txtypes.TxRaw{BodyBytes: bodyBz, AuthInfoBytes: authInfoBz}).Marshal()
	if err != nil {
		return nil, err
	}
	tx, err := bApp.TxConfig().TxDecoder()(rawBz)
	if err != nil {
		return nil, fmt.Errorf("decode tx: %w", err)
	}

	return authsigning.GetSignBytesAdapter(context.Background(), bApp.TxConfig().SignModeHandler(),
		signingtypes.SignMode_SIGN_MODE_LEGACY_AMINO_JSON,
		authsigning.SignerData{
			Address:       aminoAddr(0),
			ChainID:       aminoChainID,
			AccountNumber: aminoAccountNumber,
			Sequence:      aminoSequence,
		}, tx)
}

func encodeAminoFixture(t *testing.T, fixture aminoFixture) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	require.NoError(t, enc.Encode(fixture))

	return buf.Bytes()
}

// bzeAminoMsgNames returns, for every BZE message the app accepts (the bze.* sdk.Msg
// implementations in the app's interface registry), its amino name keyed by its full
// proto name. A new BZE message therefore joins the fixtures (and fails the comparison with
// the committed file) as soon as it is registered.
func bzeAminoMsgNames(t *testing.T, bApp *app.App) map[protoreflect.FullName]string {
	t.Helper()
	names := map[protoreflect.FullName]string{}
	var missing []string
	for _, typeURL := range bApp.InterfaceRegistry().ListImplementations(sdk.MsgInterfaceProtoName) {
		if !strings.HasPrefix(typeURL, "/bze.") {
			continue
		}
		full := protoreflect.FullName(typeURL[1:])
		desc, err := bApp.InterfaceRegistry().FindDescriptorByName(full)
		require.NoError(t, err, typeURL)
		name, _ := proto.GetExtension(desc.Options(), aminov1.E_Name).(string)
		if name == "" {
			missing = append(missing, typeURL)
			continue
		}
		names[full] = name
	}
	require.Empty(t, missing, "BZE Msg types without an amino.name option")
	require.NotEmpty(t, names)

	return names
}

// requireAminoCoverage asserts that every registered BZE message has a zero and a full
// case, each signed under the message's own amino name.
func requireAminoCoverage(t *testing.T, cases []aminoFixtureCase, required map[protoreflect.FullName]string) {
	t.Helper()
	// amino type of each case, keyed by proto full name (the case name before its last "/")
	// and variant, so two messages sharing an amino name cannot cover each other
	variants := map[string]map[string]string{}
	for _, c := range cases {
		var msg struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(c.AminoMsg, &msg), c.Name)
		cut := strings.LastIndex(c.Name, "/")
		full, variant := c.Name[:cut], c.Name[cut+1:]
		if variants[full] == nil {
			variants[full] = map[string]string{}
		}
		variants[full][variant] = msg.Type
	}
	for full, name := range required {
		for _, variant := range []string{"zero", "full"} {
			got, ok := variants[string(full)][variant]
			require.True(t, ok, "%s has no %s case", full, variant)
			require.Equal(t, name, got, "%s/%s is not signed under its amino name", full, variant)
		}
	}
}

// requireSparseTwinsMatch asserts that a sparse twin (the same message with its empty
// non-nullable sub-messages and zero custom types left off the wire) has the same sign doc
// as its gogoproto canonical case: the app's TxDecoder re-encodes every message with its Go
// type before the sign-mode handler reads it (nested messages included), so the amino JSON
// a client must sign does not depend on how the client encoded the protobuf bytes.
func requireSparseTwinsMatch(t *testing.T, cases []aminoFixtureCase) {
	t.Helper()
	byName := map[string]aminoFixtureCase{}
	for _, c := range cases {
		byName[c.Name] = c
	}
	for _, c := range cases {
		var base string
		switch {
		case strings.HasSuffix(c.Name, "/zero_sparse"):
			base = strings.TrimSuffix(c.Name, "_sparse")
		case strings.HasSuffix(c.Name, "/nested_sparse"):
			base = strings.TrimSuffix(c.Name, "/nested_sparse") + "/nested_canonical"
		case strings.HasSuffix(c.Name, "/sparse"):
			base = strings.TrimSuffix(c.Name, "/sparse")
		default:
			continue
		}
		twin, ok := byName[base]
		require.True(t, ok, "%s has no canonical case %s", c.Name, base)
		require.NotEqual(t, twin.ProtoB64, c.ProtoB64, c.Name)
		require.Equal(t, twin.SignDoc, c.SignDoc, c.Name)
	}
}

// ---------------------------------------------------------------------------------------
// Generic cases: every BZE message, built from its descriptor.

type fillMode int

const (
	fillZero  fillMode = iota // only the signer fields
	fillFull                  // every field, large values, many-digit decimals
	fillShort                 // every field, small values, short decimals
)

const (
	decFullWire  = "1234567123456789012345678" // LegacyDec 1234567.123456789012345678 on the wire
	decShortWire = "500000000000000000"        // LegacyDec 0.5 on the wire
	intFull      = "123456789012345678901234567890"
	intShort     = "1"
)

// genericBzeInputs builds, for every BZE message: zero (only signers set, gogoproto
// canonical bytes), full and full_short (every field set), plus zero_sparse when the
// gogoproto bytes of the zero message differ from its minimal proto3 encoding.
func genericBzeInputs(t *testing.T, bApp *app.App, required map[protoreflect.FullName]string) []aminoInput {
	t.Helper()
	f := &aminoFiller{nestedAny: mustPackMsg(t, aminoNestedSend())}
	var inputs []aminoInput
	for full, name := range required {
		desc, err := bApp.InterfaceRegistry().FindDescriptorByName(full)
		require.NoError(t, err)
		md := desc.(protoreflect.MessageDescriptor)
		typeURL := "/" + string(full)

		for _, v := range []struct {
			suffix string
			mode   fillMode
		}{{"zero", fillZero}, {"full", fillFull}, {"full_short", fillShort}} {
			msg := dynamicpb.NewMessage(md)
			f.fill(msg, v.mode, 0, signerFields(md))
			sparse, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
			require.NoError(t, err, name)
			canonical := gogoCanonical(t, bApp, typeURL, sparse)
			inputs = append(inputs, aminoInput{name: string(full) + "/" + v.suffix, typeURL: typeURL, value: canonical})
			if v.mode == fillZero && !bytes.Equal(sparse, canonical) {
				inputs = append(inputs, aminoInput{name: string(full) + "/zero_sparse", typeURL: typeURL, value: sparse})
			}
		}
	}

	return inputs
}

// gogoCanonical decodes bz into the registered gogoproto message and marshals it again:
// the bytes the chain's own Go types (and a Go client) produce.
func gogoCanonical(t *testing.T, bApp *app.App, typeURL string, bz []byte) []byte {
	t.Helper()
	msg, err := bApp.InterfaceRegistry().Resolve(typeURL)
	require.NoError(t, err, typeURL)
	require.NoError(t, gogoproto.Unmarshal(bz, msg), typeURL)
	out, err := gogoproto.Marshal(msg)
	require.NoError(t, err, typeURL)

	return out
}

func signerFields(md protoreflect.MessageDescriptor) map[protoreflect.Name]bool {
	out := map[protoreflect.Name]bool{}
	for _, s := range proto.GetExtension(md.Options(), msgv1.E_Signer).([]string) {
		out[protoreflect.Name(s)] = true
	}

	return out
}

type aminoFiller struct {
	nestedAny *codectypes.Any
}

func (f *aminoFiller) fill(msg protoreflect.Message, mode fillMode, depth int, signers map[protoreflect.Name]bool) {
	md := msg.Descriptor()
	for i := 0; i < md.Fields().Len(); i++ {
		fd := md.Fields().Get(i)
		if mode == fillZero {
			if depth == 0 && signers[fd.Name()] && fd.Kind() == protoreflect.StringKind && !fd.IsList() {
				msg.Set(fd, protoreflect.ValueOfString(aminoAddr(0)))
			}
			continue
		}
		if od := fd.ContainingOneof(); od != nil && !od.IsSynthetic() && od.Fields().Get(0) != fd {
			continue
		}
		if fd.Kind() == protoreflect.MessageKind && depth >= 4 {
			continue
		}
		switch {
		case fd.IsMap():
			msg.Mutable(fd).Map().Set(f.scalar(md, fd.MapKey(), mode, 0).MapKey(), f.mapValue(msg, fd, mode, depth))
		case fd.IsList():
			list := msg.Mutable(fd).List()
			for idx := 0; idx < 2; idx++ {
				if fd.Kind() == protoreflect.MessageKind {
					el := list.NewElement()
					f.message(el.Message(), mode, depth+1, idx)
					list.Append(el)
				} else {
					list.Append(f.scalar(md, fd, mode, idx))
				}
			}
		case fd.Kind() == protoreflect.MessageKind:
			f.message(msg.Mutable(fd).Message(), mode, depth+1, 0)
		default:
			msg.Set(fd, f.scalar(md, fd, mode, 0))
		}
	}
}

func (f *aminoFiller) mapValue(msg protoreflect.Message, fd protoreflect.FieldDescriptor, mode fillMode, depth int) protoreflect.Value {
	vd := fd.MapValue()
	if vd.Kind() == protoreflect.MessageKind {
		v := msg.Mutable(fd).Map().NewValue()
		f.message(v.Message(), mode, depth+1, 0)
		return v
	}

	return f.scalar(fd.Message(), vd, mode, 0)
}

func (f *aminoFiller) message(msg protoreflect.Message, mode fillMode, depth, idx int) {
	md := msg.Descriptor()
	set := func(name string, v protoreflect.Value) { msg.Set(md.Fields().ByName(protoreflect.Name(name)), v) }
	switch md.FullName() {
	case "google.protobuf.Timestamp":
		set("seconds", protoreflect.ValueOfInt64(time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC).Unix()+int64(idx)))
		if mode == fillFull {
			set("nanos", protoreflect.ValueOfInt32(123456789))
		}
	case "google.protobuf.Duration":
		set("seconds", protoreflect.ValueOfInt64(259_200+int64(idx)))
		if mode == fillFull {
			set("nanos", protoreflect.ValueOfInt32(500_000_000))
		}
	case "google.protobuf.Any":
		set("type_url", protoreflect.ValueOfString(f.nestedAny.TypeUrl))
		set("value", protoreflect.ValueOfBytes(f.nestedAny.Value))
	default:
		f.fill(msg, mode, depth, nil)
	}
}

func (f *aminoFiller) scalar(parent protoreflect.MessageDescriptor, fd protoreflect.FieldDescriptor, mode fillMode, idx int) protoreflect.Value {
	full := mode == fillFull
	switch fd.Kind() {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(true)
	case protoreflect.EnumKind:
		values := fd.Enum().Values()
		return protoreflect.ValueOfEnum(values.Get(values.Len() - 1).Number())
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(pick(full, int32(2_147_483_647), int32(7)) - int32(idx))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(pick(full, int64(9_223_372_036_854_775_807), int64(7)) - int64(idx))
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(pick(full, uint32(4_294_967_295), uint32(7)) - uint32(idx))
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(pick(full, uint64(18_446_744_073_709_551_615), uint64(7)) - uint64(idx))
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(1.5)
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(1.5)
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([]byte{0xbe, 0xe2, 0xed, byte(idx)})
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(f.stringValue(parent, fd, full, idx))
	default:
		panic(fmt.Sprintf("unsupported field kind %s on %s", fd.Kind(), fd.FullName()))
	}
}

func (f *aminoFiller) stringValue(parent protoreflect.MessageDescriptor, fd protoreflect.FieldDescriptor, full bool, idx int) string {
	scalar, _ := proto.GetExtension(fd.Options(), cosmos_proto.E_Scalar).(string)
	custom := gogoCustomType(parent.FullName(), fd.Name())
	name := string(fd.Name())
	switch {
	case scalar == "cosmos.Dec" || strings.HasSuffix(custom, "math.LegacyDec"):
		return pick(full, decFullWire, decShortWire)
	case scalar == "cosmos.Int" || strings.HasSuffix(custom, "math.Int"):
		return pick(full, intFull, intShort)
	case scalar == "cosmos.ValidatorAddressString":
		return aminoValoper(idx)
	case scalar == "cosmos.AddressString" || isAddressField(name):
		return aminoAddr(idx + pick(full, 0, 1))
	case strings.Contains(name, "denom"):
		return pick(full, "factory/"+aminoAddr(0)+"/longtoken", "ubze")
	case strings.Contains(name, "amount") || strings.Contains(name, "price"):
		return pick(full, "123456789012345678", "1")
	default:
		return pick(full, name+" value "+fmt.Sprint(idx), "x")
	}
}

func isAddressField(name string) bool {
	for _, s := range []string{"address", "creator", "authority", "signer", "admin", "publisher", "proposer",
		"voter", "nominee", "owner", "sender", "receiver", "recipient", "community_pool", "member", "guardian"} {
		if strings.Contains(name, s) {
			return true
		}
	}

	return false
}

// gogoCustomType returns the gogoproto customtype of a field, read from the struct tag of
// the registered gogoproto Go type ("" when there is none).
func gogoCustomType(msg protoreflect.FullName, field protoreflect.Name) string {
	typ := gogoproto.MessageType(string(msg))
	if typ == nil {
		return ""
	}
	if typ.Kind() == reflect.Ptr {
		typ = typ.Elem()
	}
	for i := 0; i < typ.NumField(); i++ {
		parts := strings.Split(typ.Field(i).Tag.Get("protobuf"), ",")
		var named bool
		var custom string
		for _, p := range parts {
			if p == "name="+string(field) {
				named = true
			}
			if strings.HasPrefix(p, "customtype=") {
				custom = strings.TrimPrefix(p, "customtype=")
			}
		}
		if named {
			return custom
		}
	}

	return ""
}

func pick[T any](full bool, a, b T) T {
	if full {
		return a
	}

	return b
}

// aminoAddr and aminoValoper are fixed bech32 addresses (20 bytes of one repeated letter).
func aminoAddr(i int) string {
	return sdk.AccAddress(bytes.Repeat([]byte{byte('a' + i)}, 20)).String()
}

func aminoValoper(i int) string {
	return sdk.ValAddress(bytes.Repeat([]byte{byte('v' + i)}, 20)).String()
}

func mustPackMsg(t *testing.T, msg sdk.Msg) *codectypes.Any {
	t.Helper()
	a, err := codectypes.NewAnyWithValue(msg)
	require.NoError(t, err)

	return a
}
