package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Inside an agent's sandbox the node serves the attempt-scoped API on a Unix
// socket. These name it and the attempt it speaks for; the node sets them in
// every job's environment (internal/node/spool).
const (
	envSocket  = "SWARM_AGENT_SOCKET"
	envRun     = "SWARM_RUN"
	envTask    = "SWARM_TASK"
	envAttempt = "SWARM_ATTEMPT"
)

// sandboxSocket is where the socket is inside a sandbox. A variable so tests
// can point it elsewhere.
var sandboxSocket = "/run/swarm/agent.sock"

// detectAttempt reports whether the session runs inside an attempt, and as
// which.
//
// A process that carries an attempt's identity is an agent whether or not its
// socket is there. Without the socket it gets an error, never the Lead's
// role: an agent that quietly became a Lead would start a server of its own
// inside its sandbox and hand its tasks to nobody.
func detectAttempt(getenv func(string) string, hasAPI bool) (attemptID, string, bool, error) {
	id := attemptID{
		run:     model.RunID(getenv(envRun)),
		task:    model.TaskID(getenv(envTask)),
		attempt: model.AttemptID(getenv(envAttempt)),
	}
	sock := getenv(envSocket)
	if sock == "off" && id.attempt == "" {
		return attemptID{}, "", false, nil
	}
	if sock == "" {
		if hasAPI && id.run == "" && id.task == "" && id.attempt == "" {
			return attemptID{}, "", false, nil
		}
		sock = sandboxSocket
		if _, err := os.Stat(sock); err != nil {
			if id.attempt == "" {
				return attemptID{}, "", false, nil
			}
			return id, "", true, fmt.Errorf("this agent has no connection to swarm (no socket at %s), "+
				"so it cannot start, wait for or message other agents; carry on with the task itself", sock)
		}
	}
	return id, sock, true, nil
}

// openAttempt finishes Open for attempt mode: the run is fixed, nothing is
// snapshotted and no server is started; the node behind the socket adds the
// attempt's identity and its own credentials.
func (s *Session) openAttempt(o Options, a attemptID, sock string) error {
	if a.run == "" || a.task == "" {
		return fmt.Errorf("%s is set but %s or %s is not: this looks like an agent sandbox the node did not prepare", envSocket, envRun, envTask)
	}
	s.attempt, s.me = &a, string(a.task)
	s.id = model.NameFrom("attempt-" + string(a.attempt))
	if s.id == "" {
		s.id = model.NameFrom("task-" + string(a.task))
	}
	s.cfg = o.Config
	if s.api = o.API; s.api == nil {
		var err error
		if s.api, err = api.New("unix://"+sock, ""); err != nil {
			return err
		}
	}
	if s.state = o.State; s.state == "" {
		if home := o.Getenv("HOME"); home != "" {
			s.state = filepath.Join(home, ".swarm")
		}
	}
	return nil
}

// Ask posts a question and blocks until its answer arrives: request-reply
// for an agent that cannot go on without the Lead's (or its parent's) word.
// to is "lead", "parent" or an agent id; empty means the parent, which is
// the Lead for a top-level agent.
func (s *Session) Ask(ctx context.Context, to, text string) (*Message, error) {
	if s.attempt == nil {
		return nil, errors.New("ask is for agents: the Lead answers questions with message --reply-to")
	}
	if to == "" {
		to = model.AddrParent
	}
	run := s.attempt.run
	resp, err := s.api.PostMessage(ctx, run, api.MessageRequest{To: to, Kind: model.MsgQuestion, Body: text})
	if err != nil {
		return nil, explain(err, to)
	}
	var after uint64
	backoff := retryStart
	for {
		v, err := s.api.Run(ctx, run, after, pollWait)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			after = 0 // a restarted server counts versions from 1 again
			if !sleep(ctx, &backoff) {
				return nil, ctx.Err()
			}
			continue
		}
		backoff = retryStart
		after = v.Version
		if i := slices.IndexFunc(v.Run.Messages, func(m model.Message) bool {
			return m.ReplyTo == resp.ID && m.Kind == model.MsgAnswer
		}); i >= 0 {
			m := toMessage(v.Run, v.Run.Messages[i])
			return &m, nil
		}
	}
}

// Long-poll and retry timings.
const (
	pollWait   = 55 * time.Second // under the server's 60 s cap
	retryStart = 250 * time.Millisecond
	retryMax   = 2 * time.Second
)

// sleep waits out one backoff step; false when ctx ended first.
func sleep(ctx context.Context, d *time.Duration) bool {
	t := time.NewTimer(*d)
	defer t.Stop()
	*d = min(2**d, retryMax)
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
