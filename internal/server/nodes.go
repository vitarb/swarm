package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// conn is the engine's side of a node's long-poll.
type conn struct {
	said     []byte        // the last response sent, to tell new from repeated
	lastStop time.Time     // when that response requested a stop, zero otherwise
	wake     chan struct{} // closed and replaced when the node's desired state may have changed
	display  *displayOffer
}

func (c *conn) notify() {
	close(c.wake)
	c.wake = make(chan struct{})
}

func (e *Engine) wakeNodes() {
	for _, c := range e.conns {
		c.notify()
	}
}

// persistedNode excludes live reports, which the node sends again after registration.
type persistedNode struct {
	Info     api.NodeInfo `json:"info"`
	LastSeen time.Time    `json:"lastSeen"`
	Draining bool         `json:"draining"`
}

// saveNode writes the node's durable record. The caller holds e.mu.
func (e *Engine) saveNode(id model.NodeID, node persistedNode) error {
	data, err := json.Marshal(node)
	if err == nil {
		err = e.st.SaveNode(id, data)
	}
	if err != nil {
		return fmt.Errorf("%w: save node %s: %v", errStore, id, err)
	}
	return nil
}

// Register admits a node or a restarted node agent. The protocol must match
// exactly; an epoch older than the one known is refused. A new epoch forgets
// what the node held: it reports afresh, and the lost rule judges the rest.
func (e *Engine) Register(id model.NodeID, info api.NodeInfo) (api.RegisterResponse, error) {
	if info.Protocol != api.ProtocolVersion {
		return api.RegisterResponse{}, &api.Error{Code: api.CodeProtocol,
			Message: fmt.Sprintf("node speaks protocol %d, the server %d", info.Protocol, api.ProtocolVersion)}
	}
	if !model.ValidName(string(id)) {
		return api.RegisterResponse{}, invalidf("node id %q is not a valid name", id)
	}
	// Resolve matching server binary metadata BEFORE taking e.mu so disk I/O
	// or SHA hashing never blocks engine operations.
	var sb *api.BinaryInfo
	if e.cfg.ServerBinary != nil {
		sb = e.cfg.ServerBinary(info.OS, info.Arch)
	}
	willUpdate := info.AutoUpdate && sb != nil && sb.Version != "" && sb.Version != "dev" &&
		info.BinarySHA != "" && sb.SHA256 != "" &&
		!strings.EqualFold(info.BinarySHA, sb.SHA256) &&
		!strings.EqualFold(info.UpdatedMarker, sb.SHA256)

	e.mu.Lock()
	defer e.mu.Unlock()
	n, c := e.nodes[id], e.conns[id]
	if n != nil && info.Epoch < n.Info.Epoch {
		// Epochs only grow on one machine, so this is most likely a second
		// machine with the same name.
		return api.RegisterResponse{}, conflict("node %s is at epoch %d; refusing older epoch %d: if another machine "+
			"uses the name %s, give this one its own with [node] name in its machine config", id, n.Info.Epoch, info.Epoch, id)
	}
	// Save before admitting the node so a failed registration changes nothing.
	now := e.now()
	draining := n != nil && n.Draining
	if err := e.saveNode(id, persistedNode{Info: info, LastSeen: now, Draining: draining}); err != nil {
		return api.RegisterResponse{}, err
	}
	known := n != nil
	expired := known && !n.Live(now, e.cfg.Lease)
	if n == nil {
		n, c = &NodeState{ID: id}, &conn{wake: make(chan struct{})}
		e.nodes[id], e.conns[id] = n, c
	}
	if n.Acked == nil || info.Epoch != n.Info.Epoch {
		e.markNodeRunsDirty(id)
		n.Reported, n.wasLive, n.Held, n.Acked, n.Host = false, false, nil, map[model.AttemptID]bool{}, nil
		n.reconnecting = known
		n.lastPollSeq = info.PollSeq
		n.Inference, c.display = nil, nil
		c.said, c.lastStop = nil, time.Time{}
	} else if expired {
		// Invalidate expired ephemeral telemetry (including stale Waiting flags)
		// before scheduling runs so existing work is reserved conservatively
		// until a fresh poll arrives at this epoch.
		e.markNodeRunsDirty(id)
		n.Reported, n.reconnecting, n.wasLive, n.Held, n.Host = false, true, false, nil, nil
		n.lastPollSeq = info.PollSeq
		n.Inference, c.display = nil, nil
		c.said, c.lastStop = nil, time.Time{}
	} else if info.PollSeq > n.lastPollSeq {
		n.lastPollSeq = info.PollSeq
	}
	if willUpdate && len(n.Held) == 0 {
		if !n.Updating || n.updatingSince.IsZero() {
			n.updatingSince = now
		}
	} else {
		n.updatingSince = time.Time{}
	}
	n.Info, n.LastSeen, n.Restored, n.Updating = info, now, false, willUpdate
	c.notify() // a poll of the old epoch returns and is refused
	e.commit()
	return api.RegisterResponse{
		PollSeconds: int(e.cfg.PollWait / time.Second), LeaseSeconds: int(e.cfg.Lease / time.Second),
		ServerBinary: sb,
	}, nil
}

