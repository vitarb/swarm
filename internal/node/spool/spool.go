// Package spool is the contract between the node agent and the two processes
// that run inside an attempt's unit, the supervisor and the finalizer: the
// layout of an attempt directory and the files that cross the unit boundary.
//
// The node agent prepares the directory and writes job.json. The supervisor
// runs the job and writes everything under spool/ except final.json, which
// is the finalizer's. The node agent alone talks to the server: it ships the
// logs by offset and turns result.json and final.json into attempt.finished.
package spool

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/runtime"
)

// Dir is one attempt's directory on its node.
type Dir string

func (d Dir) path(elem ...string) string {
	return filepath.Join(append([]string{string(d)}, elem...)...)
}

// Written by the node agent before the unit starts.
func (d Dir) Job() string        { return d.path("job.json") }
func (d Dir) Assignment() string { return d.path("assignment.json") } // the api.Assignment as received
func (d Dir) State() string      { return d.path("state.json") }      // the agent's own notes; nothing in the unit reads it
func (d Dir) Prompt() string     { return d.path("prompt") }

// Mounted into the sandbox.
func (d Dir) Work() string     { return d.path("work") }    // /workspace
func (d Dir) Home() string     { return d.path("home") }    // /worker
func (d Dir) Inputs() string   { return d.path("inputs") }  // /inputs
func (d Dir) Publish() string  { return d.path("publish") } // /publish
func (d Dir) Inbox() string    { return d.path("inbox") }   // /inbox
func (d Dir) Deadline() string { return d.path("inbox", "deadline.json") }
func (d Dir) Socket() string   { return d.path("sock") } // /run/swarm

// SocketFile is the attempt-scoped API socket the node agent serves.
func (d Dir) SocketFile() string { return d.path("sock", SocketName) }

// Written inside the unit.
func (d Dir) Spool() string    { return d.path("spool") }
func (d Dir) Progress() string { return d.path("spool", "progress.json") }
func (d Dir) Result() string   { return d.path("spool", "result.json") }
func (d Dir) Answer() string   { return d.path("spool", "answer.md") } // an agent's final text, scrubbed
func (d Dir) Final() string    { return d.path("spool", "final.json") }

// Log is the file behind one of the api.Log* names. Logs only ever grow, so
// the agent ships them by byte offset.
func (d Dir) Log(name string) string { return d.path("spool", name) }

// StopMarker exists once the node agent has asked for the stop, so that
// whatever systemd reports afterwards is read as "stopped".
func (d Dir) StopMarker() string { return d.path("spool", "stop") }

// Interrupt carries the latest monotonic interrupt sequence requested by the
// node agent so the supervisor can deliver SIGINT to active child tool
// subprocesses without killing the worker harness.
func (d Dir) Interrupt() string { return d.path("spool", "interrupt.json") }

// InterruptSignal is written atomically to Dir.Interrupt() by the node agent.
type InterruptSignal struct {
	Seq uint64 `json:"seq"`
}

const (
	SocketName = "agent.sock"
	// SocketEnv names the socket for a swarm CLI that runs outside a sandbox
	// (the fake runtime); inside one it is always /run/swarm/agent.sock.
	SocketEnv = "SWARM_AGENT_SOCKET"

	// The attempt's identity, set in every job's environment for the swarm
	// CLI that runs inside it.
	RunEnv     = "SWARM_RUN"
	TaskEnv    = "SWARM_TASK"
	AttemptEnv = "SWARM_ATTEMPT"
)

