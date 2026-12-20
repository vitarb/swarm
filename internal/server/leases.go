package server

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

const (
	defaultLeaseTTLSeconds = 300
	minLeaseTTLSeconds     = 10
	maxLeaseTTLSeconds     = 3600
)

func newLeaseID(now time.Time) string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("l-%s-%s", now.UTC().Format("060102-150405"), hex.EncodeToString(b[:]))
}

// restoreLeases loads durable reservations from the store before the first
// reconcile, discarding expired entries or leases bound to already-closed runs.
func (e *Engine) restoreLeases() error {
	raw, err := e.st.Leases()
	if err != nil {
		return fmt.Errorf("server: list leases: %w", err)
	}
	now := e.now()
	for id, data := range raw {
		var l api.Lease
		if err := json.Unmarshal(data, &l); err != nil || l.ID == "" || l.Node == "" {
			e.log.Warn("dropping malformed stored lease", "lease", id, "err", err)
			_ = e.st.DeleteLease(id)
			continue
		}
		if !l.ExpiresAt.After(now) {
			_ = e.st.DeleteLease(id)
			continue
		}
		if l.Run != "" {
			rs := e.runs[l.Run]
			if rs == nil || rs.run.Status != model.StatusOpen {
				_ = e.st.DeleteLease(id)
				continue
			}
		}
		e.leases[l.ID] = l
	}
	return nil
}

// pruneExpiredLeasesLocked deletes leases whose ExpiresAt <= now.
// Caller holds e.mu.
func (e *Engine) pruneExpiredLeasesLocked(now time.Time) bool {
	removed := false
	for id, l := range e.leases {
		if !l.ExpiresAt.After(now) {
			delete(e.leases, id)
			_ = e.st.DeleteLease(id)
			removed = true
		}
	}
	return removed
}

// releaseRunLeasesLocked invalidates every lease bound to run. Caller holds e.mu.
func (e *Engine) releaseRunLeasesLocked(run model.RunID) {
	if run == "" {
		return
	}
	for id, l := range e.leases {
		if l.Run == run {
			delete(e.leases, id)
			_ = e.st.DeleteLease(id)
		}
	}
}

