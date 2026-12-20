package client

import (
	"context"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func (s *Session) AcquireLease(ctx context.Context, req api.AcquireLeaseRequest) (*api.Lease, error) {
	l, err := s.api.AcquireLease(ctx, req)
	if err != nil {
		return nil, s.serverErr(err)
	}
	return l, nil
}

func (s *Session) Leases(ctx context.Context) ([]api.Lease, error) {
	ls, err := s.api.Leases(ctx)
	if err != nil {
		return nil, s.serverErr(err)
	}
	return ls, nil
}

func (s *Session) RenewLease(ctx context.Context, id string, ttlSeconds int) (*api.Lease, error) {
	l, err := s.api.RenewLease(ctx, id, api.RenewLeaseRequest{TTLSeconds: ttlSeconds})
	if err != nil {
		return nil, s.serverErr(err)
	}
	return l, nil
}

func (s *Session) BindLease(ctx context.Context, id string, run model.RunID) (*api.Lease, error) {
	l, err := s.api.BindLease(ctx, id, run)
	if err != nil {
		return nil, s.serverErr(err)
	}
	return l, nil
}

func (s *Session) ReleaseLease(ctx context.Context, id string) error {
	if err := s.api.ReleaseLease(ctx, id); err != nil {
		return s.serverErr(err)
	}
	return nil
}
