package supervisor

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
	"github.com/vitarb/swarm/internal/scrub"
	"github.com/vitarb/swarm/internal/stream"
)

// Supervise runs the job in dir to its end and returns the process exit code.
// It is the main process of an attempt's unit: `swarm _supervise <dir>`.
//
// The exit code says only whether a result was written; the result says
// how the job went.
func Supervise(ctx context.Context, dir spool.Dir) int {
	// SIGTERM is systemd stopping the unit or timing it out; SIGINT is a
	// person at a terminal. Either way: stop the worker, write what is known.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return supervise(ctx, dir, defaultLimits)
}

// run is one supervision. The readers fill in their fields; they are read
// only after the readers are done.
type run struct {
	dir    spool.Dir
	lim    limits
	job    spool.Job
	sc     *scrub.Scrubber
	prog   *progress
	res    spool.Result
	cgroup string // the unit's; empty when unconfined
	logs   []*logFile
	output *logFile // the output log, once opened

	setupTail []string // the setup command's last output lines

	tracker    *stream.Tracker
	outcome    stream.Outcome
	toolErrors int
	jobStarted time.Time
	agentMS    *int64
	stderr     *lineSink
}

func supervise(ctx context.Context, dir spool.Dir, lim limits) int {
	r := &run{dir: dir, lim: lim, sc: &scrub.Scrubber{}}
	r.res.Started = lim.now()
	r.prog = &progress{now: lim.now, every: lim.progressEvery,
		write: func(p spool.Progress) { _ = spool.WriteJSON(dir.Progress(), p) }}
	_ = os.MkdirAll(dir.Spool(), 0o700)
	if err := r.execute(ctx); err != nil {
		// It never ran: not the task's fault, so the server may retry it
		// elsewhere.
		r.res.Outcome = model.OutcomeFailed
		r.res.Error = &model.Failure{Code: model.FailInfra, Infra: true, Message: r.message(err.Error())}
	}
	r.res.Finished = lim.now()
	r.res.Metrics.DurationMS = r.res.Finished.Sub(r.res.Started).Milliseconds()
	r.prog.update(true, func(*spool.Progress) {})
	if err := spool.WriteJSON(dir.Result(), r.res); err != nil {
		fmt.Fprintln(os.Stderr, "swarm _supervise:", err)
		return 1
	}
	return 0
}

// execute runs the job and records how it went. An error means it could
// not be run at all.
func (r *run) execute(ctx context.Context) error {
	if err := spool.ReadJSON(r.dir.Job(), &r.job); err != nil {
		return fmt.Errorf("reading the job: %w", err)
	}
	for _, s := range r.job.Secrets {
		r.sc.Register(s, "secret")
	}
	defer r.closeLogs()

	var readOut, readErr func(io.Reader)
	var begin func(*spool.Progress) // the progress once the command starts
	switch r.job.Kind {
	case model.KindAgent:
		driver, err := stream.NewDriver(r.job.Harness)
		if err != nil {
			return err
		}
		begin = func(p *spool.Progress) { p.Phase, p.LastAction = "starting", "Launching "+r.job.Harness }
		events, err := r.openLog(api.LogStream, r.lim.streamLog, streamMarker(r.lim.streamLog))
		if err != nil {
			return err
		}
		stderr, err := r.openLog(api.LogStderr, r.lim.stderrLog, textMarker(r.lim.stderrLog))
		if err != nil {
			return err
		}
		r.stderr = &lineSink{log: stderr, chars: r.lim.lineChars, keep: r.lim.tailLines,
			onLine: func(string) { r.prog.output(nil) }}
		readOut = func(rd io.Reader) { r.readStream(rd, driver, events) }
		readErr = func(rd io.Reader) { copyLines(rd, scrub.NewWriter(r.stderr, r.sc), 4*r.lim.lineChars) }
	case model.KindCheck:
		begin = func(p *spool.Progress) { p.Phase = "running" }
		output, err := r.outputLog()
		if err != nil {
			return err
		}
		readOut = func(rd io.Reader) { r.readOutput(rd, output, 0) }
	default:
		return fmt.Errorf("unknown task kind %q", r.job.Kind)
	}

	if !r.job.Unconfined {
		cg, err := runtime.SelfCgroupDir()
		if err != nil {
			return fmt.Errorf("finding the unit's cgroup: %w", err)
		}
		// A user manager without delegated controllers accepts the caps and
		// enforces none; running anyway could take the host down.
		if _, err := runtime.ConfirmLimits(cg, r.job.Resources.MemoryMiB, r.job.Resources.PIDs); err != nil {
			return fmt.Errorf("resource caps are not in force: %w", err)
		}
		r.cgroup = cg
	}

	var sampler *runtime.Sampler
	if r.cgroup != "" {
		samples, err := r.openLog(api.LogSamples, r.lim.samplesLog, samplesMarker)
		if err != nil {
			return err
		}
		sampler = runtime.StartSampler(r.cgroup, r.lim.sampleEvery, func(s runtime.Sample) {
			r.writeJSONLine(samples, s)
			r.prog.addSample(s)
		})
	}
	stopTick := make(chan struct{})
	go r.prog.tick(r.lim.progressEvery, stopTick)
	ready, exit, terminated, err := r.setup(ctx)
	if err == nil && ready {
		if r.job.Kind == model.KindAgent {
			if dl, ok := spool.ComputeDeadline(r.res.Started, r.job.Resources.TimeoutSeconds); ok {
				_ = os.MkdirAll(r.dir.Inbox(), 0o700)
				_ = spool.WriteJSON(r.dir.Deadline(), dl)
			}
		}
		r.prog.update(true, begin)
		r.jobStarted = r.lim.now()
		exit, terminated, err = r.runJob(ctx, readOut, readErr)
		ms := max(int64(0), r.lim.now().Sub(r.jobStarted).Milliseconds())
		r.agentMS = &ms
	}
	close(stopTick)
	if sampler != nil {
		sampler.Stop() // the exit sample has the final CPU time and peak
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil // told to stop before it even started: nothing to judge
		}
		return err
	}
	if !ready {
		r.recordSetup(exit, terminated)
		return nil
	}
	r.record(exit, terminated)
	return nil
}

