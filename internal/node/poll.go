package node

import (
	"context"
	"errors"
	"maps"
	"os"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/vitarb/swarm/internal/api"
)

const (
	// pollBackoffMax bounds how long an idle remote node waits to notice an
	// on-demand server restart on the LAN.
	pollBackoffMax = 2 * time.Second
	// offlineLogEvery throttles repeated identical register/poll errors while
	// the server is stopped.
	offlineLogEvery = 5 * time.Minute
)

// errThrottle suppresses repeated identical network errors while keeping the
// first occurrence, error changes, and periodic summaries visible.
type errThrottle struct {
	last       string
	suppressed int
	lastLog    time.Time
}

func (e *errThrottle) shouldLog(err error, now time.Time) (log bool, suppressed int) {
	msg := err.Error()
	if msg != e.last || e.lastLog.IsZero() || now.Sub(e.lastLog) >= offlineLogEvery {
		sup := e.suppressed
		e.last, e.suppressed, e.lastLog = msg, 0, now
		return true, sup
	}
	e.suppressed++
	return false, 0
}

func (e *errThrottle) reset() int {
	sup := e.suppressed
	e.last, e.suppressed, e.lastLog = "", 0, time.Time{}
	return sup
}

// loop registers and long-polls until ctx ends, or until it updated the
// binary (it then reports true). Network trouble only delays it; attempts
// carry on in their units meanwhile.
func (n *Node) loop(ctx context.Context) (updated bool) {
	info := n.describe(ctx)
	n.host = newHostSampler()
	// A sysfs read can block in the kernel. Keep the sole GPU worker out
	// of the shutdown wait group and cancel its command and timers via ctx.
	go n.host.gpu.run(ctx, n.kick)
	n.goDo(func() { n.probeModels(ctx) })
	probed := time.Now()
	var triedUpdate time.Time
	var wantUpdate *api.BinaryInfo
	var straySince time.Time
	drainAcked := false
	refreshWant := false
	registered := false
	wait := defaultPollSeconds
	delay := backoffMin
	var errLog errThrottle
	for ctx.Err() == nil {
		if time.Since(probed) >= reprobe {
			next := n.describe(ctx)
			probed = time.Now()
			if !reflect.DeepEqual(next, info) || (n.o.Update != nil && n.o.Config.AutoUpdate) {
				info, registered, drainAcked = next, false, false
			}
		}
		if refreshWant && (triedUpdate.IsZero() || time.Since(triedUpdate) >= updateEvery) {
			refreshWant = false
			registered, drainAcked = false, false
		}
		if !registered {
			info.PollSeq = n.nextSeq()
			resp, err := n.client.Register(ctx, n.id, info)
			if hasCode(err, api.CodeProtocol) && n.o.Update != nil {
				// AutoUpdate=false is a hard pin even across protocol mismatches.
				// When enabled, protocol-mismatch updates proceed immediately because
				// an old-protocol node cannot report or upload results to the new
				// server; systemd units survive syscall.Exec and are recovered after.
				if !n.o.Config.AutoUpdate {
					if ok, sup := errLog.shouldLog(err, time.Now()); ok {
						n.log.Warn("server protocol mismatch and [node] auto_update = false; upgrade this node manually", "err", err, "suppressed", sup)
					}
					sleep(ctx, delay)
					delay = min(2*delay, pollBackoffMax)
					continue
				}
				if triedUpdate.IsZero() || time.Since(triedUpdate) >= updateEvery {
					triedUpdate = time.Now()
					uerr := n.o.Update(ctx, nil)
					if uerr == nil {
						return true
					}
					n.log.Warn("cannot follow the server's version", "err", uerr)
				}
			}
			if err != nil {
				if ctx.Err() == nil {
					if ok, sup := errLog.shouldLog(err, time.Now()); ok {
						if sup > 0 {
							n.log.Warn("register", "server", n.o.Server, "err", err, "suppressed", sup)
						} else {
							n.log.Warn("register", "server", n.o.Server, "err", err)
						}
					}
					sleep(ctx, delay)
					delay = min(2*delay, pollBackoffMax)
				}
				continue
			}
			registered = true
			drainAcked = false
			if n.needsUpdate(resp.ServerBinary) {
				wantUpdate = resp.ServerBinary
			} else {
				wantUpdate = nil
			}
			if sup := errLog.reset(); sup > 0 {
				n.log.Info("reconnected", "server", n.o.Server, "suppressed_errors", sup)
			}
			if resp.PollSeconds > 0 {
				wait = resp.PollSeconds
			}
			n.log.Info("registered", "server", n.o.Server, "epoch", n.epoch, "tag", n.tag)
		}
		updating := wantUpdate != nil && (triedUpdate.IsZero() || time.Since(triedUpdate) >= updateEvery)
		pollWait := wait
		if updating {
			n.cancelInference()
			if n.idleForUpdate() {
				straySince = time.Time{}
				if drainAcked {
					triedUpdate = time.Now()
					if uerr := n.runUpdateWithLease(ctx, wantUpdate); uerr == nil {
						return true
					} else {
						n.log.Warn("cannot follow the server's version", "err", uerr)
					}
					drainAcked = false
					refreshWant = true
					updating = false
				} else {
					// Idle and waiting only for the server to acknowledge Updating=true
					// with zero pending assignments; do not block a full poll interval.
					pollWait = 0
				}
			} else {
				drainAcked = false
				// If no attempts are tracked in memory yet a leftover directory on
				// disk blocks idleForUpdate for >10s, back off rather than holding
				// the node in permanent soft-drain.
				if n.hasNoActiveWork() {
					if straySince.IsZero() {
						straySince = time.Now()
					} else if time.Since(straySince) >= 10*time.Second {
						n.log.Warn("deferring self-update: leftover directory in node attempts root blocks idle state", "dir", n.root)
						triedUpdate = time.Now()
						straySince = time.Time{}
						updating = false
					}
					if updating {
						pollWait = min(wait, 2)
					}
				} else {
					straySince = time.Time{}
				}
			}
		} else {
			drainAcked = false
			straySince = time.Time{}
		}
		n.clearObjects(ctx)
		acked, err := n.poll(ctx, pollWait, updating)
		switch {
		case err == nil:
			delay = backoffMin
			if updating {
				drainAcked = acked
			}
			if sup := errLog.reset(); sup > 0 {
				n.log.Info("poll recovered", "suppressed_errors", sup)
			}
		case ctx.Err() != nil:
		case hasCode(err, api.CodeNotFound, api.CodeConflict):
			// The server restarted, or holds a newer epoch of this node.
			delay = backoffMin
			errLog.reset()
			n.log.Info("registering again", "reason", err)
			registered, drainAcked = false, false
		default:
			drainAcked = false
			if ok, sup := errLog.shouldLog(err, time.Now()); ok {
				if sup > 0 {
					n.log.Warn("poll", "err", err, "suppressed", sup)
				} else {
					n.log.Warn("poll", "err", err)
				}
			}
			sleep(ctx, delay)
			delay = min(2*delay, pollBackoffMax)
		}
	}
	return false
}