func (e *Engine) activeLeasesLocked(now time.Time) []api.Lease {
	out := make([]api.Lease, 0, len(e.leases))
	for _, l := range e.leases {
		if l.ExpiresAt.After(now) {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b api.Lease) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// resolveLeaseModel resolves reqModel on node n across advertised harnesses
// (checking Pi aliases first, then all harness aliases/inventories).
func resolveLeaseModel(n *NodeState, reqModel string) (string, error) {
	want := strings.TrimSpace(reqModel)
	if want == "" {
		return "", invalid("model is required unless exclusive_node is true")
	}
	if strings.ContainsAny(want, "* \t\r\n") {
		return "", invalid("model %q must name one concrete model or alias (wildcards are not allowed; use exclusive_node for whole-node locks)", want)
	}
	offer := Offer{ID: n.ID, Info: n.Info, Inference: n.Inference, Live: true}
	// Prefer pi first since local inference reservations predominantly target pi models.
	order := make([]string, 0, len(n.Info.Harnesses))
	if _, ok := n.Info.Harnesses["pi"]; ok {
		order = append(order, "pi")
	}
	for h := range n.Info.Harnesses {
		if h != "pi" {
			order = append(order, h)
		}
	}
	slices.Sort(order[min(1, len(order)):])
	for _, h := range order {
		hs := n.Info.Harnesses[h]
		if target, isAlias := hs.Aliases[want]; isAlias {
			if concrete, ambig, ok := resolveHarnessModelDetailed(hs.Models, target); ok {
				return concrete, nil
			} else if len(ambig) > 1 {
				return "", invalid("alias %q on node %s is ambiguous (matches %s)", want, n.ID, strings.Join(ambig, ", "))
			}
		}
	}
	for _, h := range order {
		hs := n.Info.Harnesses[h]
		if len(hs.Models) == 0 {
			continue // never accept arbitrary unadvertised names via an empty cloud allowlist
		}
		if concrete, ambig, ok := resolveNodeModelDetailed(offer, h, want); ok && concrete != "" {
			return concrete, nil
		} else if len(ambig) > 1 {
			return "", invalid("model %q on node %s is ambiguous (matches %s); specify provider/model", want, n.ID, strings.Join(ambig, ", "))
		}
	}
	if _, ok := n.Info.ModelLimits[want]; ok {
		return want, nil
	}
	return "", invalid("node %s does not advertise model or alias %q", n.ID, want)
}

func validateLeaseTTL(ttl int) (time.Duration, error) {
	if ttl == 0 {
		ttl = defaultLeaseTTLSeconds
	}
	if ttl < minLeaseTTLSeconds || ttl > maxLeaseTTLSeconds {
		return 0, invalid("ttl_seconds must be between %d and %d (got %d)", minLeaseTTLSeconds, maxLeaseTTLSeconds, ttl)
	}
	return time.Duration(ttl) * time.Second, nil
}

// nodeHasAnyActiveWorkLocked reports whether node has any placed/running/waiting
// non-lost attempt across all runs, any reported live attempt, or any active display job.
func (e *Engine) nodeHasAnyActiveWorkLocked(nodeID model.NodeID, now time.Time) (string, bool) {
	for _, rs := range e.order {
		for _, tid := range rs.run.Order {
			for _, a := range rs.run.Tasks[tid].Attempts {
				if a.Node == nodeID && a.Active() && a.Lost == nil {
					return fmt.Sprintf("attempt %s (%s/%s, %s)", a.ID, rs.id, tid, a.Phase), true
				}
			}
		}
	}
	if n := e.nodes[nodeID]; n != nil && n.Live(now, e.cfg.Lease) && n.Reported {
		for aid := range n.Held {
			if _, att := e.attempt(aid); att != nil && !att.Active() {
				continue
			}
			return fmt.Sprintf("reported live attempt %s", aid), true
		}
	}
	if c := e.conns[nodeID]; c != nil && c.display != nil && now.Before(c.display.until) {
		return fmt.Sprintf("background display job %s", c.display.id()), true
	}
	return "", false
}

// leaseCapacityLimit returns the enforceable scheduling capacity C for (node, concrete).
func leaseCapacityLimit(info api.NodeInfo, concrete string) int {
	if limit := info.ModelLimits[concrete]; limit > 0 {
		return limit
	}
	if info.MaxTasks > 0 {
		return info.MaxTasks
	}
	return 0
}

// AcquireLease grants a durable TTL reservation on a concrete node and persists it
// to bbolt before acknowledging.
func (e *Engine) AcquireLease(req api.AcquireLeaseRequest) (api.Lease, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	e.pruneExpiredLeasesLocked(now)

	if req.Node == "" || !model.ValidName(string(req.Node)) {
		return api.Lease{}, invalid("node is required and must be a valid node name")
	}
	ttl, err := validateLeaseTTL(req.TTLSeconds)
	if err != nil {
		return api.Lease{}, err
	}
	n := e.nodes[req.Node]
	if n == nil {
		return api.Lease{}, notFound("node %q", req.Node)
	}
	if !n.Live(now, e.cfg.Lease) {
		return api.Lease{}, conflict("node %s is offline", req.Node)
	}
	if req.Run != "" {
		rs := e.runs[req.Run]
		if rs == nil {
			return api.Lease{}, notFound("run %q", req.Run)
		}
		if rs.run.Status != model.StatusOpen {
			return api.Lease{}, apiError(model.ErrClosed)
		}
	}

	lease := api.Lease{
		ID:            newLeaseID(now),
		Holder:        strings.TrimSpace(req.Holder),
		Node:          req.Node,
		ExclusiveNode: req.ExclusiveNode,
		Run:           req.Run,
		Reason:        strings.TrimSpace(req.Reason),
		CreatedAt:     now,
		ExpiresAt:     now.Add(ttl),
	}

	if req.ExclusiveNode {
		if req.Model != "" || req.Slots != 0 {
			return api.Lease{}, invalid("exclusive_node cannot be combined with model or slots")
		}
		if req.Run != "" {
			return api.Lease{}, invalid("exclusive_node maintenance lease cannot be bound to a run")
		}
		for _, existing := range e.leases {
			if existing.Node == req.Node {
				return api.Lease{}, conflict("node %s already has active lease %s (%s)", req.Node, existing.ID, existing.Holder)
			}
		}
		if why, busy := e.nodeHasAnyActiveWorkLocked(req.Node, now); busy {
			return api.Lease{}, conflict("node %s is busy (%s); exclusive_node requires an idle node", req.Node, why)
		}
	} else {
		if req.Slots < 1 {
			return api.Lease{}, invalid("slots must be >= 1 for a model reservation")
		}
		concrete, err := resolveLeaseModel(n, req.Model)
		if err != nil {
			return api.Lease{}, err
		}
		for _, existing := range e.leases {
			if existing.Node != req.Node {
				continue
			}
			if existing.ExclusiveNode {
				return api.Lease{}, conflict("node %s is locked by exclusive_node lease %s", req.Node, existing.ID)
			}
			if modelsConflictGPU(n.Info, concrete, existing.Model) {
				return api.Lease{}, conflict("%s on %s already reserved by conflicting lease %s (%s)",
					sharedGPULabel(n.Info, concrete, existing.Model), req.Node, existing.ID, existing.Model)
			}
		}
		// Reject conflicting GPU work across executing/placed/waiting attempts,
		// live-reported lost attempts, active display jobs, and active external inference.
		cl := e.cluster(now)
		for _, h := range cl.Holdings {
			if h.Node == req.Node && modelsConflictGPU(n.Info, concrete, h.Model) {
				kind := "active attempt"
				if h.Waiting {
					kind = "waiting parent"
				}
				return api.Lease{}, conflict("%s on %s is held by %s on %s",
					sharedGPULabel(n.Info, concrete, h.Model), req.Node, kind, h.Model)
			}
		}
		if c := e.conns[req.Node]; c != nil && c.display != nil && now.Before(c.display.until) {
			dispModel := ""
			if c.display.title != nil {
				dispModel = c.display.title.Model
			} else if c.display.summary != nil {
				dispModel = c.display.summary.request.Model
			}
			if modelsConflictGPU(n.Info, concrete, dispModel) {
				if c.display.acked {
					return api.Lease{}, conflict("%s on %s is busy with background display job on %s",
						sharedGPULabel(n.Info, concrete, dispModel), req.Node, dispModel)
				}
				c.display = nil // unacked ephemeral offer yields immediately to a real lease
			}
		}
		for _, inf := range n.Inference {
			if !modelsConflictGPU(n.Info, concrete, inf.Model) {
				continue
			}
			if inf.State == api.ModelLoading || (inf.State == api.ModelReady && (inf.Busy > 0 || inf.Queued > 0 || inf.Busy == -1)) {
				return api.Lease{}, conflict("%s on %s is busy with external inference on %s (%s)",
					sharedGPULabel(n.Info, concrete, inf.Model), req.Node, inf.Model, inf.State)
			}
		}
		lease.Model = concrete
		lease.Slots = req.Slots

		// Verify committed capacity: E + sum_r max(A_r, R_r) <= C.
		capLimit := leaseCapacityLimit(n.Info, concrete)
		if capLimit > 0 {
			ld := newLoadWithLeases(cl.Holdings, append(e.activeLeasesLocked(now), lease))
			committed := ld.committedModelSlots(req.Node, concrete)
			if committed > capLimit {
				return api.Lease{}, conflict(
					"insufficient capacity on %s for %s: requesting %d slots would commit %d/%d",
					req.Node, concrete, req.Slots, committed, capLimit,
				)
			}
		}
	}

	raw, err := json.Marshal(lease)
	if err != nil {
		return api.Lease{}, err
	}
	if err := e.st.SaveLease(lease.ID, raw); err != nil {
		return api.Lease{}, fmt.Errorf("%w: save lease %s: %v", errStore, lease.ID, err)
	}
	e.leases[lease.ID] = lease
	e.commit()
	return lease, nil
}

func (e *Engine) Leases() []api.Lease {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	if e.pruneExpiredLeasesLocked(now) {
		e.commit()
	}
	return e.activeLeasesLocked(now)
}

func (e *Engine) RenewLease(id string, req api.RenewLeaseRequest) (api.Lease, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	e.pruneExpiredLeasesLocked(now)

	l, ok := e.leases[id]
	if !ok {
		return api.Lease{}, notFound("lease %q (expired or released)", id)
	}
	ttl, err := validateLeaseTTL(req.TTLSeconds)
	if err != nil {
		return api.Lease{}, err
	}
	l.ExpiresAt = now.Add(ttl)
	raw, err := json.Marshal(l)
	if err != nil {
		return api.Lease{}, err
	}
	if err := e.st.SaveLease(l.ID, raw); err != nil {
		return api.Lease{}, fmt.Errorf("%w: save lease %s: %v", errStore, l.ID, err)
	}
	e.leases[l.ID] = l
	return l, nil
}

// BindLease atomically binds an existing unbound model lease to an open run
// before the run declares its tasks, transitioning reserved slots from external E
// to run-owned R_run with zero window for competing runs to steal capacity.
func (e *Engine) BindLease(id string, run model.RunID) (api.Lease, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	e.pruneExpiredLeasesLocked(now)

	l, ok := e.leases[id]
	if !ok {
		return api.Lease{}, notFound("lease %q (expired or released)", id)
	}
	if l.ExclusiveNode {
		return api.Lease{}, invalid("exclusive_node lease %s cannot be bound to a run", id)
	}
	if run == "" {
		return api.Lease{}, invalid("run id is required")
	}
	rs := e.runs[run]
	if rs == nil {
		return api.Lease{}, notFound("run %q", run)
	}
	if rs.run.Status != model.StatusOpen {
		return api.Lease{}, apiError(model.ErrClosed)
	}
	if l.Run != "" && l.Run != run {
		return api.Lease{}, conflict("lease %s is already bound to run %s", id, l.Run)
	}
	l.Run = run
	raw, err := json.Marshal(l)
	if err != nil {
		return api.Lease{}, err
	}
	if err := e.st.SaveLease(l.ID, raw); err != nil {
		return api.Lease{}, fmt.Errorf("%w: save lease %s: %v", errStore, l.ID, err)
	}
	e.leases[l.ID] = l
	e.commit()
	return l, nil
}

func (e *Engine) ReleaseLease(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	e.pruneExpiredLeasesLocked(now)

	if _, ok := e.leases[id]; !ok {
		return notFound("lease %q", id)
	}
	if err := e.st.DeleteLease(id); err != nil {
		return fmt.Errorf("%w: delete lease %s: %v", errStore, id, err)
	}
	delete(e.leases, id)
	e.commit()
	return nil
}
