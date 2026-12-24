package server

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// snapshot is one published version of a run. Everything in it is immutable;
// readers hold it without any lock.
type snapshot struct {
	version     uint64
	run         *model.Run             // immutable folded state, shared by progress-only updates
	view        func() ([]byte, error) // lazy JSON for Lead / UI callers
	attemptView func() ([]byte, error) // lazy JSON with Run Blackboard stripped
	events      []model.Event          // the log up to this version; seq i is events[i-1]
	summary     api.RunSummary
	changed     chan struct{} // closed when a newer snapshot replaces this one
}

// feed is a run's current snapshot.
type feed struct {
	cur  atomic.Pointer[snapshot]
	gone atomic.Bool // the run was pruned
}

// feeds maps runs to feeds under its own small lock, so readers never wait
// for the engine lock.
type feeds struct {
	mu sync.RWMutex
	m  map[model.RunID]*feed
}

func (f *feeds) add(id model.RunID, fd *feed) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[id] = fd
}

// remove forgets a pruned run's feed and wakes its waiters, which then
// answer not_found.
func (f *feeds) remove(id model.RunID) {
	f.mu.Lock()
	fd := f.m[id]
	delete(f.m, id)
	f.mu.Unlock()
	if fd != nil {
		fd.gone.Store(true)
		close(fd.cur.Load().changed)
	}
}

func (f *feeds) get(id model.RunID) *feed {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.m[id]
}

// publish freezes the current run view, bumps the version and wakes waiters.
// Only readers pay for JSON encoding, once per requested version and scope,
// after releasing the engine lock. Unobserved versions are never serialized.
// The caller holds e.mu.
func (e *Engine) publish(rs *runState, now time.Time) {
	old := rs.feed.cur.Load()
	live := e.live(rs, now)
	next := &snapshot{
		version: 1,
		events:  slices.Clip(rs.events),
		changed: make(chan struct{}),
	}
	if old != nil {
		next.version = old.version + 1
	}
	// Progress and generated text leave the underlying events unchanged.
	if old == nil || old.summary.Seq != rs.run.Seq {
		start := 0
		if old != nil {
			start = len(old.events)
		}
		rs.facts, rs.summarySources = rs.timeline.advance(rs.events[start:])
		next.run = rs.run.Fork()
	} else {
		next.run = old.run
	}
	next.summarize(rs, live, old, now)
	var placements map[model.AttemptID]string
	for _, tid := range rs.run.Order {
		for _, a := range rs.run.Tasks[tid].Attempts {
			if rec := e.placements[a.ID]; rec != nil && rec.Summary != "" {
				if placements == nil {
					placements = map[model.AttemptID]string{}
				}
				placements[a.ID] = rec.Summary
			}
		}
	}
	fullView := api.RunView{
		Run: next.run, Live: live, Phases: rs.clonePhases(), MemberSeen: maps.Clone(rs.memberSeen),
		Pending: maps.Clone(rs.pending), Placements: placements, Fault: rs.fault, Version: next.version,
		Title: rs.title, SummaryPending: rs.pendingSummary(), History: rs.history(),
	}
	next.view = sync.OnceValues(func() ([]byte, error) { return encodeView(fullView, false) })
	next.attemptView = next.view
	if next.summary.BoardSeq > 0 {
		next.attemptView = sync.OnceValues(func() ([]byte, error) { return encodeView(fullView, true) })
	}
	rs.feed.cur.Store(next)
	if old == nil {
		e.feeds.add(rs.id, rs.feed)
	} else {
		close(old.changed)
	}
	rs.dirty, rs.live, rs.pubAt = false, false, now
}

func encodeView(v api.RunView, redact bool) ([]byte, error) {
	v.Waits = currentWaits(v.Run, v.Pending, v.Live)
	if redact {
		r := *v.Run
		r.BoardChangeSeq = nil
		r.Messages = make([]model.Message, 0, len(v.Run.Messages))
		for _, m := range v.Run.Messages {
			if m.To != model.AddrBoard {
				r.Messages = append(r.Messages, m)
			}
		}
		v.Run = &r
		history := v.History
		v.History = nil
		for _, m := range history {
			if !model.MessageKind(m.Kind).IsBoard() {
				v.History = append(v.History, m)
			}
		}
	}
	return json.Marshal(v)
}

