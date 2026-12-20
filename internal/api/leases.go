package api

import (
	"context"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// Lease is one durable, TTL-backed fleet reservation on a concrete node.
// Either ExclusiveNode is true (whole-node idle maintenance lock for safe model
// swaps; Model is empty and Slots is 0) or Model is a concrete model selector
// on Node with Slots >= 1.
type Lease struct {
	ID            string       `json:"id"`
	Holder        string       `json:"holder,omitempty"`
	Node          model.NodeID `json:"node"`
	Model         string       `json:"model,omitempty"`
	Slots         int          `json:"slots,omitempty"`
	ExclusiveNode bool         `json:"exclusive_node,omitempty"`
	Run           model.RunID  `json:"run,omitempty"`
	Reason        string       `json:"reason,omitempty"`
	CreatedAt     time.Time    `json:"created_at"`
	ExpiresAt     time.Time    `json:"expires_at"`
}

type AcquireLeaseRequest struct {
	Holder        string       `json:"holder,omitempty"`
	Node          model.NodeID `json:"node"`
	Model         string       `json:"model,omitempty"`
	Slots         int          `json:"slots,omitempty"`
	ExclusiveNode bool         `json:"exclusive_node,omitempty"`
	Run           model.RunID  `json:"run,omitempty"`
	TTLSeconds    int          `json:"ttl_seconds,omitempty"`
	Reason        string       `json:"reason,omitempty"`
}

type RenewLeaseRequest struct {
	TTLSeconds int `json:"ttl_seconds,omitempty"`
}

type BindLeaseRequest struct {
	Run model.RunID `json:"run"`
}

func (c *Client) AcquireLease(ctx context.Context, req AcquireLeaseRequest) (*Lease, error) {
	var out Lease
	if err := c.call(ctx, RouteLeaseAcquire, RouteLeaseAcquire.Path, nil, 0, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Leases(ctx context.Context) ([]Lease, error) {
	var out []Lease
	if err := c.call(ctx, RouteLeases, RouteLeases.Path, nil, 0, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) RenewLease(ctx context.Context, id string, req RenewLeaseRequest) (*Lease, error) {
	var out Lease
	if err := c.call(ctx, RouteLeaseRenew, RouteLeaseRenew.Expand(id), nil, 0, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) BindLease(ctx context.Context, id string, run model.RunID) (*Lease, error) {
	var out Lease
	if err := c.call(ctx, RouteLeaseBind, RouteLeaseBind.Expand(id), nil, 0, BindLeaseRequest{Run: run}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ReleaseLease(ctx context.Context, id string) error {
	return c.call(ctx, RouteLeaseRelease, RouteLeaseRelease.Expand(id), nil, 0, nil, nil)
}
