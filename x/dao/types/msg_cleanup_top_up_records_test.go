package types_test

import (
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/bze-alphateam/bze/x/dao/types"
)

func TestMsgCleanupTopUpRecords_ValidateBasic(t *testing.T) {
	sender := sdk.AccAddress("dao_cleaner_________").String()
	staker := sdk.AccAddress("dao_member_a________").String()

	for _, tc := range []struct {
		desc        string
		sender      string
		source      string
		address     string
		startHeight int64
		limit       uint64
		wantErr     error
	}{
		{desc: "valid staking reward", sender: sender, source: "sr/1", address: staker, startHeight: 10, limit: 10},
		{desc: "valid denom reward", sender: sender, source: "dr/ubze", address: staker},
		{desc: "own records", sender: staker, source: "sr/1", address: staker},
		{desc: "limit above any param", sender: sender, source: "sr/1", address: staker, limit: ^uint64(0)},
		{desc: "invalid sender", sender: "bze1nope", source: "sr/1", address: staker, wantErr: sdkerrors.ErrInvalidAddress},
		{desc: "empty sender", sender: "", source: "sr/1", address: staker, wantErr: sdkerrors.ErrInvalidAddress},
		{desc: "invalid source", sender: sender, source: "xx/1", address: staker, wantErr: sdkerrors.ErrInvalidRequest},
		{desc: "source without an id", sender: sender, source: "sr/", address: staker, wantErr: sdkerrors.ErrInvalidRequest},
		{desc: "source longer than a key part", sender: sender, source: "dr/" + strings.Repeat("u", 253), address: staker, wantErr: sdkerrors.ErrInvalidRequest},
		{desc: "invalid address", sender: sender, source: "sr/1", address: "bze1nope", wantErr: sdkerrors.ErrInvalidAddress},
		{desc: "empty address", sender: sender, source: "sr/1", address: "", wantErr: sdkerrors.ErrInvalidAddress},
		{desc: "non-standard address", sender: sender, source: "sr/1", address: strings.ToUpper(staker), wantErr: sdkerrors.ErrInvalidAddress},
		{desc: "negative start height", sender: sender, source: "sr/1", address: staker, startHeight: -1, wantErr: sdkerrors.ErrInvalidRequest},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			err := types.NewMsgCleanupTopUpRecords(tc.sender, tc.source, tc.address, tc.startHeight, tc.limit).ValidateBasic()
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}