// live gathers what the nodes last reported about the run's active attempts.
// When a node's lease has expired or is awaiting a post-reconnect poll, active
// non-lost attempts are marked Stale (reconnecting) while retaining last-known
// cumulative progress from rs.lastProgress. Lost attempts also retain
// cumulative metrics independently of node presence.
func (e *Engine) live(rs *runState, now time.Time) map[model.AttemptID]api.Live {
	var out map[model.AttemptID]api.Live
	put := func(id model.AttemptID, entry api.Live) {
		if out == nil {
			out = map[model.AttemptID]api.Live{}
		}
		out[id] = entry
	}
	for _, tid := range rs.run.Order {
		t := rs.run.Tasks[tid]
		for _, a := range t.Attempts {
			if !a.Active() || a.Node == "" {
				continue
			}
			n := e.nodes[a.Node]
			var seen time.Time
			if n != nil {
				seen = n.LastSeen
			}
			cum := rs.lastProgress[a.ID]
			if len(cum.EditedFiles) > 0 {
				cum.EditedFiles = slices.Clone(cum.EditedFiles)
			}
			if a.Lost != nil {
				if hasCumulative(cum) {
					put(a.ID, api.Live{Node: a.Node, Stale: true, Progress: cum, Seen: seen})
				}
				continue
			}
			nodeLive := n != nil && n.Live(now, e.cfg.Lease) && !n.reconnecting
			if nodeLive {
				if n.Reported {
					if r, ok := n.Held[a.ID]; ok {
						// Only the current report can describe transient activity.
						cum.Phase, cum.LastAction = r.Progress.Phase, r.Progress.LastAction
						cum.MemoryMiB, cum.IdleSeconds = r.Progress.MemoryMiB, r.Progress.IdleSeconds
						cum.ActiveTool = r.Progress.ActiveTool
						cum.ActiveToolSeconds = r.Progress.ActiveToolSeconds
						cum.ActiveToolCount = r.Progress.ActiveToolCount
						put(a.ID, api.Live{Node: n.ID, Stage: r.Stage, Waiting: r.Waiting, Progress: cum, Seen: seen})
					} else if hasCumulative(cum) {
						put(a.ID, api.Live{Node: n.ID, Progress: cum, Seen: seen})
					}
				}
				continue
			}
			put(a.ID, api.Live{Node: a.Node, Stale: true, Progress: cum, Seen: seen})
		}
	}
	return out
}

func cumulativeProgress(p api.Progress) api.Progress {
	return api.Progress{
		Turns:         p.Turns,
		ToolCalls:     p.ToolCalls,
		ToolErrors:    p.ToolErrors,
		Usage:         p.Usage,
		PeakMemoryMiB: p.PeakMemoryMiB,
		CPUSeconds:    p.CPUSeconds,
		EditedFiles:   slices.Clone(p.EditedFiles),
		EditCount:     p.EditCount,
	}
}

func hasUsage(u model.Usage) bool {
	return u.InputTokens != nil || u.OutputTokens != nil || u.CacheReadTokens != nil || u.CacheWriteTokens != nil || u.ReasoningTokens != nil
}

func hasCumulative(p api.Progress) bool {
	return p.Turns > 0 || p.ToolCalls > 0 || p.ToolErrors > 0 || p.PeakMemoryMiB > 0 || p.CPUSeconds > 0 || p.EditCount > 0 || len(p.EditedFiles) > 0 || hasUsage(p.Usage)
}

