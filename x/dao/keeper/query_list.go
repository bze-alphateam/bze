package keeper

import (
	"context"
	"slices"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/bze-alphateam/bze/x/dao/types"
)

func (k Keeper) Daos(goCtx context.Context, req *types.QueryDaosRequest) (*types.QueryDaosResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}

	var daos []types.Dao
	store := k.getPrefixedStore(goCtx, types.KeyPrefix(types.DaoKeyPrefix))
	pageRes, err := query.Paginate(store, req.Pagination, func(_ []byte, value []byte) error {
		var dao types.Dao
		if err := k.cdc.Unmarshal(value, &dao); err != nil {
			return err
		}

		daos = append(daos, dao)

		return nil
	})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryDaosResponse{Daos: daos, Pagination: pageRes}, nil
}

func (k Keeper) DaosByAdmin(goCtx context.Context, req *types.QueryDaosByAdminRequest) (*types.QueryDaosByAdminResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}

	admin, err := sdk.AccAddressFromBech32(req.Admin)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid admin address: %s", err)
	}

	// the index keys below the admin are the dao ids
	var daos []types.Dao
	index := k.getPrefixedStore(goCtx, append(types.KeyPrefix(types.DaoAdminKeyPrefix), types.DaoAdminPrefix(admin)...))
	pageRes, err := query.Paginate(index, req.Pagination, func(key []byte, _ []byte) error {
		dao, found := k.GetDao(goCtx, sdk.BigEndianToUint64(key))
		if !found {
			return status.Errorf(codes.Internal, "admin index names missing dao %d", sdk.BigEndianToUint64(key))
		}

		daos = append(daos, dao)

		return nil
	})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryDaosByAdminResponse{Daos: daos, Pagination: pageRes}, nil
}

func (k Keeper) Proposals(goCtx context.Context, req *types.QueryProposalsRequest) (*types.QueryProposalsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}

	// known statuses only, each once: at most one entry per ProposalStatus value
	var statuses []types.ProposalStatus
	for _, s := range req.Statuses {
		if _, known := types.ProposalStatus_name[int32(s)]; !known {
			return nil, status.Errorf(codes.InvalidArgument, "unknown proposal status %d", s)
		}
		if !slices.Contains(statuses, s) {
			statuses = append(statuses, s)
		}
	}

	// the index keys below the dao are the proposal ids
	var proposals []types.Proposal
	index := k.getPrefixedStore(goCtx, append(types.KeyPrefix(types.DaoProposalKeyPrefix), types.DaoProposalsPrefix(req.DaoId)...))
	pageRes, err := query.FilteredPaginate(index, req.Pagination, func(key []byte, _ []byte, accumulate bool) (bool, error) {
		proposal, found := k.GetProposal(goCtx, sdk.BigEndianToUint64(key))
		if !found {
			return false, status.Errorf(codes.Internal, "proposal index names missing proposal %d", sdk.BigEndianToUint64(key))
		}

		if len(statuses) > 0 && !slices.Contains(statuses, proposal.Status) {
			return false, nil
		}

		if accumulate {
			proposals = append(proposals, proposal)
		}

		return true, nil
	})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryProposalsResponse{Proposals: proposals, Pagination: pageRes}, nil
}

func (k Keeper) Ballots(goCtx context.Context, req *types.QueryBallotsRequest) (*types.QueryBallotsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}

	var ballots []types.Ballot
	store := k.getPrefixedStore(goCtx, append(types.KeyPrefix(types.BallotKeyPrefix), types.ProposalBallotsPrefix(req.ProposalId)...))
	pageRes, err := query.Paginate(store, req.Pagination, func(_ []byte, value []byte) error {
		var ballot types.Ballot
		if err := k.cdc.Unmarshal(value, &ballot); err != nil {
			return err
		}

		ballots = append(ballots, ballot)

		return nil
	})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryBallotsResponse{Ballots: ballots, Pagination: pageRes}, nil
}

func (k Keeper) TopUpRecords(goCtx context.Context, req *types.QueryTopUpRecordsRequest) (*types.QueryTopUpRecordsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}

	if err := types.ValidateSource(req.Source); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if !types.ValidSourceKeyLength(req.Source) {
		return nil, status.Errorf(codes.InvalidArgument, "source is longer than %d bytes", types.MaxSourceKeyLength)
	}

	source := []byte(req.Source)
	keyPrefix := append(types.KeyPrefix(types.TopUpKeyPrefix), types.SourcePrefix(source)...)
	if req.Address != "" {
		addr, err := sdk.AccAddressFromBech32(req.Address)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid address: %s", err)
		}

		keyPrefix = append(types.KeyPrefix(types.TopUpKeyPrefix), types.TopUpPrefix(source, addr)...)
	}

	// keys inside the prefix store lose the part the prefix holds; the record
	// is rebuilt from the full key
	fullPrefix := keyPrefix[len(types.TopUpKeyPrefix):]
	var records []types.TopUpRecord
	pageRes, err := query.Paginate(k.getPrefixedStore(goCtx, keyPrefix), req.Pagination, func(key []byte, value []byte) error {
		records = append(records, topUpRecordFromKey(append(slices.Clone(fullPrefix), key...), value))

		return nil
	})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryTopUpRecordsResponse{Records: records, Pagination: pageRes}, nil
}