// A poll after restart must prompt a fresh registration, even at the same epoch.
func (e *Engine) polling(id model.NodeID, epoch uint64) (*NodeState, *conn, error) {
	n := e.nodes[id]
	if n == nil {
		return nil, nil, notFound("node %s is not registered", id)
	}
	if n.Restored {
		return nil, nil, notFound("node %s is not registered: register again after the server restarted", id)
	}
	if epoch != n.Info.Epoch {
		return nil, nil, conflict("node %s is at epoch %d, not %d; register again", id, n.Info.Epoch, epoch)
	}
	return n, e.conns[id], nil
}

// Poll records the node's report, then returns its desired state as soon as
// there is something it has not been told yet, or when the wait (capped by
// Config.PollWait) elapses or the engine shuts down. Everything in the
// response repeats until the node's reports show it took effect.
func (e *Engine) Poll(ctx context.Context, id model.NodeID, req api.PollRequest) (api.PollResponse, error) {
	e.mu.Lock()
	n, c, err := e.polling(id, req.Epoch)
	if err != nil {
		e.mu.Unlock()
		return api.PollResponse{}, err
	}
	// Fence delayed out-of-order polls (e.g. a cancelled Updating=false poll
	// arriving after same-epoch re-registration or drain acknowledgement).
	if req.Seq > 0 {
		if req.Seq <= n.lastPollSeq {
			e.mu.Unlock()
			return api.PollResponse{}, nil
		}
		n.lastPollSeq = req.Seq
	}
	e.report(n, req.Attempts)
	if req.Updating && len(n.Held) == 0 {
		if !n.Updating || n.updatingSince.IsZero() {
			n.updatingSince = e.now()
		}
	} else {
		n.updatingSince = time.Time{}
	}
	n.Updating = req.Updating
	n.Host = cloneHost(req.Host)
	busySlots := 0
	for _, rep := range n.Held {
		if !rep.Waiting {
			busySlots++
		}
	}
	n.recordHostSample(n.Host, busySlots, e.now())
	n.Inference = slices.Clone(req.Inference)
	if req.DisplayID != "" && c.display != nil && c.display.deliveries > 0 && req.DisplayID == c.display.id() {
		c.display.acked = true
	}
	e.acceptTitle(n, c, req.Title)
	e.acceptSummary(n, c, req.Summary)
	e.commit()

	// Count from the last stop response. Progress reports can cancel and
	// replace every pending poll before a per-request timer would expire.
	wait := min(time.Duration(req.WaitSeconds)*time.Second, e.cfg.PollWait)
	if !c.lastStop.IsZero() {
		wait -= time.Since(c.lastStop)
	}
	var timeout <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timeout = t.C
	}
	for fresh := true; ; fresh = false {
		resp := e.desired(n)
		said, _ := json.Marshal(resp)
		// A node takes in assignments and deliveries as it reads a response,
		// so a new poll whose report still lacks them never got the last
		// one: a kick cancels polls in flight, answer and all. Say it again
		// rather than hold it until the wait runs out. Display offers retry
		// at most once while unacknowledged via DisplayID. Stops take effect
		// later and are not repeated within the wait.
		display := resp.Title != nil || resp.Summary != nil
		lost := fresh && (len(resp.Assignments)+len(resp.Deliveries)+len(resp.Interrupt)+len(resp.LiveDiff) > 0 ||
			display && !c.display.acked && c.display.deliveries < 2)
		if timeout == nil || lost || (!empty(resp) && !bytes.Equal(said, c.said)) {
			if display && !c.display.dispatch(&resp, e.now()) {
				c.display = nil
				continue
			}
			c.said, c.lastStop = said, time.Time{}
			if len(resp.Stop) > 0 {
				c.lastStop = time.Now()
			}
			e.mu.Unlock()
			return resp, nil
		}
		wake := c.wake
		e.mu.Unlock()
		select {
		case <-wake:
		case <-timeout:
			timeout = nil
		case <-e.quit:
			timeout = nil
		case <-ctx.Done():
			return api.PollResponse{}, ctx.Err()
		}
		e.mu.Lock()
		if n, c, err = e.polling(id, req.Epoch); err != nil {
			e.mu.Unlock()
			return api.PollResponse{}, err
		}
	}
}