func (next *snapshot) summarize(rs *runState, live map[model.AttemptID]api.Live, old *snapshot, now time.Time) {
	run := rs.run
	s := api.RunSummary{
		ID: run.ID, Goal: run.Spec.Goal, Repo: run.Spec.Repo, RepoKey: run.Spec.RepoKey,
		Session: run.Spec.Session, Scratch: run.Spec.Workspace.Scratch, Title: rs.title,
		Status: run.Status, Created: run.Created, Seq: run.Seq, Fault: rs.fault, Primary: run.Primary,
		Tasks: map[model.TaskState]int{}, AgentStates: map[model.TaskState]int{},
	}
	s.BoardCount, s.BoardSeq = run.ActiveBoardSummary()
	for _, m := range run.ActiveMembers() {
		s.Members = append(s.Members, rs.memberSummary(m, now))
	}
	s.Updated = run.Created
	if len(rs.events) > 0 {
		s.Updated = cmp.Or(rs.lastEvent(), run.Created)
	}
	// Reuse attention counts on progress updates. A reconciler fault
	// can change the attention count independently of the event sequence.
	if old != nil && old.summary.Seq == s.Seq && old.summary.Fault == s.Fault {
		s.Attention, s.AttentionKind = old.summary.Attention, old.summary.AttentionKind
	} else {
		items := run.LeadAttention()
		s.Attention = len(items)
		if len(items) > 0 {
			s.AttentionKind = items[0].Kind
		}
		if s.Fault != "" {
			s.Attention++
			s.AttentionKind = "fault"
		}
	}
	usage, partial, reported := api.RunUsage(run, live)
	s.Tokens, s.TokenPartial, s.TokenReported = usage.Total(), partial, reported
	if usage.NonZero() {
		u := usage
		s.Usage = &u
	}
	seenStage := map[string]bool{}
	touchedSet := map[string]bool{}
	for _, m := range run.ActiveMembers() {
		for _, p := range m.Scope {
			touchedSet[p] = true
		}
	}
	for _, id := range run.Order {
		t := run.Tasks[id]
		s.Tasks[t.State]++
		if t.Spec.Kind == model.KindAgent {
			if s.Agents == 0 && strings.TrimSpace(s.Goal) == "" {
				s.Goal = t.Spec.Title
			}
			s.Agents++
			s.AgentStates[t.State]++
			if t.Spec.Stage != "" && !seenStage[t.Spec.Stage] {
				seenStage[t.Spec.Stage] = true
				s.Stages = append(s.Stages, t.Spec.Stage)
			}
			if run.ReadyGate(t) {
				s.ReadyGates = append(s.ReadyGates, string(id))
			}
			if !t.Applied && !t.Spec.ReadOnly {
				if dec := run.Deciding(t); dec != nil && dec.Result != nil && dec.Result.Patch != nil {
					if len(dec.Result.Patch.Paths) >= model.MaxPatchPaths {
						s.TouchedTruncated = true
					}
					for _, p := range dec.Result.Patch.Paths {
						touchedSet[p] = true
					}
				}
			}
		}
		if t.State != model.StateRunning && t.State != model.StatePlaced {
			continue
		}
		switch cls := api.ClassifyActive(run, t, live); cls {
		case api.ActivityLost:
			s.Lost++
		case api.ActivityReconnecting:
			s.Waiting++
		default:
			if t.Spec.Kind == model.KindCheck {
				s.ActiveChecks++
			} else if cls == api.ActivityQuestion || cls == api.ActivityWaiting {
				s.Waiting++
			}
		}
	}
	if len(touchedSet) > 0 {
		touched := make([]string, 0, len(touchedSet))
		for p := range touchedSet {
			touched = append(touched, p)
		}
		slices.Sort(touched)
		if len(touched) > model.MaxPatchPaths {
			touched = touched[:model.MaxPatchPaths]
			s.TouchedTruncated = true
		}
		s.TouchedPaths = touched
	}
	next.summary = s
}

// View returns the run view JSON and its version once the version exceeds
// after, or when wait elapses or the engine shuts down (then the current
// one). A cancelled ctx returns its error.
func (e *Engine) View(ctx context.Context, run model.RunID, after uint64, wait time.Duration) ([]byte, uint64, error) {
	return e.ViewFor(ctx, run, Caller{}, after, wait)
}