// Create makes the directory and everything in it that must exist before a
// unit starts. Private to the user: logins are copied into home/.
func (d Dir) Create() error {
	for _, p := range []string{d.Work(), d.Home(), d.Inputs(), d.Publish(), d.Inbox(), d.Socket(), d.Spool()} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// Job is everything the supervisor needs. It runs the job as told and
// decides nothing about mounts, credentials or the network.
type Job struct {
	Attempt model.AttemptID `json:"attempt"`
	Kind    model.TaskKind  `json:"kind"`
	Harness string          `json:"harness,omitempty"` // an agent task's stream driver
	Check   string          `json:"check,omitempty"`   // a check task's name, for its result

	// Sandbox is the complete command. Its Argv is the harness CLI or the
	// check's shell command.
	Sandbox runtime.Sandbox `json:"sandbox"`
	// Unconfined runs Sandbox.Argv as a plain child process instead: working
	// directory Sandbox.Workspace, the supervisor's environment plus
	// Sandbox.Env, no namespaces and no cgroup to read. The fake runtime
	// uses it.
	Unconfined bool `json:"unconfined,omitempty"`
	// Setup is a shell command run first, the same way and in the same
	// workspace (deps = "setup"); the worker starts only if it exits 0.
	Setup string `json:"setup,omitempty"`

	Stdin     string          `json:"stdin,omitempty"`   // a file piped to the command; empty means /dev/null
	Secrets   []string        `json:"secrets,omitempty"` // values scrubbed from everything written to the spool
	Resources model.Resources `json:"resources"`         // the caps the unit was launched with, to confirm them
}

// Result is the supervisor's account of the run, written once, last.
type Result struct {
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	// Exit is the command's exit code; nil if it never ran or the supervisor
	// was told to terminate before it ended.
	Exit *int `json:"exit,omitempty"`
	// Outcome is done or failed as the supervisor judged it. Empty when the
	// supervisor was terminated first: then systemd's verdict in final.json
	// and the stop marker say what happened.
	Outcome model.Outcome  `json:"outcome,omitempty"`
	Error   *model.Failure `json:"error,omitempty"`
	Answer  bool           `json:"answer,omitempty"` // answer.md holds the final text
	OOM     bool           `json:"oom,omitempty"`    // the cgroup counted an OOM kill
	Usage   model.Usage    `json:"usage"`
	Metrics model.Metrics  `json:"metrics"`
}

// Final is systemd's verdict, recorded by ExecStopPost after every process
// of the unit is gone. It exists even when the supervisor was killed.
type Final struct {
	ServiceResult string `json:"service_result"` // success, exit-code, signal, timeout, oom-kill, ...
	ExitCode      string `json:"exit_code,omitempty"`
	ExitStatus    string `json:"exit_status,omitempty"`
	// Read from the unit's cgroup at the very end, for when the supervisor
	// could not write its own figures.
	OOM           bool    `json:"oom,omitempty"`
	CPUSeconds    float64 `json:"cpu_seconds,omitempty"`
	PeakMemoryMiB int     `json:"peak_memory_mib,omitempty"`
}

// Deadline is the supervisor's trusted soft wrap-up contract for an agent
// attempt, written once atomically to /inbox/deadline.json at launch and
// anchored to the unit's actual start time (matching systemd RuntimeMaxSec).
type Deadline struct {
	StartedAt       time.Time `json:"started_at"`
	HardDeadline    time.Time `json:"hard_deadline"`
	WarnAt          time.Time `json:"warn_at"`
	TimeoutSeconds  int       `json:"timeout_seconds"`
	WarnLeadSeconds int       `json:"warn_lead_seconds"`
}

// ComputeDeadline derives the soft wrap-up window for a unit that started at
// unitStarted with effective timeoutSeconds. Tasks with timeoutSeconds < 120
// skip soft warnings (returns false) because brief.go already carries a short
// deadline note. Lead time is 15% of timeoutSeconds clamped to [30s, 180s].
func ComputeDeadline(unitStarted time.Time, timeoutSeconds int) (Deadline, bool) {
	if timeoutSeconds < 120 || unitStarted.IsZero() {
		return Deadline{}, false
	}
	lead := min(max((timeoutSeconds*15)/100, 30), 180)
	started := unitStarted.UTC()
	hard := started.Add(time.Duration(timeoutSeconds) * time.Second)
	warn := hard.Add(-time.Duration(lead) * time.Second)
	return Deadline{
		StartedAt:       started,
		HardDeadline:    hard,
		WarnAt:          warn,
		TimeoutSeconds:  timeoutSeconds,
		WarnLeadSeconds: lead,
	}, true
}

// Progress is the supervisor's latest view of its worker, replaced in place
// about once a second. The node agent reports it in its polls.
type Progress struct {
	api.Progress
	// Output is when the worker last wrote anything; the agent derives
	// Progress.IdleSeconds from it.
	Output time.Time `json:"output"`
	// ActiveToolSince is when the oldest active tool started; the agent derives
	// Progress.ActiveToolSeconds from it.
	ActiveToolSince time.Time `json:"active_tool_since,omitzero"`
}

// WriteJSON replaces a file atomically, so a reader never sees half of it.
func WriteJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFile(path, append(b, '\n'))
}

// WriteFile replaces a file atomically.
func WriteFile(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadJSON reads a file written by WriteJSON. A missing file is an error
// that matches fs.ErrNotExist.
func ReadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