func empty(r api.PollResponse) bool {
	return r.Title == nil && r.Summary == nil && !r.Drain &&
		len(r.Assignments)+len(r.Stop)+len(r.Unknown)+len(r.Deliveries)+len(r.Interrupt)+len(r.LiveDiff) == 0
}

// report takes in what the node holds. A changed report marks the run's live
// data for publishing; reporting an attempt acknowledges its assignment.
func (e *Engine) report(n *NodeState, reports []api.AttemptReport) {
	now := e.now()
	held := make(map[model.AttemptID]api.AttemptReport, len(reports))
	for _, r := range reports {
		held[r.Attempt] = r
		rs, a := e.attempt(r.Attempt)
		if a == nil || a.Node != n.ID {
			continue
		}
		n.Acked[r.Attempt] = true
		rs.recordProgress(r.Attempt, r.Progress)
		if a.Active() && a.Lost == nil {
			rs.recordPhase(r.Attempt, api.NormalizePhase(r.Stage, r.Progress.Phase, r.Waiting), now)
		}
		if old, ok := n.Held[r.Attempt]; !ok || !reflect.DeepEqual(old, r) {
			rs.live = true
		}
	}
	for id := range n.Held {
		if rs, _ := e.attempt(id); rs != nil && !hasKey(held, id) {
			rs.live = true
		}
	}
	if n.reconnecting {
		n.reconnecting = false
		e.markNodeRunsDirty(n.ID)
	}
	n.Held, n.Reported, n.LastSeen = held, true, now
}

func hasKey[K comparable, V any](m map[K]V, k K) bool {
	_, ok := m[k]
	return ok
}

