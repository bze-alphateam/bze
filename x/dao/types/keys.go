package types

import (
	"fmt"
	"strings"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/address"
)

const (
	// ModuleName defines the module name
	ModuleName = "dao"

	// StoreKey defines the primary module store key
	StoreKey = ModuleName

	// CounterKeyPrefix holds the id counters (never reused).
	CounterKeyPrefix = "dao/c/"
	// DaoKeyPrefix holds the Dao records by id.
	DaoKeyPrefix = "dao/v/"
	// DaoAddressKeyPrefix maps a DAO account address to its dao id.
	DaoAddressKeyPrefix = "dao/a/"
	// DaoAdminKeyPrefix indexes DAOs by admin: {admin}/{dao_id}.
	DaoAdminKeyPrefix = "dao/m/"
	// PinKeyPrefix counts the DAOs and the proposals in voting that use an
	// electorate source: {source} -> uint64.
	PinKeyPrefix = "dao/p/"
	// ProposalKeyPrefix holds the Proposal records by id.
	ProposalKeyPrefix = "prop/v/"
	// OpenProposalKeyPrefix marks the proposals in voting: {dao_id}/{proposal_id}.
	OpenProposalKeyPrefix = "prop/d/"
	// DaoProposalKeyPrefix indexes every proposal of a DAO: {dao_id}/{proposal_id}.
	// An entry is deleted only when its proposal is cleaned up.
	DaoProposalKeyPrefix = "prop/i/"
	// JoinKeyPrefix holds the height an address joined a source that was
	// pinned, or that it still had top-up records on: {source}/{address} -> int64.
	JoinKeyPrefix = "join/"
	// BallotKeyPrefix holds the ballots: {proposal_id}/{voter} -> Ballot.
	BallotKeyPrefix = "ballot/"
	// VoteIndexKeyPrefix marks every counted stake share of a ballot:
	// {source}/{address}/{proposal_id}. The Exit hook finds an address's open
	// ballots on a source through it.
	VoteIndexKeyPrefix = "vidx/"
	// OpenSourceKeyPrefix indexes the proposals in voting by the electorate
	// sources they pin: {source}/{submit_height}/{proposal_id}. Rebuilt from
	// the proposals on genesis import, not exported.
	OpenSourceKeyPrefix = "osrc/"
	// TopUpKeyPrefix holds the stake an address had in a source right before a
	// top-up made while a proposal on the source was in voting:
	// {source}/{address}/{height} -> math.Int.
	TopUpKeyPrefix = "topup/"
	// MemberKeyPrefix holds the height a member was added to a static-list
	// DAO: {dao_id}/{address} -> int64.
	MemberKeyPrefix = "member/"

	// sourceStakingReward and sourceDenomReward prefix the electorate source keys.
	sourceStakingReward = "sr/"
	sourceDenomReward   = "dr/"
)

var (
	ParamsKey = []byte("p_dao")
)

func KeyPrefix(p string) []byte {
	return []byte(p)
}

// DaoCounterKey is the key of the dao id counter inside CounterKeyPrefix.
func DaoCounterKey() []byte {
	return []byte{1}
}

// ProposalCounterKey is the key of the proposal id counter inside CounterKeyPrefix.
func ProposalCounterKey() []byte {
	return []byte{2}
}

// AdminChangeCounterKey is the key of the admin change sequence inside CounterKeyPrefix.
func AdminChangeCounterKey() []byte {
	return []byte{3}
}

// ProposalKey is the key of a Proposal inside ProposalKeyPrefix.
func ProposalKey(proposalId uint64) []byte {
	return sdk.Uint64ToBigEndian(proposalId)
}

// DaoProposalsPrefix is the part of OpenProposalKeyPrefix and DaoProposalKeyPrefix
// keys that holds one DAO's proposals.
func DaoProposalsPrefix(daoId uint64) []byte {
	return sdk.Uint64ToBigEndian(daoId)
}

