// Package server is swarm's control plane: the single owner of run state. The
// Engine folds every run's event log, runs the reconciler and scheduler, and
// answers nodes, the Lead and attempt-scoped callers. It speaks the types of
// internal/api; HTTP handlers live elsewhere.
package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Caller is who makes a run-scoped call. Attempt scopes a call to an agent
// sandbox; Member+ClientID binds an external participant call to a joined
// member on the run.
type Caller struct {
	Context  context.Context
	Attempt  model.AttemptID
	Member   string
	ClientID string
}

// memberStaleAfter is how long a member with no calls or waits is considered
// stale for presence displays and close/takeover ergonomics.
const memberStaleAfter = 15 * time.Minute

// Engine owns all folded state behind one mutex. Writers take it for the whole
// write path; readers of run views and events never do: they read published
// snapshots.
type Engine struct {
	mu      sync.Mutex
	st      Store
	cfg     Config
	now     func() time.Time
	since   time.Time
	log     *slog.Logger
	decider func(*model.Run, *Cluster, time.Time) Decision // Decide; tests replace it to inject reconciler bugs

	runs          map[model.RunID]*runState
	skipped       map[model.RunID]bool // known to the store but unavailable after replay
	order         []*runState          // by creation
	attempts      map[model.AttemptID]model.RunID
	runKeys       map[string]model.RunID // CreateRun keys of open runs
	nodes         map[model.NodeID]*NodeState
	leases        map[string]api.Lease
	placements    map[model.AttemptID]*api.PlacementRecord
	alertAcks     map[string]alertAck
	conns         map[model.NodeID]*conn
	interrupts    map[model.AttemptID]uint64
	liveDiffs     map[string]*liveDiffWaiter
	obs           *obsStore
	policy        PolicySnapshot
	summaryFunnel api.SummaryFunnel
	loading       bool
	appended      bool      // an event was applied since the last commit
	swept         time.Time // last retention sweep

	// A failed fold still leaves usable references. A failed read does not.
	skippedArtifacts []model.Digest
	skippedCommits   []model.GitHash
	pruneBlocked     bool

	dispatch map[model.AttemptID]*dispatchCheck
	authCtx  context.Context
	stopAuth context.CancelFunc

	feeds feeds
	quit  chan struct{}
	once  sync.Once
}

// runState is one run's folded state and bookkeeping.
type runState struct {
	id              model.RunID
	run             *model.Run
	keys            map[string]uint64 // idempotency key -> seq
	events          []model.Event
	inboxes         inboxIndex[model.TaskID]
	boardNotices    inboxIndex[model.AttemptID]
	pending         map[model.TaskID]string
	starved         map[model.AttemptID]time.Time       // Cluster.Starved for this run
	lastProgress    map[model.AttemptID]api.Progress    // monotonic cumulative progress per active/lost attempt
	phases          map[model.AttemptID][]api.PhaseSpan // ephemeral normalized phase intervals per attempt
	memberSeen      map[string]time.Time                // ephemeral last-seen per member id (never persisted)
	dirty           bool                                // events or pending reasons changed since the last publish
	live            bool                                // node reports changed since the last publish
	pubAt           time.Time                           // last publish
	feed            *feed
	fault           string        // why the reconciler stopped on this run; cleared by its next event
	title           *api.RunTitle // optional display wording, never part of the event log
	titleAfter      time.Time
	titleInputs     []string // source of the current label or pending request
	timeline        milestoneLog
	facts, insights []api.Milestone // event projection and optional, in-memory annotations
	summarySources  []summarySource // newest first, before merging adjacent facts
	summarySeq      uint64          // last evidence batch completed or explicitly declined
	summaryAfter    time.Time
}

var errStore = errors.New("store")