// needsUpdate reports whether the node should self-update to sb on a matching
// protocol. Breaking protocol mismatches update unconditionally on Register.
func (n *Node) needsUpdate(sb *api.BinaryInfo) bool {
	if n.o.Update == nil || !n.o.Config.AutoUpdate || sb == nil || sb.SHA256 == "" || n.selfSHA == "" {
		return false
	}
	if sb.Version == "" || sb.Version == "dev" {
		return false
	}
	if sb.OS != goruntime.GOOS || sb.Arch != goruntime.GOARCH {
		return false
	}
	if strings.EqualFold(sb.SHA256, n.selfSHA) {
		return false
	}
	if strings.EqualFold(n.o.Getenv("SWARM_NODE_UPDATED"), sb.SHA256) {
		return false
	}
	return true
}

func (n *Node) cancelInference() {
	n.mu.Lock()
	if slot := n.inference; slot != nil {
		slot.cancel()
		n.inference = nil
	}
	n.mu.Unlock()
}

func (n *Node) hasNoActiveWork() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.attempts) == 0 && n.inference == nil
}

// idleForUpdate reports whether no local attempts, spool directories, or
// background inference jobs are active, so syscall.Exec cannot disrupt work.
func (n *Node) idleForUpdate() bool {
	n.mu.Lock()
	busy := len(n.attempts) > 0 || n.inference != nil
	n.mu.Unlock()
	if busy {
		return false
	}
	entries, err := os.ReadDir(n.root)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			return false
		}
	}
	return true
}