// DaoProposalKey is the key of a proposal inside OpenProposalKeyPrefix and
// DaoProposalKeyPrefix: {dao_id}/{proposal_id}.
func DaoProposalKey(daoId, proposalId uint64) []byte {
	return append(DaoProposalsPrefix(daoId), sdk.Uint64ToBigEndian(proposalId)...)
}

// JoinKey is the key of a join record inside JoinKeyPrefix. Both parts are
// length-prefixed: sources and addresses have variable lengths.
func JoinKey(source []byte, addr sdk.AccAddress) []byte {
	return append(address.MustLengthPrefix(source), address.MustLengthPrefix(addr.Bytes())...)
}

// SplitSourceAddressKey splits a JoinKey, or a VoteIndexKey, into its source
// and address and whatever follows them (the proposal id of a VoteIndexKey).
func SplitSourceAddressKey(key []byte) (source []byte, addr sdk.AccAddress, rest []byte) {
	sourceLen := int(key[0])
	source = key[1 : 1+sourceLen]
	key = key[1+sourceLen:]

	addrLen := int(key[0])

	return source, key[1 : 1+addrLen], key[1+addrLen:]
}

// SourcePrefix is the length-prefixed source that starts every key of
// OpenSourceKeyPrefix, and the source part of the TopUpKeyPrefix keys.
func SourcePrefix(source []byte) []byte {
	return address.MustLengthPrefix(source)
}

// OpenSourceKey is the key of an open-proposal index entry inside
// OpenSourceKeyPrefix: {source}/{submit_height}/{proposal_id}. Heights are
// never negative, so their big-endian bytes sort in height order.
func OpenSourceKey(source []byte, submitHeight int64, proposalId uint64) []byte {
	return append(OpenSourceHeightKey(source, submitHeight), sdk.Uint64ToBigEndian(proposalId)...)
}

// OpenSourceHeightKey is the part of an OpenSourceKey up to the submit height:
// the first key of the entries at that height.
func OpenSourceHeightKey(source []byte, submitHeight int64) []byte {
	//nolint:gosec // block heights are never negative
	return append(SourcePrefix(source), sdk.Uint64ToBigEndian(uint64(submitHeight))...)
}

// TopUpPrefix is the part of TopUpKeyPrefix keys that holds one address's
// records on a source: {source}/{address}/.
func TopUpPrefix(source []byte, addr sdk.AccAddress) []byte {
	return JoinKey(source, addr)
}

// TopUpKey is the key of a top-up record inside TopUpKeyPrefix:
// {source}/{address}/{height}.
func TopUpKey(source []byte, addr sdk.AccAddress, height int64) []byte {
	//nolint:gosec // block heights are never negative
	return append(TopUpPrefix(source, addr), sdk.Uint64ToBigEndian(uint64(height))...)
}

// MaxSourceKeyLength is the longest source a length-prefixed key part holds.
const MaxSourceKeyLength = address.MaxAddrLen

// ValidSourceKeyLength reports whether the source fits a length-prefixed key
// part (at most MaxSourceKeyLength bytes).
func ValidSourceKeyLength(source string) bool {
	return len(source) <= MaxSourceKeyLength
}

// validateSourceKeyLengths checks that every source of the electorate fits a
// length-prefixed key part.
func validateSourceKeyLengths(electorate *StakeElectorate) error {
	for _, source := range electorate.Sources() {
		if !ValidSourceKeyLength(string(source)) {
			return fmt.Errorf("source %.20s... is longer than %d bytes", source, MaxSourceKeyLength)
		}
	}

	return nil
}

// ProposalBallotsPrefix is the part of BallotKeyPrefix keys that holds one
// proposal's ballots.
func ProposalBallotsPrefix(proposalId uint64) []byte {
	return sdk.Uint64ToBigEndian(proposalId)
}

// BallotKey is the key of a ballot inside BallotKeyPrefix: {proposal_id}/{voter}.
func BallotKey(proposalId uint64, voter sdk.AccAddress) []byte {
	return append(ProposalBallotsPrefix(proposalId), address.MustLengthPrefix(voter.Bytes())...)
}