// ViewFor returns the run view scoped to caller. Attempt callers receive an
// isolated view with raw Run Blackboard entries and derived board milestones
// stripped; workers consume authorized startup snapshots via /inputs/_board.md.
func (e *Engine) ViewFor(ctx context.Context, run model.RunID, caller Caller, after uint64, wait time.Duration) ([]byte, uint64, error) {
	f := e.feeds.get(run)
	if f == nil {
		return nil, 0, notFound("no run %s", run)
	}
	s, err := e.await(ctx, f, wait, func(s *snapshot) bool { return s.version > after })
	if err != nil {
		return nil, 0, err
	}
	encode := s.view
	if caller.Attempt != "" {
		encode = s.attemptView
	}
	data, err := encode()
	return data, s.version, err
}

// Events returns the events after seq after, waiting like View for there to
// be some.
func (e *Engine) Events(ctx context.Context, run model.RunID, after uint64, wait time.Duration) (api.EventsResponse, error) {
	return e.EventsFor(ctx, run, Caller{}, after, wait)
}

// EventsFor returns events after seq after, stripping Run Blackboard events
// for attempt-scoped callers so isolated tasks cannot read board prose via API.
func (e *Engine) EventsFor(ctx context.Context, run model.RunID, caller Caller, after uint64, wait time.Duration) (api.EventsResponse, error) {
	f := e.feeds.get(run)
	if f == nil {
		return api.EventsResponse{}, notFound("no run %s", run)
	}
	s, err := e.await(ctx, f, wait, func(s *snapshot) bool { return uint64(len(s.events)) > after })
	if err != nil {
		return api.EventsResponse{}, err
	}
	resp := api.EventsResponse{Events: []model.Event{}, Seq: uint64(len(s.events))}
	if after < resp.Seq {
		if caller.Attempt == "" {
			resp.Events = s.events[after:]
		} else {
			filtered := make([]model.Event, 0, len(s.events)-int(after))
			for _, ev := range s.events[after:] {
				if mp, ok := ev.Body.(*model.MessagePosted); ok && mp.To == model.AddrBoard {
					continue
				}
				filtered = append(filtered, ev)
			}
			resp.Events = filtered
		}
	}
	return resp, nil
}

// await waits until ready holds for the feed's snapshot, wait elapses, ctx
// ends or the engine shuts down.
func (e *Engine) await(ctx context.Context, f *feed, wait time.Duration, ready func(*snapshot) bool) (*snapshot, error) {
	var timeout <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timeout = t.C
	}
	for {
		if f.gone.Load() {
			return nil, notFound("the run was pruned")
		}
		s := f.cur.Load()
		if ready(s) || timeout == nil {
			return s, nil
		}
		select {
		case <-s.changed:
		case <-timeout:
			timeout = nil
		case <-e.quit:
			timeout = nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Runs lists run summaries, newest first, optionally of one session.
func (e *Engine) Runs(session string) []api.RunSummary {
	return e.RunsFiltered(api.RunsFilter{Session: session})
}

// RunsFiltered lists run summaries matching all non-empty criteria in f, newest first.
func (e *Engine) RunsFiltered(f api.RunsFilter) []api.RunSummary {
	e.feeds.mu.RLock()
	out := make([]api.RunSummary, 0, len(e.feeds.m))
	for _, fd := range e.feeds.m {
		s := fd.cur.Load()
		if s == nil {
			continue
		}
		sum := s.summary
		if f.Session != "" && sum.Session != f.Session {
			continue
		}
		if f.Status != "" && sum.Status != f.Status {
			continue
		}
		if f.RepoKey != "" && sum.RepoKey != f.RepoKey {
			continue
		}
		out = append(out, sum)
	}
	e.feeds.mu.RUnlock()
	slices.SortFunc(out, func(a, b api.RunSummary) int {
		return cmp.Or(b.Created.Compare(a.Created), cmp.Compare(b.ID, a.ID))
	})
	return out
}
