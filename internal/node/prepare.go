package node

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
)

// prepareError marks a failure while preparing a harness on this node (such as
// an expired login or missing harness) so the server retries only if another
// feasible node exists.
type prepareError struct{ err error }

func (e *prepareError) Error() string { return e.err.Error() }
func (e *prepareError) Unwrap() error { return e.err }

// prepare turns the materialized directory into the job the supervisor runs
// and the unit that runs it.
func (a *attempt) prepare(ctx context.Context, dp deps) (spool.Job, runtime.Unit, error) {
	n, d, t := a.n, a.dir, a.asg.Task
	cfg := n.o.Config
	mounts := runtime.HostTools{
		Toolchains:    cfg.Toolchains,
		Caches:        cfg.Caches && !a.asg.Workspace.IsolateCaches,
		AllowBinaries: a.asg.Workspace.AllowBinaries,
		ROMounts:      cfg.ROMounts,
	}.Mounts()
	var runCacheMounts runtime.Mounts
	if cfg.Caches && a.asg.Workspace.IsolateCaches && a.asg.Workspace.RunBuildCache {
		runCacheMounts = runtime.RunBuildCacheMounts(n.runBuildCacheDir(a.asg.Run))
	}
	sb := runtime.Sandbox{
		Workspace: d.Work(), Home: d.Home(), Inputs: d.Inputs(), Publish: d.Publish(), Inbox: d.Inbox(),
		SwarmBinary: n.o.Self, CPUs: t.Resources.CPU, ReadOnlyWorkspace: t.ReadOnly, Env: map[string]string{},
	}
	if t.Kind == model.KindAgent {
		sb.Socket = d.Socket()
		// Pre-create an empty /inbox/messages.md so workers checking the inbox
		// before any message arrives never hit a noisy ENOENT tool error.
		if f, err := os.OpenFile(filepath.Join(d.Inbox(), inboxMD), os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
			_ = f.Close()
		}
	}
	job := spool.Job{Attempt: a.id, Kind: t.Kind, Unconfined: n.o.Unconfined, Setup: dp.setup}
	res := t.Resources
	switch t.Kind {
	case model.KindAgent:
		ad, ok := harness.Get(t.Harness, n.o.Getenv)
		if !ok {
			return job, runtime.Unit{}, &prepareError{fmt.Errorf("harness %q is not available on node %s", t.Harness, n.id)}
		}
		hc := harnessConfig(cfg, t.Harness)
		var reads []string
		for _, b := range mounts.Binds {
			reads = append(reads, b.Target)
		}
		for _, b := range runCacheMounts.Binds {
			reads = append(reads, b.Target)
		}
		plan, err := ad.Prepare(ctx, harness.Request{
			Model: t.Model, Effort: t.Effort, Timeout: time.Duration(res.TimeoutSeconds) * time.Second,
			Home: d.Home(), Dir: string(d), Prompt: d.Prompt(),
			Binary: hc.Binary, ExtraArgs: hc.ExtraArgs, ReadPaths: reads, Getenv: n.o.Getenv,
		})
		if err != nil {
			return job, runtime.Unit{}, &prepareError{fmt.Errorf("%s on node %s: %w", t.Harness, n.id, err)}
		}
		for _, w := range plan.Warnings {
			a.log.Warn("harness", "warning", w)
		}
		sb.Argv = plan.Argv
		sb.LoopbackPorts = append(append([]int(nil), plan.LoopbackPorts...), cfg.LoopbackPorts...)
		maps.Copy(sb.Env, plan.Env)
		for _, b := range plan.Binds {
			sb.Binds = append(sb.Binds, runtime.Bind{Source: b.Source, Target: b.Target, Writable: b.Writable})
		}
		// Job.Harness names the stream driver (the fake speaks Claude's).
		job.Harness, job.Stdin, job.Secrets = ad.Driver().Name(), plan.Stdin, plan.Secrets
		// The unit's timeout is the smaller of the task's and the plan's (a
		// login that expires sooner clamps it).
		if secs := int(max(time.Second, plan.Timeout) / time.Second); plan.Timeout > 0 && (res.TimeoutSeconds <= 0 || secs < res.TimeoutSeconds) {
			res.TimeoutSeconds = secs
		}
	case model.KindCheck:
		// A check is a command line from swarm.toml: sh -c runs a plain
		// one word by word and also takes pipes and &&.
		sb.Argv = []string{"/bin/sh", "-c", t.Command}
		sb.Offline = t.Offline
		job.Check = t.Check
	default:
		return job, runtime.Unit{}, fmt.Errorf("unknown task kind %q", t.Kind)
	}

	sb.Binds = append(sb.Binds, dp.binds...)
	maps.Copy(sb.Env, dp.env)
	sb.Env[spool.RunEnv] = string(a.asg.Run)
	sb.Env[spool.TaskEnv] = string(t.ID)
	sb.Env[spool.AttemptEnv] = string(a.id)
	mounts.Apply(&sb)
	runCacheMounts.Apply(&sb)
	if n.o.Unconfined {
		unconfine(&sb, d, n.o.Self)
	}
	job.Sandbox, job.Resources = sb, res

	unit := runtime.Unit{
		Name:      a.unit,
		Argv:      []string{n.o.Self, "_supervise", string(d)},
		StopPost:  []string{n.o.Self, "_finish", string(d)},
		Resources: res,
	}
	return job, unit, nil
}

// unconfine adapts a sandbox command to run as a plain process: the swarm
// binary at its host path, and the host paths of the socket, workspace and
// publish directory where a sandbox would have mounted them.
func unconfine(sb *runtime.Sandbox, d spool.Dir, self string) {
	if len(sb.Argv) > 0 && sb.Argv[0] == runtime.SandboxSwarm {
		sb.Argv = append([]string{self}, sb.Argv[1:]...)
	}
	sb.Env[spool.SocketEnv] = d.SocketFile()
	sb.Env["SWARM_FAKE_WORKSPACE"] = d.Work()
	sb.Env["SWARM_FAKE_PUBLISH"] = d.Publish()
	sb.Env["SWARM_INBOX_DIR"] = d.Inbox()
}
