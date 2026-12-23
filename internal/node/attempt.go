package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/runtime"
)

// attempt is one assignment this node holds, from acceptance until the
// server has acknowledged its finished record. One goroutine (run) moves it
// through its stages; the poll loop reads its report and hands it stops and
// messages.
type attempt struct {
	n    *Node
	asg  api.Assignment
	id   model.AttemptID
	dir  spool.Dir
	unit string
	log  *slog.Logger
	ship *shipper

	ctx    context.Context // ends with the agent, or when the attempt is discarded
	cancel context.CancelFunc
	done   chan struct{} // closed when run returns

	mu           sync.Mutex
	st           attemptState
	inbox        uint64             // seq of the newest message in the inbox
	interruptSeq uint64             // seq of the newest interrupt signal written to spool
	liveDiffs    map[string]bool    // in-flight live-diff request IDs
	waiting      int                // long-polls in flight through the socket
	lastWait     time.Time          // most recent active/completed socket long-poll (resets idle stall clock)
	stopping     bool               // a stop was asked for
	stopMat      context.CancelFunc // cancels materialization while it runs
	sock         *socketServer

	pullMu sync.Mutex // held by a pull while it merges into the workspace
}

func (n *Node) newAttempt(as api.Assignment) *attempt {
	ctx, cancel := context.WithCancel(n.ctx)
	a := &attempt{
		n: n, asg: as, id: as.Attempt,
		dir:  spool.Dir(filepath.Join(n.root, string(as.Attempt))),
		unit: runtime.UnitName(n.tag, string(as.Attempt)),
		log:  n.log.With("attempt", as.Attempt),
		ctx:  ctx, cancel: cancel, done: make(chan struct{}),
		liveDiffs: map[string]bool{},
		st:        attemptState{Stage: api.StageAccepted},
	}
	a.ship = &shipper{a: a, off: map[string]int64{}, known: map[string]bool{}}
	return a
}

// create makes the directory of a newly accepted attempt.
func (a *attempt) create() error {
	if err := os.MkdirAll(string(a.dir), 0o700); err != nil {
		return err
	}
	if err := a.dir.Create(); err != nil {
		return err
	}
	if err := spool.WriteJSON(a.dir.Assignment(), a.asg); err != nil {
		return err
	}
	return spool.WriteJSON(a.dir.State(), a.st)
}

// save writes state.json; the caller holds a.mu.
func (a *attempt) save() {
	if err := spool.WriteJSON(a.dir.State(), a.st); err != nil {
		a.log.Error("saving the attempt state", "err", err)
	}
}

func (a *attempt) setStage(stage string) {
	a.mu.Lock()
	a.st.Stage = stage
	a.save()
	a.mu.Unlock()
	a.n.kick()
}

func (a *attempt) launched() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.st.Launched.IsZero()
}

func (a *attempt) finishedRecord() *model.AttemptFinished {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.st.finished()
}

// report is the attempt as the next poll describes it.
func (a *attempt) report() api.AttemptReport {
	a.mu.Lock()
	r := api.AttemptReport{
		Attempt:      a.id,
		Stage:        a.st.Stage,
		Waiting:      a.waiting > 0,
		Inbox:        a.inbox,
		InterruptSeq: a.interruptSeq,
	}
	lastWait := a.lastWait
	a.mu.Unlock()
	if r.Stage == api.StageRunning || r.Stage == api.StageCapturing {
		var p spool.Progress
		if spool.ReadJSON(a.dir.Progress(), &p) == nil {
			r.Progress = p.Progress
			since := p.Output
			if lastWait.After(since) {
				since = lastWait
			}
			if !since.IsZero() {
				r.Progress.IdleSeconds = max(0, int(time.Since(since).Seconds()))
			}
			if p.ActiveTool != "" && !p.ActiveToolSince.IsZero() {
				r.Progress.ActiveToolSeconds = max(0, int(time.Since(p.ActiveToolSince).Seconds()))
			}
		}
	}
	return r
}