// New folds every run from the store, reconciles, and publishes. A run that
// does not fold is logged and skipped.
func New(st Store, cfg Config, now func() time.Time) (*Engine, error) {
	e := &Engine{
		st: st, cfg: cfg.withDefaults(), now: now, since: now(), log: cfg.Log, decider: Decide,
		runs: map[model.RunID]*runState{}, skipped: map[model.RunID]bool{}, attempts: map[model.AttemptID]model.RunID{},
		runKeys: map[string]model.RunID{}, nodes: map[model.NodeID]*NodeState{}, leases: map[string]api.Lease{},
		placements: map[model.AttemptID]*api.PlacementRecord{}, alertAcks: map[string]alertAck{}, conns: map[model.NodeID]*conn{},
		interrupts: map[model.AttemptID]uint64{}, liveDiffs: map[string]*liveDiffWaiter{},
		obs: newObsStore(),
		policy: PolicySnapshot{
			Models:    maps.Clone(cfg.Models),
			Scheduler: normalizeSchedulerPolicy(cfg.Scheduler),
			Rev:       1,
			LoadedAt:  now(),
		},
		loading: true,
		feeds:   feeds{m: map[model.RunID]*feed{}}, quit: make(chan struct{}),
	}
	ids, err := st.Runs()
	if e.log == nil {
		e.log = slog.New(slog.DiscardHandler)
	}
	if err != nil {
		return nil, fmt.Errorf("server: list runs: %w", err)
	}
	// A run that no longer folds, under a newer binary's stricter rules say,
	// is skipped rather than lock the user out of every other run. Its events
	// stay in the store as they are.
	for _, id := range ids {
		if err := e.load(id); err != nil {
			e.skipped[id] = true
			e.log.Error("skipping a run that does not load", "run", id, "err", err)
		}
	}
	slices.SortFunc(e.order, func(a, b *runState) int {
		return cmp.Or(a.run.Created.Compare(b.run.Created), cmp.Compare(a.id, b.id))
	})
	e.obs.rebuild(e.order)
	e.loading = false
	if err := e.restoreNodes(); err != nil {
		return nil, err
	}
	if err := e.restoreLeases(); err != nil {
		return nil, err
	}
	if err := e.restorePlacements(); err != nil {
		return nil, err
	}
	if err := e.restoreAlertAcks(); err != nil {
		return nil, err
	}
	if cfg.Authorize != nil {
		e.dispatch = make(map[model.AttemptID]*dispatchCheck)
	}
	e.authCtx, e.stopAuth = context.WithCancel(context.Background())
	e.mu.Lock()
	defer e.mu.Unlock()
	e.commit() // loading marked every run dirty, so this publishes them all
	return e, nil
}

func (e *Engine) load(id model.RunID) error {
	events, err := e.st.Events(id, 0)
	if err != nil {
		e.pruneBlocked = true
		return fmt.Errorf("server: read run %s (run pruning suspended): %w", id, err)
	}
	run, err := model.Fold(events)
	if err != nil {
		a, c := model.EventRefs(events)
		e.skippedArtifacts = append(e.skippedArtifacts, a...)
		e.skippedCommits = append(e.skippedCommits, c...)
		return fmt.Errorf("server: fold run %s: %w", id, err)
	}
	rs := newRunState(id, run)
	e.add(rs)
	for _, ev := range events {
		e.index(rs, ev)
	}
	return nil
}

// restoreNodes recovers registrations without reviving their leases.
func (e *Engine) restoreNodes() error {
	data, err := e.st.Nodes()
	if err != nil {
		return fmt.Errorf("server: restore nodes: %w", err)
	}
	for id, raw := range data {
		var p persistedNode
		if err := json.Unmarshal(raw, &p); err != nil {
			e.log.Error("skipping a node record that does not parse", "node", id, "err", err)
			continue
		}
		if p.Info.Protocol == 0 || !model.ValidName(string(id)) {
			e.log.Error("skipping a malformed node record", "node", id)
			continue
		}
		lastSeen := p.LastSeen
		if lastSeen.IsZero() {
			lastSeen = e.since // never seen: the lease clock starts now
		}
		e.nodes[id] = &NodeState{ID: id, Info: p.Info, LastSeen: lastSeen, Draining: p.Draining,
			Restored: true, reconnecting: true}
		e.conns[id] = &conn{wake: make(chan struct{})}
	}
	return nil
}

func newRunState(id model.RunID, run *model.Run) *runState {
	return &runState{
		id: id, run: run,
		keys:         map[string]uint64{},
		inboxes:      make(inboxIndex[model.TaskID]),
		boardNotices: make(inboxIndex[model.AttemptID]),
		lastProgress: map[model.AttemptID]api.Progress{},
		feed:         &feed{},
	}
}