// runUpdateWithLease runs Update while periodically heartbeating Updating=true
// polls so a slow binary download cannot outlive the worker's server lease.
func (n *Node) runUpdateWithLease(ctx context.Context, target *api.BinaryInfo) error {
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-t.C:
				_, _ = n.client.Poll(hbCtx, n.id, api.PollRequest{
					Epoch: n.epoch, Seq: n.nextSeq(), WaitSeconds: 0, Updating: true,
				})
			}
		}
	}()
	err := n.o.Update(ctx, target)
	cancel()
	<-done
	return err
}

// poll reports every attempt held and obeys the answer. A report that
// changes while the poll waits cancels it, so the server hears at once.
// acked is true only when the server answered the poll with zero assignments
// (confirming an update drain before replacing the executable).
func (n *Node) poll(ctx context.Context, wait int, updating bool) (acked bool, err error) {
	select {
	case <-n.kicks: // the reports below are fresh anyway
	default:
	}
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var kicked atomic.Bool
	stop := make(chan struct{})
	go func() {
		select {
		case <-n.kicks:
			kicked.Store(true)
			cancel()
		case <-stop:
		}
	}()
	reports, host := n.reports(), n.host.sample()
	if host != nil {
		host.GPUs = n.host.gpu.sample(time.Now(), len(reports) > 0, wait)
		if len(reports) > 0 && len(host.GPUs) > 0 {
			// Let the server answer on the sampling cadence instead
			// of cancelling in-flight control responses for telemetry.
			wait = min(wait, int(gpuInterval/time.Second))
		}
	}
	req := api.PollRequest{Epoch: n.epoch, Seq: n.nextSeq(), WaitSeconds: wait, Attempts: reports, Host: host, Updating: updating}
	n.mu.Lock()
	req.Inference = n.models
	if slot := n.inference; slot != nil {
		req.DisplayID = slot.id
		req.Title, req.Summary = slot.title, slot.summary
	}
	n.mu.Unlock()
	resp, err := n.client.Poll(pctx, n.id, req)
	close(stop)
	if err != nil {
		if kicked.Load() && ctx.Err() == nil {
			return false, nil
		}
		return false, err
	}
	if updating {
		n.cancelInference()
		resp.Title, resp.Summary = nil, nil
	}
	return len(resp.Assignments) == 0, n.obey(resp)
}

// errNotTaken makes the loop back off: the server offers an assignment
// again as soon as a poll does not report it, so a node that cannot take one
// (a full disk, say) would otherwise poll in a tight loop until the server
// gives up on the attempt.
var errNotTaken = errors.New("an assignment could not be taken")

func (n *Node) reports() []api.AttemptReport {
	n.mu.Lock()
	held := slices.Sorted(maps.Keys(n.attempts))
	as := make([]*attempt, len(held))
	for i, id := range held {
		as[i] = n.attempts[id]
	}
	n.mu.Unlock()
	out := make([]api.AttemptReport, 0, len(as))
	for _, a := range as {
		out = append(out, a.report())
	}
	return out
}

// obey acts on desired state. Everything in it repeats until a report shows
// it took effect, so each action is idempotent.
func (n *Node) obey(resp *api.PollResponse) error {
	n.offerInference(resp)
	var err error
	for _, as := range resp.Assignments {
		if !n.accept(as) {
			err = errNotTaken
		}
	}
	for _, id := range resp.Stop {
		if a := n.get(id); a != nil {
			a.stop()
		}
	}
	for _, id := range resp.Unknown {
		if a := n.get(id); a != nil {
			n.goDo(func() { a.discard("the server does not know it") })
		}
	}
	for _, d := range resp.Deliveries {
		if a := n.get(d.Attempt); a != nil {
			if derr := a.deliver(d.Messages); derr != nil {
				err = derr // the server repeats it at once: back off
			}
		}
	}
	for _, ir := range resp.Interrupt {
		if a := n.get(ir.Attempt); a != nil {
			a.interrupt(ir.Seq)
		}
	}
	for _, ld := range resp.LiveDiff {
		if a := n.get(ld.Attempt); a != nil {
			a.requestLiveDiff(ld.RequestID)
		}
	}
	return err
}