// desired is what the node must do now: run its unacknowledged assignments,
// stop what must stop, discard what the server does not know, and deliver
// the messages each attempt is owed.
func (e *Engine) desired(n *NodeState) api.PollResponse {
	resp := api.PollResponse{Drain: n.Draining}
	for _, id := range slices.Sorted(maps.Keys(n.Held)) {
		rs, a := e.attempt(id)
		switch {
		case a == nil && e.skippedAttempt(id):
			continue // leave the spool alone until the run can be replayed
		case a == nil || a.Node != n.ID:
			resp.Unknown = append(resp.Unknown, id)
		case !a.Active() || MustStop(rs.run, a):
			resp.Stop = append(resp.Stop, id)
		default:
			if msgs := rs.owedForAttempt(a, n.Held[id].Inbox); len(msgs) > 0 {
				resp.Deliveries = append(resp.Deliveries, api.Delivery{Attempt: id, Messages: msgs})
			}
			if seq := e.interrupts[id]; seq > n.Held[id].InterruptSeq {
				resp.Interrupt = append(resp.Interrupt, api.InterruptRequest{Attempt: id, Seq: seq})
			}
		}
	}
	for _, reqID := range slices.Sorted(maps.Keys(e.liveDiffs)) {
		w := e.liveDiffs[reqID]
		if w.node == n.ID && hasKey(n.Held, w.attempt) {
			resp.LiveDiff = append(resp.LiveDiff, api.LiveDiffRequest{Attempt: w.attempt, RequestID: reqID})
		}
	}
	for _, rs := range e.order {
		if quiet(rs.run) {
			continue
		}
		for _, tid := range rs.run.Order {
			for _, a := range rs.run.Tasks[tid].Attempts {
				if offered(n, a) && !MustStop(rs.run, a) {
					asg := assignment(rs.run, a)
					if e.cfg.Authorize == nil || e.permitDispatch(a, &asg) {
						resp.Assignments = append(resp.Assignments, asg)
					}
				}
			}
		}
	}
	e.offerDisplay(n, &resp)
	return resp
}

// offered reports whether an assignment is still to be offered to the node:
// placed there at its current epoch and not yet acknowledged.
func offered(n *NodeState, a *model.Attempt) bool {
	return a.Phase == model.PhasePlaced && a.Lost == nil && a.Node == n.ID &&
		a.Epoch == n.Info.Epoch && !n.Acked[a.ID]
}

// Records applies lifecycle records of an attempt in seq order. Records at or
// below the acknowledged seq are skipped, so a repeated batch is harmless.
func (e *Engine) Records(id model.AttemptID, req api.RecordsRequest) (api.RecordsResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, a := e.attempt(id)
	if a == nil {
		return api.RecordsResponse{}, e.missingAttempt(id)
	}
	if a.Node != req.Node {
		return api.RecordsResponse{}, conflict("attempt %s is placed on node %s, not %s", id, a.Node, req.Node)
	}
	if n := e.nodes[req.Node]; n != nil && req.Epoch < n.Info.Epoch {
		return api.RecordsResponse{}, conflict("node %s is at epoch %d; refusing records from epoch %d", req.Node, n.Info.Epoch, req.Epoch)
	}
	acked := rs.recorded(id)
	resp := api.RecordsResponse{Acked: acked}
	var evs []model.Event
	for _, r := range req.Records {
		if r.Seq <= acked {
			continue
		}
		if r.Seq != acked+1 {
			return resp, conflict("attempt %s: record %d is out of order; next is %d", id, r.Seq, acked+1)
		}
		ev, err := recordEvent(id, req.Node, r)
		if err != nil {
			return resp, apiError(err)
		}
		if fin, ok := ev.Body.(*model.AttemptFinished); ok && fin.Error != nil && fin.Error.Infra && fin.Error.Code == model.FailPrepare {
			if t := rs.run.Tasks[a.Task]; t != nil && !e.hasUntriedNode(rs.run, t, a.Node) {
				errCopy := *fin.Error
				errCopy.Infra = false
				fin.Error = &errCopy
			}
		}
		evs = append(evs, ev)
		acked++
	}
	if _, err := e.appendBatch(rs, evs); err != nil {
		return resp, apiError(err)
	}
	e.commit()
	return api.RecordsResponse{Acked: acked}, nil
}