func (rs *runState) recordProgress(id model.AttemptID, p api.Progress) {
	cum := cumulativeProgress(p)
	if !hasCumulative(cum) {
		return
	}
	prev := rs.lastProgress[id]
	prev.Turns = max(prev.Turns, cum.Turns)
	prev.ToolCalls = max(prev.ToolCalls, cum.ToolCalls)
	prev.ToolErrors = max(prev.ToolErrors, cum.ToolErrors)
	prev.PeakMemoryMiB = max(prev.PeakMemoryMiB, cum.PeakMemoryMiB)
	prev.CPUSeconds = max(prev.CPUSeconds, cum.CPUSeconds)
	prev.EditCount = max(prev.EditCount, cum.EditCount)
	if len(cum.EditedFiles) > 0 {
		prev.EditedFiles = slices.Clone(cum.EditedFiles)
	}
	// A sparse poll can omit previously known buckets. Keep the latest
	// explicit values, including corrections to a harness's earlier report.
	if hasUsage(cum.Usage) {
		u := &prev.Usage
		if v := cum.Usage.InputTokens; v != nil {
			u.InputTokens = new(*v)
		}
		if v := cum.Usage.OutputTokens; v != nil {
			u.OutputTokens = new(*v)
		}
		if v := cum.Usage.CacheReadTokens; v != nil {
			u.CacheReadTokens = new(*v)
		}
		if v := cum.Usage.CacheWriteTokens; v != nil {
			u.CacheWriteTokens = new(*v)
		}
		u.Partial = cum.Usage.Partial
	}
	rs.lastProgress[id] = prev
}

// add registers a run's state. Its feed becomes visible at the first publish.
func (e *Engine) add(rs *runState) {
	e.runs[rs.id] = rs
	e.order = append(e.order, rs)
}

// append is the write path for one event: key dedupe, check, store, apply.
// The caller holds e.mu and calls commit afterwards.
func (e *Engine) append(rs *runState, ev model.Event) (uint64, error) {
	if seq, ok := rs.keys[ev.Key]; ok && ev.Key != "" {
		return seq, nil
	}
	ev.Seq, ev.Time = rs.run.Seq+1, e.now()
	if err := rs.run.Check(ev); err != nil {
		return 0, err
	}
	seq, dup, err := e.st.Append(rs.id, ev)
	if err != nil {
		return 0, fmt.Errorf("%w: append to run %s: %v", errStore, rs.id, err)
	}
	if dup {
		return seq, nil
	}
	if err := rs.run.Apply(ev); err != nil {
		panic(fmt.Sprintf("server: run %s: event %d %s is stored but does not apply: %v", rs.id, ev.Seq, ev.Type(), err))
	}
	e.index(rs, ev)
	rs.fault = "" // only an event from outside the reconciler reaches a faulted run: try again
	return ev.Seq, nil
}

// appendBatch validates new events on a copy before committing them together.
// The caller holds e.mu. The result is the last applied seq, or zero if none.
func (e *Engine) appendBatch(rs *runState, evs []model.Event) (uint64, error) {
	if len(evs) == 0 {
		return 0, nil
	}
	scratch := rs.run.Fork()
	seen := map[string]bool{} // keys the batch itself carries
	kept := make([]model.Event, 0, len(evs))
	for _, ev := range evs {
		if ev.Key != "" {
			if _, ok := rs.keys[ev.Key]; ok || seen[ev.Key] {
				continue // the earlier event already carries this key
			}
			seen[ev.Key] = true
		}
		ev.Seq, ev.Time = scratch.Seq+1, e.now()
		if err := scratch.Apply(ev); err != nil {
			return 0, err
		}
		kept = append(kept, ev)
	}
	if len(kept) == 0 {
		return 0, nil
	}
	_, dups, err := e.st.AppendBatch(rs.id, kept)
	if err != nil {
		return 0, fmt.Errorf("%w: append to run %s: %v", errStore, rs.id, err)
	}
	var last uint64
	for i, ev := range kept {
		if dups[i] {
			continue // the store saw the key in an earlier transaction
		}
		if err := rs.run.Apply(ev); err != nil {
			panic(fmt.Sprintf("server: run %s: event %d %s is stored but does not apply: %v", rs.id, ev.Seq, ev.Type(), err))
		}
		e.index(rs, ev)
		last = ev.Seq
	}
	rs.fault = "" // only an event from outside the reconciler reaches a faulted run: try again
	return last, nil
}