// runJob runs the job's own command: the harness CLI or the check.
func (r *run) runJob(ctx context.Context, readOut, readErr func(io.Reader)) (exit int, terminated bool, err error) {
	cmd, err := r.command(ctx, r.job.Sandbox)
	if err != nil {
		return 0, false, err
	}
	if r.job.Stdin != "" {
		f, err := os.Open(r.job.Stdin)
		if err != nil {
			return 0, false, err
		}
		defer f.Close()
		cmd.Stdin = f // a file, not a reader: no copying goroutine to wait for
	}
	exit, terminated, err = r.runCommand(ctx, cmd, readOut, readErr)
	if err != nil {
		return 0, false, fmt.Errorf("starting the command: %w", err)
	}
	return exit, terminated, nil
}

// record fills in the result once the command has ended and its output has
// been read. Terminated, the supervisor judges nothing: systemd's verdict
// and the stop marker say what happened.
func (r *run) record(exit int, terminated bool) {
	if !terminated {
		r.res.Exit = &exit
	}
	r.recordCgroup()
	if r.job.Kind == model.KindAgent {
		r.judgeAgent(exit, terminated)
		return
	}
	if terminated {
		return
	}
	if exit == 0 {
		r.res.Outcome = model.OutcomeDone
		return
	}
	r.fail(model.FailExit, fmt.Sprintf("exit status %d", exit))
}

// recordCgroup takes the unit's figures from the last sample and its OOM
// count.
func (r *run) recordCgroup() {
	last := r.prog.lastSample()
	r.res.Metrics.CPUSeconds = float64(last.CPUUsec) / 1e6
	r.res.Metrics.PeakMemoryMiB = int(last.PeakBytes >> 20)
	if r.cgroup != "" {
		r.res.OOM = runtime.OOMKilled(r.cgroup)
	}
}

func (r *run) fail(code, msg string) {
	r.res.Outcome = model.OutcomeFailed
	r.res.Error = &model.Failure{Code: code, Message: r.message(msg)}
}

// message is a failure message as it may leave the unit: scrubbed and bounded.
func (r *run) message(s string) string { return bound(r.sc.Scrub(s), 2000) }

func (r *run) openLog(name string, limit int64, marker string) (*logFile, error) {
	l, err := openLog(r.dir.Log(name), limit, marker)
	if err == nil {
		r.logs = append(r.logs, l)
	}
	return l, err
}

// outputLog opens the output log once: the setup command and a check both
// write to it, and two handles would each count only their own bytes
// against the cap.
func (r *run) outputLog() (*logFile, error) {
	if r.output == nil {
		l, err := r.openLog(api.LogOutput, r.lim.outputLog, textMarker(r.lim.outputLog))
		if err != nil {
			return nil, err
		}
		r.output = l
	}
	return r.output, nil
}

func (r *run) closeLogs() {
	for _, l := range r.logs {
		l.Close()
	}
}