// run takes the attempt from wherever state.json says it is to the end.
// It returns early when the agent stops; the next agent resumes from there.
func (a *attempt) run() {
	defer close(a.done)
	defer a.closeSocket()
	ctx := a.ctx
	if a.finishedRecord() == nil {
		if !a.launched() {
			fin := a.launch(ctx)
			if ctx.Err() != nil {
				return
			}
			if fin != nil {
				a.finish(*fin)
			}
		}
		if a.finishedRecord() == nil {
			a.serveSocket()
			switch a.watch(ctx) {
			case watchShutdown:
				return
			case watchRejected:
				a.reject()
				return
			}
			fin, ok := a.capture(ctx)
			if !ok {
				return
			}
			a.finish(fin)
		}
	}
	switch a.deliverRecords(ctx) {
	case recordsAcked:
		a.log.Info("finished", "outcome", a.finishedRecord().Outcome)
		a.n.drop(a)
	case recordsRejected:
		a.reject()
	}
}

// finish makes the finished record; it ships after whatever came before it.
func (a *attempt) finish(f model.AttemptFinished) {
	f.Attempt = a.id
	a.mu.Lock()
	a.st.add(api.Record{Finished: &f})
	a.st.Stage = api.StageCapturing
	a.save()
	a.mu.Unlock()
	a.n.kick()
}

// stop carries out a stop the server asked for: before launch it ends
// materialization; after it, the stop marker goes first so that whatever
// systemd reports next reads as "stopped". A stop for an attempt whose unit
// already ended changes nothing, and so does one while another is under
// way; a stop of the unit that failed is tried again on the next request
// (the server repeats it until the attempt ends).
func (a *attempt) stop() {
	a.mu.Lock()
	if a.stopping || a.st.finished() != nil {
		a.mu.Unlock()
		return
	}
	a.stopping = true
	launched := !a.st.Launched.IsZero()
	if a.stopMat != nil {
		a.stopMat()
	}
	a.mu.Unlock()
	a.log.Info("stop requested")
	if launched {
		a.n.goDo(a.stopUnit)
	}
}

// stopRequested reports whether a stop was asked for.
func (a *attempt) stopRequested() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopping
}

const maxLiveDiffBytes = 4 << 20

// interrupt writes a monotonic interrupt trigger file into the attempt spool so
// the supervisor sends SIGINT to active child tool subprocesses without killing
// the worker harness itself.
func (a *attempt) interrupt(seq uint64) {
	a.mu.Lock()
	if seq <= a.interruptSeq || a.st.finished() != nil {
		a.mu.Unlock()
		return
	}
	if err := spool.WriteJSON(a.dir.Interrupt(), spool.InterruptSignal{Seq: seq}); err != nil {
		a.mu.Unlock()
		a.log.Warn("writing interrupt signal", "seq", seq, "err", err)
		return
	}
	a.interruptSeq = seq
	a.mu.Unlock()
	a.log.Info("interrupt requested", "seq", seq)
	a.n.kick()
}

// requestLiveDiff schedules a read-only live diff of the running workspace and
// posts the result back to the server. Duplicate poll deliveries of the same
// reqID are ignored while in flight.
func (a *attempt) requestLiveDiff(reqID string) {
	a.mu.Lock()
	if reqID == "" || a.liveDiffs[reqID] {
		a.mu.Unlock()
		return
	}
	if a.liveDiffs == nil {
		a.liveDiffs = map[string]bool{}
	}
	a.liveDiffs[reqID] = true
	a.mu.Unlock()

	a.n.goDo(func() {
		defer func() {
			a.mu.Lock()
			delete(a.liveDiffs, reqID)
			a.mu.Unlock()
		}()
		sub := a.computeLiveDiff(reqID)
		ctx, cancel := context.WithTimeout(a.n.ctx, 10*time.Second)
		defer cancel()
		if err := a.n.client.SubmitLiveDiff(ctx, a.id, sub); err != nil && ctx.Err() == nil {
			a.log.Warn("submitting live diff", "request_id", reqID, "err", err)
		}
	})
}