// index records an applied event in the engine's lookups.
func (e *Engine) index(rs *runState, ev model.Event) {
	if ev.Key != "" {
		rs.keys[ev.Key] = ev.Seq
	}
	rs.events = append(rs.events, ev)
	rs.dirty, e.appended = true, true
	switch b := ev.Body.(type) {
	case *model.RunCreated:
		if key, ok := strings.CutPrefix(ev.Key, runKeyPrefix); ok && rs.run.Status == model.StatusOpen {
			e.runKeys[key] = rs.id
		}
	case *model.TaskDeclared:
		if b.Spec.Kind == model.KindAgent && rs.titleInputs != nil && !slices.Equal(rs.titleInputs, titleInputs(rs.run)) {
			rs.title, rs.titleInputs, rs.titleAfter = nil, nil, time.Time{}
			for _, c := range e.conns {
				if c.display != nil && c.display.title != nil && c.display.run == rs.id {
					c.display = nil
				}
			}
		}
	case *model.RunClosed:
		maps.DeleteFunc(e.runKeys, func(_ string, id model.RunID) bool { return id == rs.id })
		e.releaseRunLeasesLocked(rs.id)
	case *model.AttemptCreated:
		e.attempts[b.Attempt] = rs.id
	case *model.AttemptFinished:
		delete(rs.lastProgress, b.Attempt)
		delete(e.interrupts, b.Attempt)
		e.abortLiveDiffsLocked(b.Attempt, "attempt finished before live diff completed")
		rs.closePhase(b.Attempt, ev.Time)
		if !e.loading {
			e.obs.recordFinished(rs, ev, b, e.policy.Rev)
		}
	case *model.AttemptLost:
		delete(e.interrupts, b.Attempt)
		e.abortLiveDiffsLocked(b.Attempt, "attempt lost before live diff completed")
		rs.closePhase(b.Attempt, ev.Time)
	case *model.MessagePosted:
		for _, to := range b.Recipients {
			if !model.IsLeadActor(to) {
				rs.inboxes.add(model.TaskID(to), ev.Seq)
			}
		}
		for _, id := range b.NotifyAttempts {
			rs.boardNotices.add(id, ev.Seq)
		}
		if !e.loading && b.To == model.AddrBoard {
			e.obs.applyRunBoardStats(rs)
		}
	case *model.TaskCancelled, *model.TaskAccepted:
		if !e.loading {
			e.obs.applyRunBoardStats(rs)
		}
	}
}

// commit finishes every write: reconcile to a fixed point, publish what
// changed, wake nodes whose desired state may have changed.
func (e *Engine) commit() {
	e.pruneExpiredLeasesLocked(e.now())
	e.settleDispatch()
	e.settle()
	now := e.now()
	e.syncNodeLiveness(now)
	for _, rs := range e.order {
		if rs.dirty || (rs.live && now.Sub(rs.pubAt) >= liveInterval) {
			e.publish(rs, now)
		}
	}
	if e.appended {
		e.appended = false
		e.wakeNodes()
	}
}

// markNodeRunsDirty marks every run with an active attempt on nodeID dirty so
// snapshots refresh immediately on node disconnect, lease expiry, or reconnect.
func (e *Engine) markNodeRunsDirty(nodeID model.NodeID) {
	for _, rs := range e.order {
		for _, tid := range rs.run.Order {
			for _, a := range rs.run.Tasks[tid].Attempts {
				if a.Active() && a.Node == nodeID {
					rs.dirty = true
					break
				}
			}
		}
	}
}

// syncNodeLiveness marks runs dirty when any node's lease transitions between
// live and expired, so published snapshots switch active attempts to
// reconnecting on expiry and restore live presence immediately on reconnection.
func (e *Engine) syncNodeLiveness(now time.Time) {
	for _, n := range e.nodes {
		liveNow := n.Live(now, e.cfg.Lease) && !n.reconnecting
		if liveNow == n.wasLive {
			continue
		}
		n.wasLive = liveNow
		e.markNodeRunsDirty(n.ID)
	}
}

// settle runs the reconciler over every run until no rule fires anywhere. A
// change in one run can let another place an attempt, so passes repeat.
func (e *Engine) settle() {
	for {
		moved := false
		for _, rs := range e.order {
			if rs.fault == "" && !quiet(rs.run) && e.reconcile(rs) {
				moved = true
			}
		}
		if !moved {
			return
		}
	}
}