// hasUntriedNode reports whether the scheduler would have a node to send a
// retry of t to other than the ones already failed, the node reporting this
// prepare failure included. Prepare errors (e.g. an expired login on one node)
// retry only when another node can take the attempt.
func (e *Engine) hasUntriedNode(run *model.Run, t *model.Task, failed model.NodeID) bool {
	w := wantFor(run, t, 0, "")
	if w.Avoid == nil {
		w.Avoid = map[model.NodeID]bool{}
	}
	w.Avoid[failed] = true
	now := e.now()
	live := func(n *NodeState) bool { return n.Live(now, e.cfg.timing().Lease) }
	feasible, _ := filter(w, offers(e.nodes, now, live))
	online, _ := assessOnlineCandidates(w, feasible)
	for _, c := range online {
		if !w.Avoid[c.node.ID] {
			return true
		}
	}
	return false
}

// recorded is the highest seq up to which the node's records are applied. It
// is read from the records' keys in the log, so it survives a restart and
// never counts what the server finished on its own.
func (rs *runState) recorded(id model.AttemptID) uint64 {
	var n uint64
	for hasKey(rs.keys, recordKey(id, n+1)) {
		n++
	}
	return n
}

func recordKey(id model.AttemptID, seq uint64) string { return fmt.Sprintf("record/%s/%d", id, seq) }

func recordEvent(id model.AttemptID, node model.NodeID, r api.Record) (model.Event, error) {
	ev := model.Event{Actor: model.ActorNode(node), Key: recordKey(id, r.Seq)}
	switch {
	case r.Started != nil && r.Finished == nil:
		b := *r.Started
		b.Attempt, ev.Body = id, &b
	case r.Finished != nil && r.Started == nil:
		b := *r.Finished
		b.Attempt, ev.Body = id, &b
	default:
		return ev, invalidf("record %d must carry exactly one of started, finished", r.Seq)
	}
	return ev, nil
}

// Drain stops or resumes new placements on a node. Attempts on it continue.
func (e *Engine) Drain(id model.NodeID, drain bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := e.nodes[id]
	if n == nil {
		return notFound("node %s is not registered", id)
	}
	// The record is durable before the flag takes effect.
	if err := e.saveNode(id, persistedNode{Info: n.Info, LastSeen: n.LastSeen, Draining: drain}); err != nil {
		return err
	}
	n.Draining = drain
	e.conns[id].notify()
	e.commit()
	return nil
}

// Forget drops a node that left, so it is not listed as offline until
// retention forgets it. Attempts placed on it are judged by the lost rule;
// a node that registers again is simply new.
func (e *Engine) Forget(id model.NodeID) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.conns[id]
	if c == nil {
		return notFound("node %s is not registered", id)
	}
	if err := e.st.DeleteNode(id); err != nil {
		return fmt.Errorf("%w: forget node %s: %v", errStore, id, err)
	}
	c.notify() // a poll in flight returns and is refused
	delete(e.nodes, id)
	delete(e.conns, id)
	e.commit()
	return nil
}

// HasNode reports whether node id currently exists in the engine's registry.
func (e *Engine) HasNode(id model.NodeID) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.nodes[id] != nil
}

// ForgetIdle atomically verifies under e.mu that node id holds zero active
// attempts and removes its registration. Used by --replace and idle leave so a
// concurrent declaration or reconnection cannot place work between the idle
// check and retirement.
func (e *Engine) ForgetIdle(id model.NodeID) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.conns[id]
	if c == nil {
		return notFound("node %s is not registered", id)
	}
	cl := e.cluster(e.now())
	active := 0
	for _, h := range cl.Holdings {
		if h.Node == id {
			active++
		}
	}
	if active > 0 {
		return conflict("cannot retire node %s while it still holds %d active attempt(s); drain and wait for them to finish first", id, active)
	}
	if err := e.st.DeleteNode(id); err != nil {
		return fmt.Errorf("%w: forget node %s: %v", errStore, id, err)
	}
	c.notify()
	delete(e.nodes, id)
	delete(e.conns, id)
	e.commit()
	return nil
}