func (a *attempt) computeLiveDiff(reqID string) api.LiveDiffSubmission {
	sub := api.LiveDiffSubmission{Node: a.n.id, RequestID: reqID}
	a.mu.Lock()
	stage := a.st.Stage
	start := a.st.Start
	excludes := slices.Clone(a.st.Excludes)
	pulled := a.st.pulledCommits()
	a.mu.Unlock()

	if a.asg.Task.ReadOnly || a.asg.Workspace.Scratch {
		return sub
	}
	if stage != api.StageRunning || start == "" {
		sub.Error = "attempt is in stage " + stage + " (not running)"
		return sub
	}
	a.pullMu.Lock()
	defer a.pullMu.Unlock()

	ws := repo.Workspace{Dir: a.dir.Work(), Start: start, Excludes: excludes, Pulled: pulled}
	ctx, cancel := context.WithTimeout(a.n.ctx, 15*time.Second)
	defer cancel()
	var (
		diff      string
		truncated bool
		total     int64
		err       error
	)
	// Retry once if the active worker removed a temporary file mid-walk.
	for try := 0; try < 2; try++ {
		diff, truncated, total, err = a.n.objects.LiveDiff(ctx, ws, a.asg.Base.Commit, maxLiveDiffBytes)
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	if err != nil {
		sub.Error = err.Error()
		return sub
	}
	sub.Diff, sub.Truncated, sub.Bytes = diff, truncated, total
	return sub
}

func (a *attempt) stopUnit() {
	if exists(a.dir.Final()) {
		return
	}
	if f, err := os.OpenFile(a.dir.StopMarker(), os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Close()
	} else {
		a.log.Warn("writing the stop marker", "err", err)
	}
	if a.n.stopUnit(a.unit) != nil {
		a.mu.Lock()
		a.stopping = false
		a.mu.Unlock()
	}
}

// releaseStart drops the gc protection of a start commit this attempt
// merged from several results. Nothing the server's retention knows lists
// that commit, so kept it would hold every input result forever; by now the
// result commit, which is listed, has it as its parent. (Two attempts here
// with the same inputs share the commit; the other one's is then only as
// safe as any recent object, which gc's grace period covers.)
func (a *attempt) releaseStart() {
	a.mu.Lock()
	start := a.st.Start
	a.mu.Unlock()
	if len(a.asg.From) < 2 || start == "" {
		return
	}
	if err := a.n.objects.Release(context.WithoutCancel(a.n.ctx), start); err != nil {
		a.log.Warn("releasing the merged start commit", "commit", start, "err", err)
	}
}

// discard ends an attempt the server no longer wants: stop its goroutine and
// its unit, delete it, never report it again. Not for use from run.
func (a *attempt) discard(reason string) {
	a.log.Info("discarding", "reason", reason)
	a.cancel()
	<-a.done
	a.n.stopUnit(a.unit)
	a.n.drop(a)
}

// reject is discard from inside run, when the server refused its records.
func (a *attempt) reject() {
	a.log.Warn("the server refused this attempt's records; discarding it")
	a.n.stopUnit(a.unit)
	a.n.drop(a)
}

// launch materializes the workspace, prepares the job and starts the unit.
// It returns a finished record for an attempt that ends before its unit
// exists, and nil once the unit runs or when ctx ended.
func (a *attempt) launch(ctx context.Context) *model.AttemptFinished {
	mctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.mu.Lock()
	a.stopMat = cancel
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.stopMat = nil
		a.mu.Unlock()
	}()

	stoppedEarly := &model.AttemptFinished{Outcome: model.OutcomeStopped,
		Error: &model.Failure{Code: model.FailStopped, Message: "stopped before it was launched"}}
	if a.stopRequested() {
		return stoppedEarly
	}
	a.setStage(api.StageMaterializing)
	unit, err := a.materialize(mctx)
	switch {
	case ctx.Err() != nil:
		return nil
	case a.stopRequested():
		return stoppedEarly
	case err != nil:
		var ce *repo.ConflictError
		if errors.As(err, &ce) {
			a.log.Info("input conflict", "err", err)
			return &model.AttemptFinished{Outcome: model.OutcomeInputConflict, Error: &model.Failure{
				Code: model.FailInputConflict, Message: conflictMessage(a.asg, ce)}}
		}
		var pe *prepareError
		if errors.As(err, &pe) {
			a.log.Warn("harness preparation failed on this node", "err", err)
			return &model.AttemptFinished{Outcome: model.OutcomeFailed, Error: &model.Failure{
				Code: model.FailPrepare, Message: err.Error(), Infra: true}}
		}
		return infra(a, err)
	}

	a.serveSocket()
	// Launching is quick and must not be cut in half by the agent stopping.
	if err := a.n.rt.Launch(context.WithoutCancel(ctx), unit); err != nil {
		return infra(a, fmt.Errorf("launching the unit %s: %w", unit.Name, err))
	}
	a.markLaunched()
	a.log.Info("launched", "unit", unit.Name)
	if a.stopRequested() {
		a.n.goDo(a.stopUnit)
	}
	return nil
}