// reconcile applies Decide to one run until it returns nothing. A store
// failure stops it; the next Tick tries again. A reconciler bug faults the
// run instead of crashing the server.
func (e *Engine) reconcile(rs *runState) (moved bool) {
	for range maxRounds {
		d, err := e.decide(rs)
		if err != nil {
			e.fault(rs, err.Error())
			return moved
		}
		if len(d.Events) == 0 {
			if !maps.Equal(d.Pending, rs.pending) {
				rs.pending, rs.dirty = d.Pending, true
			}
			rs.starved = d.Starved
			return moved
		}
		if _, err := e.appendBatch(rs, d.Events); err != nil {
			if errors.Is(err, errStore) {
				return moved
			}
			e.fault(rs, "the reconciler produced an illegal event: "+err.Error())
			return true
		}
		if len(d.Placements) > 0 {
			e.recordCommittedPlacements(d.Events, d.Placements)
		}
		moved = true
	}
	e.fault(rs, fmt.Sprintf("the reconciler did not settle in %d rounds", maxRounds))
	return true
}

// decide runs the reconciler once. A panic in it is a bug here, reported as
// an error so that one run cannot take the server down.
func (e *Engine) decide(rs *runState) (d Decision, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the reconciler panicked: %v", p)
		}
	}()
	now := e.now()
	// Only placement needs the global queue, holdings, leases and scores.
	// Loss and retry rules still need fresh node state on every pass.
	var cl *Cluster
	if hasQueuedAttempt(rs.run) {
		cl = e.cluster(now)
		cl.Telemetry = buildETATelemetry(e.obs)
	} else {
		cl = NewCluster(nil, e.nodes, e.cfg, e.since, now)
	}
	cl.Starved = rs.starved
	cl.LastProgress = rs.lastProgress
	return e.decider(rs.run, cl, now), nil
}

// fault stops reconciling a run until its next event and shows why in its
// view. Other runs carry on.
func (e *Engine) fault(rs *runState, msg string) {
	rs.fault, rs.dirty = msg, true
	e.log.Error("reconciler fault: the run is left alone until its next event", "run", rs.id, "fault", msg)
}

func (e *Engine) cluster(now time.Time) *Cluster {
	var runs []*model.Run
	for _, rs := range e.order {
		if !quiet(rs.run) {
			runs = append(runs, rs.run)
		}
	}
	cl := NewCluster(runs, e.nodes, e.cfg, e.since, now)
	cl.Leases = e.activeLeasesLocked(now)
	cl.Policy = e.policy
	return cl
}

// quiet reports whether no rule can fire in the run any more: it is closed,
// every task is terminal and no attempt the server counts on is on a node.
func quiet(run *model.Run) bool {
	if run.Status == model.StatusOpen {
		return false
	}
	for _, t := range run.Tasks {
		if !t.State.Terminal() {
			return false
		}
	}
	return !hasActive(run)
}

// attempt finds an attempt in any run.
func (e *Engine) attempt(id model.AttemptID) (*runState, *model.Attempt) {
	rs := e.runs[e.attempts[id]]
	if rs == nil {
		return nil, nil
	}
	return rs, rs.run.Attempt(id)
}

// A missing attempt in a skipped run is retryable. NotFound would tell the
// node it can delete its only copy of the result.
func (e *Engine) missingAttempt(id model.AttemptID) error {
	if e.skippedAttempt(id) {
		return apiError(fmt.Errorf("cannot load the run for attempt %s", id))
	}
	return notFound("no attempt %s", id)
}

// AttemptRun reports the run an attempt belongs to and whether the attempt has finished.
func (e *Engine) AttemptRun(id model.AttemptID) (run model.RunID, finished bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, a := e.attempt(id)
	if a == nil {
		return "", false, e.missingAttempt(id)
	}
	return rs.id, !a.Active(), nil
}

// Tick applies the time-driven rules and retention, and publishes live data
// held back by coalescing. The server calls it every second.
func (e *Engine) Tick() {
	e.mu.Lock()
	pruned := e.sweep()
	e.commit()
	e.mu.Unlock()
	if e.cfg.OnPrune != nil && len(pruned.Runs) > 0 {
		e.cfg.OnPrune(pruned)
	}
}

// Shutdown wakes every waiter; long-polls return what they have.
func (e *Engine) Shutdown() {
	e.once.Do(func() {
		e.stopAuth()
		// A dispatch callback could already be committing a refusal. Let
		// it finish before the owner closes the event store.
		if e.cfg.Authorize != nil {
			e.mu.Lock()
			clear(e.dispatch)
			e.mu.Unlock()
		}
		close(e.quit)
	})
}
