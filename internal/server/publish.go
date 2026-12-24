package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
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
	view        []byte        // api.RunView JSON (Lead / UI callers)
	attemptView []byte        // api.RunView JSON with Run Blackboard stripped (attempt callers)
	events      []model.Event // the log up to this version; seq i is events[i-1]
	summary     api.RunSummary
	asking      map[model.TaskID]bool // agents with unanswered questions for the Lead
	changed     chan struct{}         // closed when a newer snapshot replaces this one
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

// publish marshals the run view once, bumps the version and wakes waiters.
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
		rs.facts, rs.summarySources = milestones(rs.events)
	}
	next.summarize(rs, live, old, now)
	var memberSeen map[string]time.Time
	if len(rs.memberSeen) > 0 {
		memberSeen = make(map[string]time.Time, len(rs.memberSeen))
		for k, v := range rs.memberSeen {
			memberSeen[k] = v
		}
	}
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
		Run: rs.run, Live: live, Phases: rs.clonePhases(), MemberSeen: memberSeen, Pending: rs.pending, Placements: placements, Fault: rs.fault, Version: next.version, Title: rs.title,
		SummaryPending: rs.pendingSummary(), History: rs.history(), Waits: currentWaits(rs.run, rs.pending, live),
	}
	view, err := json.Marshal(fullView)
	if err != nil {
		panic(fmt.Sprintf("server: run %s: marshal view: %v", rs.id, err))
	}
	next.view = view
	next.attemptView = view
	if next.summary.BoardSeq > 0 {
		boardIDs := boardMessageIDSet(rs.run.Messages)
		redactedRun := *rs.run
		redactedRun.BoardChangeSeq = nil
		redactedMsgs := make([]model.Message, 0, len(rs.run.Messages))
		for _, m := range rs.run.Messages {
			if m.To == model.AddrBoard || isLegacyBoardPeerCopy(&m.MessagePosted, boardIDs) {
				continue
			}
			redactedMsgs = append(redactedMsgs, m)
		}
		redactedRun.Messages = redactedMsgs
		redactedHist := make([]api.Milestone, 0, len(fullView.History))
		for _, m := range fullView.History {
			if model.MessageKind(m.Kind).IsBoard() {
				continue
			}
			redactedHist = append(redactedHist, m)
		}
		attView := fullView
		attView.Run = &redactedRun
		attView.History = redactedHist
		if ab, err := json.Marshal(attView); err == nil {
			next.attemptView = ab
		}
	}
	rs.feed.cur.Store(next)
	if old == nil {
		e.feeds.add(rs.id, rs.feed)
	} else {
		close(old.changed)
	}
	rs.dirty, rs.live, rs.pubAt = false, false, now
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
	// Reuse question membership on progress updates. A reconciler fault
	// can change the attention count independently of the event sequence.
	if old != nil && old.summary.Seq == s.Seq && old.summary.Fault == s.Fault {
		s.Attention, s.AttentionKind = old.summary.Attention, old.summary.AttentionKind
		next.asking = old.asking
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
		for _, item := range items {
			if item.Kind == model.AttnQuestion {
				if next.asking == nil {
					next.asking = make(map[model.TaskID]bool)
				}
				next.asking[item.Agent] = true
			}
		}
		// Include agents with unanswered questions to any live recipient
		// (not just the Lead) so RunSummary.Waiting matches currentWaits().
		answered := map[string]bool{}
		for _, m := range run.Messages {
			if m.Kind == model.MsgAnswer {
				answered[m.ReplyTo] = true
			}
		}
		for i := range run.Messages {
			m := &run.Messages[i]
			if m.Kind != model.MsgQuestion || answered[m.ID] || model.IsLeadActor(m.From) {
				continue
			}
			sender := model.TaskID(m.From)
			if t := run.Tasks[sender]; t == nil || t.State.Terminal() {
				continue
			}
			for _, to := range m.Recipients {
				if model.IsLeadActor(to) {
					continue
				}
				if who := run.Tasks[model.TaskID(to)]; who != nil && !who.State.Terminal() {
					if next.asking == nil {
						next.asking = make(map[model.TaskID]bool)
					}
					next.asking[sender] = true
					break
				}
			}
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
	if caller.Attempt != "" {
		return s.attemptView, s.version, nil
	}
	return s.view, s.version, nil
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
			boardIDs := boardEventIDSet(s.events)
			filtered := make([]model.Event, 0, len(s.events)-int(after))
			for _, ev := range s.events[after:] {
				if mp, ok := ev.Body.(*model.MessagePosted); ok && (mp.To == model.AddrBoard || isLegacyBoardPeerCopy(mp, boardIDs)) {
					continue
				}
				filtered = append(filtered, ev)
			}
			resp.Events = filtered
		}
	}
	return resp, nil
}

func boardMessageIDSet(msgs []model.Message) map[string]bool {
	var ids map[string]bool
	for i := range msgs {
		if msgs[i].To == model.AddrBoard {
			if ids == nil {
				ids = map[string]bool{}
			}
			ids[msgs[i].ID] = true
		}
	}
	return ids
}

func boardEventIDSet(events []model.Event) map[string]bool {
	var ids map[string]bool
	for i := range events {
		if mp, ok := events[i].Body.(*model.MessagePosted); ok && mp.To == model.AddrBoard {
			if ids == nil {
				ids = map[string]bool{}
			}
			ids[mp.ID] = true
		}
	}
	return ids
}

// isLegacyBoardPeerCopy identifies duplicate AddrPeers notes written by v6
// NotifyPeers before attempt-scoped NotifyAttempts replaced them, ensuring
// replayed historical v6 logs never leak board prose across isolated attempts.
func isLegacyBoardPeerCopy(mp *model.MessagePosted, boardIDs map[string]bool) bool {
	if mp == nil || len(boardIDs) == 0 || mp.To != model.AddrPeers || mp.Kind != model.MsgNote {
		return false
	}
	if !strings.HasPrefix(mp.Body, "[") {
		return false
	}
	closeIdx := strings.IndexByte(mp.Body, ']')
	if closeIdx <= 1 {
		return false
	}
	parts := strings.Fields(mp.Body[1:closeIdx])
	return len(parts) == 2 && model.MessageKind(parts[0]).IsBoard() && boardIDs[parts[1]]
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