// markLaunched notes that the unit exists and makes the started record.
func (a *attempt) markLaunched() {
	a.mu.Lock()
	a.st.Launched = time.Now()
	a.st.Stage = api.StageRunning
	if len(a.st.Records) == 0 {
		var board *model.BoardExposure
		if a.st.Board != nil {
			cp := *a.st.Board
			cp.IDs = slices.Clone(a.st.Board.IDs)
			board = &cp
		}
		a.st.add(api.Record{Started: &model.AttemptStarted{
			Attempt:   a.id,
			StartTree: a.st.StartTree,
			Demoted:   slices.Clone(a.st.Demoted),
			Board:     board,
		}})
	}
	a.save()
	a.mu.Unlock()
	a.n.kick()
}

func infra(a *attempt, err error) *model.AttemptFinished {
	a.log.Warn("attempt failed on this node", "err", err)
	return &model.AttemptFinished{Outcome: model.OutcomeFailed,
		Error: &model.Failure{Code: model.FailInfra, Message: err.Error(), Infra: true}}
}

func conflictMessage(as api.Assignment, ce *repo.ConflictError) string {
	who := string(ce.Commit)
	for _, f := range as.From {
		if f.Commit == ce.Commit {
			who = "the result of " + string(f.Task)
		}
	}
	return fmt.Sprintf("merging %s into the earlier inputs conflicts in: %v", who, ce.Paths)
}

type watchEnd int

const (
	watchEnded watchEnd = iota
	watchShutdown
	watchRejected
)

// watch ships logs and records while the unit runs, until the finalizer's
// verdict appears or the unit is gone without one.
func (a *attempt) watch(ctx context.Context) watchEnd {
	t := time.NewTicker(tick)
	defer t.Stop()
	var progressed, reported time.Time
	for i := 1; ; i++ {
		if info, err := os.Stat(a.dir.Progress()); err == nil && info.ModTime().After(progressed) {
			progressed = info.ModTime()
			if time.Since(reported) >= progressEvery {
				reported = time.Now()
				a.n.kick()
			}
		}
		if err := a.ship.ship(ctx); err != nil && ctx.Err() == nil {
			a.log.Debug("shipping logs", "err", err)
		}
		if _, err := a.sendRecords(ctx); recordsRefused(err) {
			return watchRejected
		}
		if exists(a.dir.Final()) {
			return watchEnded
		}
		if i%activeEvery == 0 {
			names, err := a.n.rt.Active(ctx, a.unit)
			if err == nil && len(names) == 0 {
				return watchEnded
			}
		}
		select {
		case <-ctx.Done():
			return watchShutdown
		case <-t.C:
		}
	}
}
