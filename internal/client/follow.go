package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// FollowLog streams the deciding attempt's log until it finishes or ctx is
// canceled. It follows the same attempt even if the agent is retried. The id
// may be bare or qualified "<run>/<task>"; a qualified id resolves
// read-only across sessions, so --run works for any run the token can read.
func (s *Session) FollowLog(ctx context.Context, id string, w io.Writer) error {
	return s.FollowLogVerbose(ctx, id, w, false)
}

// FollowLogVerbose streams the deciding attempt's log like FollowLog, showing
// full captured shell output tails and fast tool durations when verbose is true.
func (s *Session) FollowLogVerbose(ctx context.Context, id string, w io.Writer, verbose bool) (err error) {
	defer func() {
		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			err = nil
		}
	}()

	f, _, err := s.lookupReadOnly(ctx, id, s.visible)
	if err != nil {
		return err
	}
	run := f.view.Run
	a := run.Deciding(f.task)
	if a == nil && f.task.State.Terminal() {
		return fmt.Errorf("%s never started (%s)", id, f.task.State)
	}
	if a == nil || (a.Active() && a.Lost == nil && a.Started.IsZero()) {
		return fmt.Errorf("%s has not started yet (%s)", id, f.task.State)
	}
	attemptID := a.ID

	stream := logLineWriter{out: w, renderer: logRenderer{verbose: verbose}}
	var offset int64
	for {
		live := a.Active() && a.Lost == nil
		var wait time.Duration
		if live {
			wait = 20 * time.Second
		}
		n, size, err := s.api.GetLog(ctx, attemptID, api.LogStream, offset, wait, &stream)
		if err != nil {
			return s.serverErr(err)
		}
		offset += n
		if !live {
			if n == 0 || offset >= size {
				break
			}
			continue
		}
		if n == 0 {
			view, err := s.api.Run(ctx, run.ID, 0, 0)
			if err != nil {
				return s.serverErr(err)
			}
			if s.ownsRun(view.Run) {
				s.setView(view) // a foreign or formerly-joined run's views stay local to this follow
			}
			run = view.Run
			a = run.Attempt(attemptID)
			if a == nil {
				return fmt.Errorf("attempt %s for %s is no longer available", attemptID, id)
			}
			// Read once more after observing completion in case final bytes
			// arrived after the long-poll took its snapshot.
		}
	}
	if len(stream.pending) > 0 {
		if err := stream.renderer.line(w, stream.pending); err != nil {
			return err
		}
	}
	if t := run.Task(f.task.Spec.ID); t != nil && t.State.Terminal() && t.State != model.StateDone {
		return s.followStderr(ctx, attemptID, w)
	}
	return nil
}

func (s *Session) followStderr(ctx context.Context, attempt model.AttemptID, w io.Writer) error {
	// Probe the size without downloading the log, then request its tail.
	// The stderr fetch is best effort, so ignore fetch errors.
	_, size, err := s.api.GetLog(ctx, attempt, api.LogStderr, math.MaxInt64, 0, io.Discard)
	if err != nil || size == 0 {
		return nil
	}
	var tail bytes.Buffer
	if _, _, err := s.api.GetLog(ctx, attempt, api.LogStderr, max(0, size-stderrTail), 0, &tail); err != nil {
		return nil
	}
	data := tail.Bytes()
	if len(data) > stderrTail {
		data = data[len(data)-stderrTail:]
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	_, err = fmt.Fprintf(w, "--- stderr ---\n%s", data)
	return err
}

// logLineWriter renders complete lines as they arrive from GetLog, keeping
// any partial line for the next write or long-poll response.
type logLineWriter struct {
	out      io.Writer
	renderer logRenderer
	pending  []byte
}

func (w *logLineWriter) Write(p []byte) (int, error) {
	var written int
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.pending = append(w.pending, p...)
			return written + len(p), nil
		}
		line := p[:i]
		if len(w.pending) > 0 {
			line = append(w.pending, line...)
			w.pending = w.pending[:0]
		}
		if err := w.renderer.line(w.out, line); err != nil {
			return written, err
		}
		written += i + 1
		p = p[i+1:]
	}
	return written, nil
}
