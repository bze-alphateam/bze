package types

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

var _ sdk.Msg = &MsgCleanupTopUpRecords{}

// NewMsgCleanupTopUpRecords builds a MsgCleanupTopUpRecords.
func NewMsgCleanupTopUpRecords(sender, source, address string, startHeight int64, limit uint64) *MsgCleanupTopUpRecords {
	return &MsgCleanupTopUpRecords{Sender: sender, Source: source, Address: address, StartHeight: startHeight, Limit: limit}
}

// ValidateBasic runs the checks that need no state. Anyone can clean up; any
// limit is valid (0 and values above the cleanup_batch_size param mean that
// param).
func (msg *MsgCleanupTopUpRecords) ValidateBasic() error {
	if _, err := sdk.AccAddressFromBech32(msg.Sender); err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "invalid sender address (%s)", err)
	}

	if err := ValidateSource(msg.Source); err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}

	// source keys are length-prefixed in the store
	if !ValidSourceKeyLength(msg.Source) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "source is longer than %d bytes", MaxSourceKeyLength)
	}

	addr, err := sdk.AccAddressFromBech32(msg.Address)
	if err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "invalid address (%s)", err)
	}

	if addr.String() != msg.Address {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "address %s is not in its standard form %s", msg.Address, addr.String())
	}

	if msg.StartHeight < 0 {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "start height %d is negative", msg.StartHeight)
	}

	return nil
}