// VoteIndexPrefix is the part of VoteIndexKeyPrefix keys that holds one
// address's ballots counting a source: {source}/{address}/.
func VoteIndexPrefix(source []byte, addr sdk.AccAddress) []byte {
	return JoinKey(source, addr)
}

// VoteIndexKey is the key of a vote-index entry inside VoteIndexKeyPrefix:
// {source}/{address}/{proposal_id}.
func VoteIndexKey(source []byte, addr sdk.AccAddress, proposalId uint64) []byte {
	return append(VoteIndexPrefix(source, addr), sdk.Uint64ToBigEndian(proposalId)...)
}

// MemberKey is the key of a member record inside MemberKeyPrefix:
// {dao_id}/{address}.
func MemberKey(daoId uint64, member sdk.AccAddress) []byte {
	return append(sdk.Uint64ToBigEndian(daoId), address.MustLengthPrefix(member.Bytes())...)
}

// SplitMemberKey splits a MemberKey into its dao id and address.
func SplitMemberKey(key []byte) (uint64, sdk.AccAddress) {
	addrLen := int(key[8])

	return sdk.BigEndianToUint64(key[:8]), key[9 : 9+addrLen]
}

// DaoKey is the key of a Dao inside DaoKeyPrefix.
func DaoKey(daoId uint64) []byte {
	return sdk.Uint64ToBigEndian(daoId)
}

// DaoAddressKey is the key of a DAO address inside DaoAddressKeyPrefix.
func DaoAddressKey(daoAddr sdk.AccAddress) []byte {
	return daoAddr.Bytes()
}

// DaoAdminPrefix is the part of DaoAdminKeyPrefix keys that holds one admin's
// DAOs.
func DaoAdminPrefix(admin sdk.AccAddress) []byte {
	return address.MustLengthPrefix(admin.Bytes())
}

// DaoAdminKey is the key of an admin index entry inside DaoAdminKeyPrefix:
// {admin}/{dao_id}.
func DaoAdminKey(admin sdk.AccAddress, daoId uint64) []byte {
	return append(DaoAdminPrefix(admin), sdk.Uint64ToBigEndian(daoId)...)
}

// DaoAddress derives the account address of a DAO from its id.
func DaoAddress(daoId uint64) sdk.AccAddress {
	return address.Module(ModuleName, sdk.Uint64ToBigEndian(daoId))
}

// StakingRewardSource is the source key of a staking reward: sr/{reward_id}.
func StakingRewardSource(rewardId string) []byte {
	return sourceKey(sourceStakingReward, rewardId)
}

// DenomRewardSource is the source key of a Denom Reward: dr/{staking_denom}.
func DenomRewardSource(stakingDenom string) []byte {
	return sourceKey(sourceDenomReward, stakingDenom)
}

// ValidateSource checks the form of a source key: sr/{reward_id} or
// dr/{staking_denom}, with a non-empty id.
func ValidateSource(source string) error {
	for _, kind := range []string{sourceStakingReward, sourceDenomReward} {
		if strings.HasPrefix(source, kind) && len(source) > len(kind) {
			return nil
		}
	}

	return fmt.Errorf("invalid source %q: want %s{reward_id} or %s{staking_denom}", source, sourceStakingReward, sourceDenomReward)
}

// ParseSource splits a source key into its kind and id: the staking reward id
// of sr/{reward_id} (isStakingReward true) or the staking denom of
// dr/{staking_denom}.
func ParseSource(source string) (isStakingReward bool, id string, err error) {
	if err := ValidateSource(source); err != nil {
		return false, "", err
	}

	if id, ok := strings.CutPrefix(source, sourceStakingReward); ok {
		return true, id, nil
	}

	return false, strings.TrimPrefix(source, sourceDenomReward), nil
}

// sourceKey builds every electorate source key, so all stores that refer to a
// source (pins, join records, proposal snapshots) agree on its form.
func sourceKey(kind, id string) []byte {
	return []byte(kind + id)
}
