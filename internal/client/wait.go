package client

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// defaultWait bounds a wait that names no timeout.
const defaultWait = 10 * time.Minute

// target is an agent a wait is about.
type target struct {
	run model.RunID
	id  model.TaskID
}

// Wait blocks until agents settle, a held gate becomes ready, a peer updates
// membership/scope, or a message needs the Lead. Every run involved is watched
// with its own long-poll, so any change wakes the wait at once.
func (s *Session) Wait(ctx context.Context, r WaitRequest) (*WaitResult, error) {
	progressOnly, err := parseProjectionView(r.View)
	if err != nil {
		return nil, err
	}
	timeout := time.Duration(r.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = defaultWait
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var views []*api.RunView
	// Explicit --run / ID reads resolve even outside a git checkout: use the
	// empty-tolerant refresh so noRepo never preempts the requested run.
	refresh := s.refresh
	if r.Run != "" || len(r.IDs) > 0 {
		refresh = s.refreshAllowEmpty
	}
	reach, stop := context.WithTimeout(ctx, lostGrace)
	err = api.Retry(reach, func(ctx context.Context) (err error) {
		views, err = refresh(ctx)
		return s.revived(ctx, err)
	})
	stop()
	switch {
	case parent.Err() != nil:
		return nil, parent.Err()
	case err != nil:
		return nil, s.lostErr(err)
	}

	cur := s.loadSessionCursors()
	explicit := len(r.IDs) > 0
	byRun := map[model.RunID]*api.RunView{}
	for _, v := range views {
		byRun[v.Run.ID] = v
	}
	// owned is the session's own runs (before any read-only scope is added):
	// only these get their cursors committed.
	owned := make(map[model.RunID]bool, len(views))
	for _, v := range views {
		owned[v.Run.ID] = true
	}

	// An explicit --run scope (read-only): validate positional target conflicts
	// BEFORE any remote fetch so a conflicting foreign run can never displace
	// the selector error, then resolve the requested run across sessions.
	var scopeAll bool
	if r.Run != "" {
		for _, id := range r.IDs {
			if runPart, _, ok := strings.Cut(id, "/"); ok && runPart != r.Run {
				return nil, fmt.Errorf("agent %q belongs to run %q, not run %q given with --run", id, runPart, r.Run)
			}
		}
		if s.attempt != nil {
			if model.RunID(r.Run) != s.attempt.run {
				return nil, fmt.Errorf("run %s is not this agent's run %s; an agent waits only on its own run", r.Run, s.attempt.run)
			}
		} else {
			v, err := s.findRunReadOnly(ctx, views, model.RunID(r.Run))
			if err != nil {
				return nil, err
			}
			if byRun[v.Run.ID] == nil {
				views = append(views, v)
				byRun[v.Run.ID] = v
			}
			scopeAll = true
		}
	}

	// While joined to a run, implicit waits pin strictly to that run and fail
	// clearly if it was pruned rather than silently watching another local run.
	if r.Run == "" && s.attempt == nil && !explicit && cur.JoinedRun != "" && byRun[cur.JoinedRun] == nil {
		return nil, fmt.Errorf("joined run %s no longer exists; call %s to leave it", cur.JoinedRun, s.hints.leave())
	}

	// Positional <run>/<task> ids naming runs the session does not show are
	// resolved read-only across sessions: an explicit qualified id works even
	// outside a git checkout with no --run. A foreign view is never owned, so
	// no cursor or view cache is ever written for it, and a run that genuinely
	// does not exist is left for targets to report as an unknown agent.
	if s.attempt == nil && r.Run == "" {
		for _, id := range r.IDs {
			runPart, _, ok := strings.Cut(id, "/")
			if !ok {
				continue
			}
			rid := model.RunID(runPart)
			if byRun[rid] != nil {
				continue
			}
			v, err := s.findRunReadOnly(ctx, views, rid)
			if err != nil {
				if errors.Is(err, errNoSuchRun) {
					continue
				}
				return nil, err
			}
			byRun[rid] = v
			views = append(views, v)
		}
	}

	// Capture an immutable per-run opContext map at Wait entry so concurrent
	// JoinRun / Status calls never mutate our actor or headers mid-wait.
	cfg := s.currentConfig()
	runOps := make(map[model.RunID]opContext, len(views))
	for _, v := range views {
		runOps[v.Run.ID] = s.readOpContext(v, cfg)
	}

	scopeRuns := s.waitScopeRuns(views, explicit, cur)
	if scopeAll {
		scopeRuns = map[model.RunID]bool{model.RunID(r.Run): true}
	}
	targetViews := views
	if scopeAll {
		targetViews = []*api.RunView{byRun[model.RunID(r.Run)]}
	}
	targets, err := s.targets(targetViews, scopeRuns, r.IDs, cur, runOps, scopeAll)
	if err != nil {
		return nil, err
	}
	watchRuns := s.watchList(byRun, scopeRuns, targets)

	stallSeconds := r.StallSeconds
	if stallSeconds == 0 && cfg != nil {
		stallSeconds = cfg.Defaults.WaitStallSeconds
	}
	if stallSeconds < 0 {
		stallSeconds = 0
	}

	updates := make(chan *api.RunView)
	lost := make(chan error, 1)
	watching := false
	var stallC <-chan time.Time
	if stallSeconds > 0 {
		interval := min(max(time.Duration(stallSeconds)*time.Second/2, time.Second), 15*time.Second)
		t := time.NewTicker(interval)
		defer t.Stop()
		stallC = t.C
	}
	var lastProgress string
	for {
		res, deliv, done := s.evaluateView(ctx, byRun, scopeRuns, watchRuns, targets, explicit, r.All, r.WaitMessages, progressOnly, stallSeconds, &cur, runOps)
		timedOut := ctx.Err() != nil && parent.Err() == nil
		if done || timedOut {
			res.TimedOut = !done
			if len(targets) == 0 && len(res.Messages) == 0 && len(res.Board) == 0 && len(res.Gates) == 0 && len(res.PeerUpdates) == 0 {
				if r.WaitMessages && len(watchRuns) == 0 {
					res.Note = "no open run to wait for messages on; join or start a run first"
				} else if !r.WaitMessages {
					res.Note = s.hints.nothingToWaitFor()
				}
			}
			if err := s.commit(res, byRun, deliv, runOps, owned); err != nil {
				return nil, err
			}
			return res, nil
		}
		if r.OnProgress != nil {
			if msg := formatWaitProgress(res, len(targets)); msg != "" && msg != lastProgress {
				lastProgress = msg
				r.OnProgress(msg)
			}
		}
		if parent.Err() != nil {
			return nil, parent.Err()
		}
		if !watching {
			watching = true
			for _, id := range watchRuns {
				opAPI := s.api
				if op, ok := runOps[id]; ok && op.api != nil {
					opAPI = op.api
				}
				go s.watch(ctx, opAPI, id, byRun[id].Version, updates, lost)
			}
		}
		select {
		case v := <-updates:
			byRun[v.Run.ID] = v
			if owned[v.Run.ID] {
				s.setView(v) // foreign run views stay local to this wait
			}
		case <-stallC:
			if fresh, err := refresh(ctx); err == nil {
				for _, v := range fresh {
					byRun[v.Run.ID] = v
				}
			}
		case err := <-lost:
			return nil, s.lostErr(err)
		case <-ctx.Done():
		}
	}
}

// waitScopeRuns determines which runs an implicit wait observes: strictly the
// joined run when joined, otherwise every run in views.
func (s *Session) waitScopeRuns(views []*api.RunView, explicit bool, cur cursors) map[model.RunID]bool {
	out := make(map[model.RunID]bool, len(views))
	if s.attempt == nil && !explicit && cur.JoinedRun != "" {
		out[cur.JoinedRun] = true
		return out
	}
	for _, v := range views {
		out[v.Run.ID] = true
	}
	return out
}

// lostGrace is how long a wait rides out a server it cannot reach before it
// says so. A variable so tests can shorten it.
var lostGrace = 30 * time.Second

// revived starts the local server again when err says it refused the
// connection, and passes err on so the caller retries.
func (s *Session) revived(ctx context.Context, err error) error {
	if err == nil || !refused(err) || s.restart == nil {
		return err
	}
	s.reviveMu.Lock()
	defer s.reviveMu.Unlock()
	if _, herr := s.api.Health(ctx); herr == nil {
		return err // another watch started it meanwhile
	}
	s.reviveErr = s.restart(ctx)
	return err
}

// lostErr says plainly that a wait cannot learn anything: the server is out
// of reach, or refused the wait.
func (s *Session) lostErr(err error) error {
	if !transientErr(err) && !errors.Is(err, context.DeadlineExceeded) {
		return s.serverErr(err)
	}
	where, next := "the swarm server", "wait again once it answers"
	cfg := s.currentConfig()
	if s.attempt == nil && cfg != nil {
		where += " at " + cfg.Client.Server
		if !loopback(cfg.Client.Server) {
			next = "check that it runs on its machine, then wait again"
		}
	}
	s.reviveMu.Lock()
	if s.reviveErr != nil {
		err = fmt.Errorf("%v; starting it again failed: %w", err, s.reviveErr)
	}
	s.reviveMu.Unlock()
	return fmt.Errorf("%s cannot be reached (%v), so nothing is known about the agents; %s", where, err, next)
}

// targets resolves what to wait for: the agents asked for by id, else every
// agent this instance started (by cursor Spawned OR matching task.By actor)
// that is not still suppressed as settled.
func (s *Session) targets(views []*api.RunView, scopeRuns map[model.RunID]bool, ids []string, cur cursors, runOps map[model.RunID]opContext, scopeAll ...bool) ([]target, error) {
	all := len(scopeAll) > 0 && scopeAll[0]
	var out []target
	if len(ids) > 0 {
		for _, id := range ids {
			f, err := s.locateErr(views, id, s.visible)
			if err != nil {
				return nil, err
			}
			out = append(out, target{f.view.Run.ID, f.task.Spec.ID})
		}
		return out, nil
	}
	for _, v := range views {
		if !scopeRuns[v.Run.ID] {
			continue
		}
		op := runOps[v.Run.ID]
		for _, id := range v.Run.Order {
			t := v.Run.Tasks[id]
			if t.Spec.Kind != model.KindAgent || (!all && !s.own(t)) || !s.visible(v, id) {
				continue
			}
			mine := all || s.attempt != nil || cur.Spawned[reportKey(v.Run.ID, id)] || (op.memberID != "" && t.By == op.actor)
			if !mine {
				continue
			}
			var checks []Check
			if t.State == model.StateDone {
				checks = checksOf(v, t)
			}
			if cur.reported(v.Run.ID, t) && settledTask(v.Run, t, checks) {
				continue
			}
			out = append(out, target{v.Run.ID, id})
		}
	}
	return out, nil
}

// watchList is every run a target lives in, plus every open run in scopeRuns
// where messages, peer updates, or proposed gates may arrive.
func (s *Session) watchList(byRun map[model.RunID]*api.RunView, scopeRuns map[model.RunID]bool, targets []target) []model.RunID {
	var out []model.RunID
	for id, v := range byRun {
		if (scopeRuns[id] && v.Run.Status == model.StatusOpen) || slices.ContainsFunc(targets, func(t target) bool { return t.run == id }) {
			out = append(out, id)
		}
	}
	return out
}

type waitDeliveries struct {
	msgSeq   map[model.RunID]uint64
	boardSeq map[model.RunID]uint64
	peerSeq  map[model.RunID]uint64
	stalls   map[target]stallCursor
}

// evaluate projects targets, detects ready gates (including transitive upstream
// gates and planning peers’ proposed gates for active members), collects new
// peer updates and messages, and reports whether Wait should wake now.
func (s *Session) evaluate(ctx context.Context, byRun map[model.RunID]*api.RunView, scopeRuns map[model.RunID]bool, watchRuns []model.RunID, targets []target, explicit, all, waitMessages bool, stallSeconds int, cur *cursors, runOps map[model.RunID]opContext) (*WaitResult, waitDeliveries, bool) {
	return s.evaluateView(ctx, byRun, scopeRuns, watchRuns, targets, explicit, all, waitMessages, false, stallSeconds, cur, runOps)
}

func (s *Session) evaluateView(ctx context.Context, byRun map[model.RunID]*api.RunView, scopeRuns map[model.RunID]bool, watchRuns []model.RunID, targets []target, explicit, all, waitMessages, progressOnly bool, stallSeconds int, cur *cursors, runOps map[model.RunID]opContext) (*WaitResult, waitDeliveries, bool) {
	res := &WaitResult{}
	deliv := waitDeliveries{
		msgSeq:   map[model.RunID]uint64{},
		boardSeq: map[model.RunID]uint64{},
		peerSeq:  map[model.RunID]uint64{},
		stalls:   map[target]stallCursor{},
	}
	var settled []target
	var answers map[model.Digest]answerSummary
	if !progressOnly {
		views := make([]*api.RunView, 0, len(byRun))
		for _, v := range byRun {
			views = append(views, v)
		}
		s.fetchAnswers(ctx, views)
		answers = s.answerTexts()
	}
	now := s.now()

	seenGates := map[target]bool{}
	targetRuns := make(map[model.RunID]bool, len(targets))
	for _, tg := range targets {
		targetRuns[tg.run] = true
	}
	wakeOnGate := false
	wakeOnStall := false
	wakeOnPeerUpdate := false

	for _, tg := range targets {
		v := byRun[tg.run]
		t := v.Run.Tasks[tg.id]
		op := runOps[tg.run]
		ag := projectAgent(v, t, answers, op.actor, s.checkoutID, now, s.hints)
		if progressOnly {
			ag = compactAgent(v.Run, ag, true)
		}
		if ag.Settled {
			res.Settled = append(res.Settled, ag)
			settled = append(settled, tg)
			continue
		}
		if v.Run.ReadyGate(t) {
			seenGates[tg] = true
			res.Gates = append(res.Gates, ag)
			if explicit || !cur.gateReported(v.Run.ID, t) {
				wakeOnGate = true
			}
			continue
		}
		ag.Summary = ""
		res.Running = append(res.Running, ag)
		if stallSeconds > 0 && ag.Activity != nil && !ag.Activity.Waiting && !hasActiveChild(v.Run, tg.id) && ag.Activity.Quiet >= stallSeconds {
			res.Stalled = append(res.Stalled, ag)
			var att model.AttemptID
			if a := v.Run.Deciding(t); a != nil {
				att = a.ID
			}
			if !cur.stallReported(v.Run.ID, t, att, stallSeconds, now) {
				wakeOnStall = true
				if att != "" {
					deliv.stalls[tg] = stallCursor{Attempt: att, ReportedAt: now}
				}
			}
		}
	}

	// Inspect the transitive From ∪ Ref dependency closure of all targets
	// (both explicit and implicit) so an upstream ready gate never deadlocks
	// a wait.
	visited := map[target]bool{}
	var walkDeps func(v *api.RunView, tid model.TaskID)
	walkDeps = func(v *api.RunView, tid model.TaskID) {
		t := v.Run.Tasks[tid]
		if t == nil {
			return
		}
		deps := slices.Concat(t.Spec.From, t.Spec.Ref, t.Spec.OptionalRef)
		for _, depID := range deps {
			key := target{v.Run.ID, depID}
			if visited[key] {
				continue
			}
			visited[key] = true
			dt := v.Run.Tasks[depID]
			if dt == nil {
				continue
			}
			if v.Run.ReadyGate(dt) && !seenGates[key] && s.visible(v, depID) {
				seenGates[key] = true
				op := runOps[v.Run.ID]
				ag := projectAgent(v, dt, answers, op.actor, s.checkoutID, now, s.hints)
				res.Gates = append(res.Gates, ag)
				if !cur.gateReported(v.Run.ID, dt) {
					wakeOnGate = true
				}
			}
			walkDeps(v, depID)
		}
	}
	for _, tg := range targets {
		walkDeps(byRun[tg.run], tg.id)
	}

	// Automatically bubble up ready gates proposed by planning peers and PeerUpdates to
	// active leads in watched/scoped runs.
	for _, rid := range watchRuns {
		v := byRun[rid]
		if v == nil || !scopeRuns[rid] {
			continue
		}
		op := runOps[rid]
		if s.attempt == nil && op.status == model.MemberActive {
			for _, id := range v.Run.Order {
				t := v.Run.Tasks[id]
				if t.Spec.Kind != model.KindAgent || !v.Run.ReadyGate(t) || t.LastAuthor() == op.actor {
					continue
				}
				memberID, _ := model.MemberFromAddr(t.LastAuthor())
				if m := v.Run.Members[memberID]; m == nil || m.Status != model.MemberPlanning {
					continue
				}
				key := target{rid, id}
				if seenGates[key] {
					continue
				}
				seenGates[key] = true
				ag := projectAgent(v, t, answers, op.actor, s.checkoutID, now, s.hints)
				res.Gates = append(res.Gates, ag)
				if !cur.gateReported(rid, t) {
					wakeOnGate = true
				}
			}
		}
		if s.attempt == nil && op.memberID != "" {
			if updates, maxSeq := peerUpdatesFor(v.Run, op.memberID, cur.seenPeerSeq(rid, op.memberID)); len(updates) > 0 {
				res.PeerUpdates = append(res.PeerUpdates, updates...)
				deliv.peerSeq[rid] = max(deliv.peerSeq[rid], maxSeq)
				// Routine peer join/leave/non-overlapping updates are buffered
				// during explicit-ID waits and --all waits unless wait_messages
				// is set; live caller-relevant scope overlaps on a target run
				// still wake immediately.
				switch {
				case waitMessages || (!explicit && !all):
					wakeOnPeerUpdate = true
				case targetRuns[rid]:
					for _, pu := range updates {
						if pu.Action != "left" && len(pu.Overlaps) > 0 && peerHasLiveOverlap(v.Run, op.memberID, pu.Member) {
							wakeOnPeerUpdate = true
							break
						}
					}
				}
			}
		}
	}

	wakeOnMessage := false
	for rid, v := range byRun {
		if !scopeRuns[rid] && !slices.ContainsFunc(targets, func(t target) bool { return t.run == rid }) {
			continue
		}
		op := runOps[rid]
		seenSeq := cur.seenMsg(rid, op.memberID)
		for _, m := range v.Run.Messages {
			seq, ok := unreadMessage(v.Run, &m, op.actor, seenSeq)
			if !ok {
				continue
			}
			res.Messages = append(res.Messages, toMessage(v.Run, m))
			deliv.msgSeq[rid] = max(deliv.msgSeq[rid], seq)
			// Lead wait --all buffers non-blocking worker notes until settlement,
			// an actionable event (question, peer-lead note, gate, peer update,
			// stall), or timeout unless WaitMessages is set.
			if s.attempt != nil || !all || waitMessages ||
				m.Kind != model.MsgNote || model.IsLeadActor(m.From) {
				wakeOnMessage = true
			}
		}
		if s.attempt == nil {
			seenBoard := cur.seenBoard(rid, op.memberID)
			unseen, skipped, processedSeq := unseenBoardDigest(v.Run, seenBoard, 16)
			if len(unseen) > 0 || skipped > 0 {
				res.Board = append(res.Board, unseen...)
				res.BoardOmitted += skipped
				deliv.boardSeq[rid] = max(deliv.boardSeq[rid], processedSeq)
				if waitMessages {
					wakeOnMessage = true
				}
			}
		}
	}
	slices.SortStableFunc(res.Messages, func(a, b Message) int { return a.Time.Compare(b.Time) })
	slices.SortStableFunc(res.Board, func(a, b api.BoardEntry) int {
		if a.ChangeSeq != b.ChangeSeq {
			return cmp.Compare(a.ChangeSeq, b.ChangeSeq)
		}
		return a.Time.Compare(b.Time)
	})
	slices.SortStableFunc(res.PeerUpdates, func(a, b PeerUpdateInfo) int { return a.Time.Compare(b.Time) })

	hasEvents := wakeOnMessage || wakeOnPeerUpdate || wakeOnStall || wakeOnGate
	settledDone := len(targets) > 0 && ((all && len(settled) == len(targets)) || (!all && len(settled) > 0))
	nothingToWait := len(targets) == 0 && (!waitMessages || len(watchRuns) == 0)
	done := nothingToWait || hasEvents || settledDone
	return res, deliv, done
}

// unseenBoardDigest selects Run Blackboard updates with ChangeSeq > seenBoard
// into a bounded digest of at most limit entries (unless a single event
// invalidated more than limit entries, which stays grouped so pagination never
// stalls). Critical corrections (retractions, invalidations, supersessions,
// decisions, warnings) are prioritized ahead of routine findings:
//   - If critical entries alone exceed limit, they are paginated oldest-first
//     at a safe ChangeSeq boundary without advancing past deferred corrections.
//   - Otherwise all critical entries plus the newest routine findings up to
//     limit are returned, skipped reports the omitted older routine findings,
//     and processedSeq commits through the highest processed ChangeSeq.
func unseenBoardDigest(run *model.Run, seenBoard uint64, limit int) (entries []api.BoardEntry, skipped int, processedSeq uint64) {
	if run == nil {
		return nil, 0, 0
	}
	all := boardEntriesOf(run, false, 0)
	if len(all) == 0 {
		return nil, 0, 0
	}
	unseenIDs := make(map[string]bool)
	for _, e := range all {
		if e.ChangeSeq > seenBoard {
			unseenIDs[e.ID] = true
		}
	}
	if len(unseenIDs) == 0 {
		return nil, 0, 0
	}
	var critical, routine []api.BoardEntry
	for _, e := range all {
		if e.ChangeSeq <= seenBoard {
			continue
		}
		// When a replacement entry is in the same unseen batch, skip the
		// redundant superseded predecessor (the replacement carries Supersedes).
		if e.Validity == model.BoardSuperseded && e.SupersededBy != "" && unseenIDs[e.SupersededBy] {
			processedSeq = max(processedSeq, e.ChangeSeq)
			continue
		}
		if !e.Active() && e.Validity != model.BoardRetracted && e.Validity != model.BoardInvalidated && e.Validity != model.BoardSuperseded {
			continue
		}
		if isCriticalBoardChange(e) {
			critical = append(critical, e)
		} else {
			routine = append(routine, e)
		}
	}
	if len(critical) == 0 && len(routine) == 0 {
		return nil, 0, processedSeq
	}
	byChangeSeq := func(a, b api.BoardEntry) int {
		if a.ChangeSeq != b.ChangeSeq {
			return cmp.Compare(a.ChangeSeq, b.ChangeSeq)
		}
		return cmp.Compare(a.Seq, b.Seq)
	}
	slices.SortStableFunc(critical, byChangeSeq)
	slices.SortStableFunc(routine, byChangeSeq)

	if len(critical) > limit {
		// Paginate critical corrections oldest-first at a safe ChangeSeq boundary.
		// Group all entries sharing the same ChangeSeq so we never split a single
		// event or stall if one event invalidated >limit entries.
		var page []api.BoardEntry
		for i := 0; i < len(critical); {
			j := i + 1
			for j < len(critical) && critical[j].ChangeSeq == critical[i].ChangeSeq {
				j++
			}
			group := critical[i:j]
			if len(page) > 0 && len(page)+len(group) > limit {
				break
			}
			page = append(page, group...)
			i = j
			if len(page) >= limit {
				break
			}
		}
		cutoff := page[len(page)-1].ChangeSeq
		// Count routine entries at or below cutoff that are skipped as cursor advances to cutoff.
		for _, r := range routine {
			if r.ChangeSeq <= cutoff {
				skipped++
			}
		}
		return page, skipped, max(processedSeq, cutoff)
	}

	for _, e := range critical {
		processedSeq = max(processedSeq, e.ChangeSeq)
	}
	for _, e := range routine {
		processedSeq = max(processedSeq, e.ChangeSeq)
	}
	room := limit - len(critical)
	if len(routine) > room {
		skipped = len(routine) - room
		routine = routine[len(routine)-room:]
	}
	out := make([]api.BoardEntry, 0, len(critical)+len(routine))
	out = append(out, critical...)
	out = append(out, routine...)
	slices.SortStableFunc(out, byChangeSeq)
	return out, skipped, processedSeq
}

func isCriticalBoardChange(e api.BoardEntry) bool {
	if e.Validity == model.BoardRetracted || e.Validity == model.BoardInvalidated || e.Validity == model.BoardSuperseded {
		return true
	}
	return e.Kind == model.MsgDecision || e.Kind == model.MsgWarning || e.Supersedes != ""
}

// hasActiveChild reports whether parent has any descendant agent task that can
// still progress, so a delegating parent is not flagged stalled while its child
// works (while descendants permanently blocked on dead inputs do not suppress
// stall detection).
func hasActiveChild(run *model.Run, parent model.TaskID) bool {
	for _, id := range run.Descendants(parent) {
		if t := run.Tasks[id]; t != nil && t.Spec.Kind == model.KindAgent && !settledTask(run, t, nil) {
			return true
		}
	}
	return false
}

// Status and wait share the same recipient and cursor rules.
func unreadMessage(run *model.Run, m *model.Message, me string, seen uint64) (uint64, bool) {
	if m.Kind == model.MsgQuestion {
		_, seq := run.QuestionTarget(m)
		return seq, seq > seen && questionFor(run, m, me)
	}
	return m.Seq, m.Seq > seen && slices.Contains(m.Recipients, me)
}

// commit records strictly what a wait result actually delivered under flock
// without touching ActiveRun, JoinedRun, or Spawned. Runs the session does
// not own (a read-only --run scope on another run) are never recorded, and a
// wait with zero owned deliveries never touches the cursor file at all (it
// must not create one in a fresh or read-only state directory).
func (s *Session) commit(res *WaitResult, byRun map[model.RunID]*api.RunView, deliv waitDeliveries, runOps map[model.RunID]opContext, owned map[model.RunID]bool) error {
	ownedAny := false
	for _, ag := range res.Settled {
		if v := byRun[model.RunID(ag.Run)]; v != nil && owned[v.Run.ID] {
			ownedAny = true
		}
	}
	for _, ag := range res.Gates {
		if v := byRun[model.RunID(ag.Run)]; v != nil && owned[v.Run.ID] {
			ownedAny = true
		}
	}
	for rid, seq := range deliv.msgSeq {
		if seq > 0 && owned[rid] {
			ownedAny = true
		}
	}
	for rid, seq := range deliv.boardSeq {
		if seq > 0 && owned[rid] {
			ownedAny = true
		}
	}
	for rid, seq := range deliv.peerSeq {
		if seq > 0 && owned[rid] {
			ownedAny = true
		}
	}
	for tg := range deliv.stalls {
		if owned[tg.run] {
			ownedAny = true
		}
	}
	if !ownedAny {
		return nil
	}
	return s.updateSessionCursors(func(c *cursors) {
		now := s.now()
		for _, ag := range res.Settled {
			if v := byRun[model.RunID(ag.Run)]; v != nil && owned[v.Run.ID] {
				if t := v.Run.Tasks[model.TaskID(ag.ID)]; t != nil {
					c.markReported(v.Run.ID, t)
				}
			}
		}
		for _, ag := range res.Gates {
			if v := byRun[model.RunID(ag.Run)]; v != nil && owned[v.Run.ID] {
				if t := v.Run.Tasks[model.TaskID(ag.ID)]; t != nil {
					c.markGateReported(v.Run.ID, t)
				}
			}
		}
		for tg, sc := range deliv.stalls {
			if v := byRun[tg.run]; v != nil && owned[tg.run] {
				if t := v.Run.Tasks[tg.id]; t != nil {
					c.markStallReported(tg.run, t, sc.Attempt, sc.ReportedAt, now)
				}
			}
		}
		for rid, seq := range deliv.msgSeq {
			if seq > 0 && owned[rid] {
				op := runOps[rid]
				c.seeForMember(rid, op.memberID, seq)
			}
		}
		for rid, seq := range deliv.boardSeq {
			if seq > 0 && owned[rid] {
				op := runOps[rid]
				c.seeBoardForMember(rid, op.memberID, seq)
			}
		}
		for rid, seq := range deliv.peerSeq {
			if seq > 0 && owned[rid] {
				op := runOps[rid]
				c.seePeerSeq(rid, op.memberID, seq)
			}
		}
	})
}

// watch long-polls one run and sends every newer view to out until ctx
// ends. Errors (a server restarting, a dropped connection) are retried with
// backoff, a local server that stopped is started again, and a server out of
// reach for lostGrace is sent to lost; a pruned run is simply no longer
// watched.
func (s *Session) watch(ctx context.Context, cli *api.Client, run model.RunID, after uint64, out chan<- *api.RunView, lost chan<- error) {
	backoff := retryStart
	var failing time.Time
	for ctx.Err() == nil {
		wait := pollWait
		if dl, ok := ctx.Deadline(); ok {
			wait = max(min(wait, time.Until(dl)), time.Second)
		}
		v, err := cli.Run(ctx, run, after, wait)
		if err != nil {
			var ae *api.Error
			if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
				return
			}
			if ctx.Err() != nil {
				return
			}
			if failing.IsZero() {
				failing = time.Now()
			}
			if err := s.revived(ctx, err); !transientErr(err) || time.Since(failing) > lostGrace {
				select {
				case lost <- err:
				default:
				}
				return
			}
			// A restarted server counts versions from 1 again: ask for
			// whatever it has now.
			after = 0
			if !sleep(ctx, &backoff) {
				return
			}
			continue
		}
		backoff, failing = retryStart, time.Time{}
		if v.Version == after {
			continue // the poll ran out with nothing new
		}
		after = v.Version
		select {
		case out <- v:
		case <-ctx.Done():
			return
		}
	}
}