// CheckAttemptNode verifies attempt id belongs to node, preserving
// missingAttempt's retryable CodeInternal error for temporarily skipped runs
// so a scoped node never discards a recoverable attempt spool.
func (e *Engine) CheckAttemptNode(id model.AttemptID, node model.NodeID, requireActive bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, a := e.attempt(id)
	if a == nil {
		return e.missingAttempt(id)
	}
	if a.Node != node {
		return forbidden("attempt %s belongs to another node", id)
	}
	if requireActive && !a.Active() {
		return forbidden("attempt %s is not active", id)
	}
	return nil
}

// Nodes lists every registered node with what it holds.
func (e *Engine) Nodes() []api.NodeView {
	e.mu.Lock()
	now := e.now()
	cl := e.cluster(now)
	var out []api.NodeView
	for _, n := range sortedNodes(e.nodes) {
		v := api.NodeView{ID: n.ID, State: api.NodeReady, Info: n.Info, LastSeen: n.LastSeen}
		switch {
		case !n.Live(now, e.cfg.Lease):
			v.State = api.NodeOffline
		case n.Draining:
			v.State = api.NodeDraining
		}
		type activeKey struct {
			harness, model string
		}
		activeCounts := map[activeKey]int{}
		for _, h := range cl.Holdings {
			if h.Node != n.ID {
				continue
			}
			v.Attempts++
			v.ReservedMiB += h.Res.MemoryMiB
			if h.Waiting {
				v.Waiting++
			} else {
				v.ReservedCPU += h.Res.CPU
				if h.Model != "" {
					activeCounts[activeKey{h.Harness, h.Model}]++
				}
			}
		}
		if len(activeCounts) > 0 {
			for k, count := range activeCounts {
				v.ActiveModels = append(v.ActiveModels, api.ActiveModel{
					Harness:  k.harness,
					Model:    k.model,
					Locality: api.ModelLocality(k.harness, k.model, n.Inference),
					Count:    count,
				})
			}
			slices.SortFunc(v.ActiveModels, func(a, b api.ActiveModel) int {
				return cmp.Or(
					cmp.Compare(a.Locality, b.Locality),
					cmp.Compare(a.Harness, b.Harness),
					cmp.Compare(a.Model, b.Model),
				)
			})
		}
		if v.State != api.NodeOffline {
			v.Updating = n.Updating
			v.Host = cloneHost(n.Host)
			v.History = slices.Clone(n.samples)
			v.Inference = slices.Clone(n.Inference)
			if n.Reported {
				for _, rep := range n.Held {
					v.LiveMiB += rep.Progress.MemoryMiB
				}
			}
		}
		out = append(out, v)
	}
	serverVersion := e.cfg.ServerVersion
	serverBinary := e.cfg.ServerBinary
	e.mu.Unlock()

	// Resolve binary metadata outside e.mu, caching per (os, arch) across the fleet.
	type plat struct{ os, arch string }
	resolved := map[plat]*api.BinaryInfo{}
	for i := range out {
		if out[i].State == api.NodeOffline {
			continue
		}
		info := out[i].Info
		var sb *api.BinaryInfo
		if serverBinary != nil {
			k := plat{info.OS, info.Arch}
			var seen bool
			if sb, seen = resolved[k]; !seen {
				sb = serverBinary(info.OS, info.Arch)
				resolved[k] = sb
			}
		}
		out[i].Outdated = nodeOutdated(info, sb, serverVersion)
	}
	return out
}

func nodeOutdated(info api.NodeInfo, sb *api.BinaryInfo, serverVersion string) bool {
	if sb != nil && sb.Version != "" && sb.Version != "dev" {
		if info.BinarySHA != "" && sb.SHA256 != "" {
			return !strings.EqualFold(info.BinarySHA, sb.SHA256)
		}
		return info.Version != "" && info.Version != sb.Version
	}
	return serverVersion != "" && serverVersion != "dev" && info.Version != "" && info.Version != serverVersion
}