// transientErr: a failure to talk to the server rather than a refusal from
// it, worth trying again.
func transientErr(err error) bool {
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae.Code == api.CodeInternal
	}
	var ne net.Error
	var ue *url.Error
	return errors.As(err, &ne) || errors.As(err, &ue) || errors.Is(err, io.ErrUnexpectedEOF)
}

// formatWaitProgress produces a compact, single-line live progress summary
// from an in-progress WaitResult using only structured counts, phases, active
// tool telemetry, and blocked dependencies (never raw worker prose).
func formatWaitProgress(res *WaitResult, total int) string {
	if res == nil || (total == 0 && len(res.Running) == 0 && len(res.Settled) == 0) {
		return ""
	}
	settled := len(res.Settled)
	var running, queued, blocked int
	var activeSnips []string
	var waitSnip string
	for _, ag := range res.Running {
		switch ag.State {
		case string(model.StateRunning), string(model.StatePlaced):
			running++
			if len(activeSnips) < 3 {
				snip := ag.ID
				switch {
				case ag.Activity != nil && ag.Activity.ActiveTool != "":
					snip += " " + ag.Activity.ActiveTool
					if ag.Activity.ActiveToolCount > 1 {
						snip += fmt.Sprintf("(+%d)", ag.Activity.ActiveToolCount-1)
					}
					if ag.Activity.ActiveToolSeconds >= 1 {
						snip += fmt.Sprintf(" %ds", ag.Activity.ActiveToolSeconds)
					}
				case ag.Activity != nil && ag.Activity.Phase != "":
					snip += " " + ag.Activity.Phase
				default:
					snip += " " + ag.State
				}
				activeSnips = append(activeSnips, snip)
			}
		case string(model.StatePending):
			queued++
		case string(model.StateBlocked):
			blocked++
			if waitSnip == "" {
				if ag.Why != "" {
					waitSnip = ag.ID + " " + ag.Why
				} else if deps := slices.Concat(ag.From, ag.Ref); len(deps) > 0 {
					if len(deps) > 2 {
						deps = deps[:2]
					}
					waitSnip = ag.ID + " waiting on " + strings.Join(deps, ", ")
				}
			}
		}
	}
	var counts []string
	if total > 0 {
		counts = append(counts, fmt.Sprintf("%d/%d settled", settled, total))
	}
	if running > 0 {
		counts = append(counts, fmt.Sprintf("%d running", running))
	}
	if queued > 0 {
		counts = append(counts, fmt.Sprintf("%d queued", queued))
	}
	if blocked > 0 {
		counts = append(counts, fmt.Sprintf("%d blocked", blocked))
	}
	parts := []string{strings.Join(counts, " · ")}
	if len(activeSnips) > 0 {
		parts = append(parts, strings.Join(activeSnips, " · "))
	}
	if waitSnip != "" {
		parts = append(parts, waitSnip)
	}
	return strings.Join(parts, " | ")
}
