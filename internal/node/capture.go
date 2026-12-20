package node

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/runtime"
)

// capture turns an ended unit into its finished record: logs shipped to the
// end, the outcome classified, the workspace captured as a result commit and
// patch, the answer, published files and check evidence uploaded. It is
// safe to run again after an agent restart. ok is false when ctx ended.
func (a *attempt) capture(ctx context.Context) (f model.AttemptFinished, ok bool) {
	a.setStage(api.StageCapturing)
	// A pull still merging finishes first; later ones see the stage and
	// refuse, so the workspace holds still from here on.
	a.pullMu.Lock()
	a.pullMu.Unlock()
	d, t := a.dir, a.asg.Task

	if err := finishLogs(ctx, a.ship.ship); err != nil {
		if ctx.Err() != nil {
			return f, false
		}
		a.log.Warn("the logs could not all be shipped", "err", err)
	}

	var res spool.Result
	hasRes := spool.ReadJSON(d.Result(), &res) == nil
	var prog spool.Progress
	hasProg := !hasRes && spool.ReadJSON(d.Progress(), &prog) == nil
	var fin spool.Final
	spool.ReadJSON(d.Final(), &fin)
	effTimeout := t.Resources.TimeoutSeconds
	var job spool.Job
	if spool.ReadJSON(d.Job(), &job) == nil && job.Resources.TimeoutSeconds > 0 {
		effTimeout = job.Resources.TimeoutSeconds
	}
	exit := runtime.Exit{
		ServiceResult: fin.ServiceResult, ExitCode: fin.ExitCode, ExitStatus: fin.ExitStatus,
		StopRequested: exists(d.StopMarker()), OOMKilled: fin.OOM || res.OOM,
		TimeoutSeconds: effTimeout, MemoryMiB: t.Resources.MemoryMiB,
	}
	if hasRes && res.Outcome != "" {
		exit.Result = &runtime.Verdict{Outcome: res.Outcome, Error: res.Error}
	}
	f.Outcome, f.Error = runtime.Classify(exit)
	f.Exit, f.Usage, f.Metrics = res.Exit, res.Usage, a.metrics(res, hasRes, prog, hasProg, fin)
	if hasProg && usagePresent(prog.Usage) {
		f.Usage = prog.Usage
		f.Usage.Partial = true
	}

	retry := func(fn func(context.Context) error) error { return api.Retry(ctx, fn) }
	switch t.Kind {
	case model.KindAgent:
		if !t.ReadOnly {
			// Always, whatever the outcome: a task built on this one needs the
			// commit, and a failed attempt's work is still worth reading.
			p, err := a.capturePatch(ctx, retry)
			if ctx.Err() != nil {
				return f, false
			}
			if err != nil {
				f.Outcome, f.Error = model.OutcomeFailed, &model.Failure{Code: model.FailInfra, Infra: true,
					Message: "capturing the workspace: " + err.Error()}
			} else {
				f.Patch = &p
			}
		}
		a.mu.Lock()
		for _, p := range a.st.Pulled {
			f.Pulled = append(f.Pulled, p.Pull)
		}
		a.mu.Unlock()
	case model.KindCheck:
		f.Check = &model.CheckResult{Name: t.Check, Exit: -1}
		if res.Exit != nil {
			f.Check.Exit = *res.Exit
		}
		if sha, err := a.uploadTail(retry, d.Log(api.LogOutput), maxCheckLog); err == nil {
			f.Check.Log = sha
		} else if ctx.Err() != nil {
			return f, false
		} else if !os.IsNotExist(err) {
			a.log.Warn("uploading the check's output", "err", err)
		}
	}

	if hasRes && res.Answer || exists(d.Answer()) {
		sha, err := a.uploadFile(retry, d.Answer())
		switch {
		case err == nil:
			f.Result = sha
		case ctx.Err() != nil:
			return f, false
		case !os.IsNotExist(err):
			a.log.Warn("uploading the answer", "err", err)
		}
	}
	f.Published = a.uploadPublished(retry)
	if ctx.Err() != nil {
		return f, false
	}
	return f, true
}

func usagePresent(u model.Usage) bool {
	return u.InputTokens != nil || u.OutputTokens != nil || u.CacheReadTokens != nil || u.CacheWriteTokens != nil || u.ReasoningTokens != nil
}

func (a *attempt) metrics(res spool.Result, hasRes bool, prog spool.Progress, hasProg bool, fin spool.Final) model.Metrics {
	m := res.Metrics
	if hasProg {
		m.Turns, m.ToolCalls, m.ToolErrors = prog.Turns, prog.ToolCalls, prog.ToolErrors
		if m.Turns > 0 || m.ToolCalls > 0 || m.ToolErrors > 0 || usagePresent(prog.Usage) {
			m.Partial = true
		}
	}
	if m.DurationMS == 0 {
		a.mu.Lock()
		launched := a.st.Launched
		a.mu.Unlock()
		switch {
		case hasRes && !res.Started.IsZero() && res.Finished.After(res.Started):
			m.DurationMS = res.Finished.Sub(res.Started).Milliseconds()
		case !launched.IsZero():
			m.DurationMS = time.Since(launched).Milliseconds()
		}
	}
	if m.CPUSeconds == 0 {
		m.CPUSeconds = fin.CPUSeconds
	}
	// Values recovered from progress telemetry mark the metrics partial,
	// like recovered usage; supervisor results and cgroup figures stay
	// complete.
	if m.CPUSeconds == 0 && hasProg && prog.CPUSeconds > 0 {
		m.CPUSeconds = prog.CPUSeconds
		m.Partial = true
	}
	if m.PeakMemoryMiB == 0 {
		m.PeakMemoryMiB = fin.PeakMemoryMiB
	}
	if m.PeakMemoryMiB == 0 && hasProg && prog.PeakMemoryMiB > 0 {
		m.PeakMemoryMiB = prog.PeakMemoryMiB
		m.Partial = true
	}
	return m
}

// capturePatch snapshots the workspace into a result commit, uploads the
// patch and pushes the commit.
func (a *attempt) capturePatch(ctx context.Context, retry func(func(context.Context) error) error) (model.Patch, error) {
	a.mu.Lock()
	ws := repo.Workspace{Dir: a.dir.Work(), Start: a.st.Start, Excludes: a.st.Excludes, Pulled: a.st.pulledCommits()}
	a.mu.Unlock()
	file, err := os.CreateTemp(string(a.dir), ".patch-*")
	if err != nil {
		return model.Patch{}, err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	p, skipped, err := a.n.objects.Result(ctx, ws, a.asg.Base.Commit, file)
	if err != nil {
		return model.Patch{}, err
	}
	if len(skipped) > 0 {
		a.log.Info("left out of the result", "paths", skipped)
	}
	var sha model.Digest
	err = retry(func(ctx context.Context) error {
		f, err := os.Open(file.Name())
		if err != nil {
			return err
		}
		defer f.Close()
		sha, err = a.n.client.Upload(ctx, f)
		return err
	})
	if err != nil {
		return model.Patch{}, fmt.Errorf("uploading the patch: %w", err)
	}
	if sha != p.Digest {
		return model.Patch{}, fmt.Errorf("the patch uploaded as %s, not %s", sha, p.Digest)
	}
	if err := retry(func(ctx context.Context) error { return a.n.objects.Push(ctx, a.n.client, p.Commit) }); err != nil {
		return model.Patch{}, fmt.Errorf("pushing the result commit: %w", err)
	}
	return p, nil
}

func (a *attempt) uploadFile(retry func(func(context.Context) error) error, path string) (model.Digest, error) {
	if _, err := os.Stat(path); err != nil {
		return "", err
	}
	var sha model.Digest
	err := retry(func(ctx context.Context) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		sha, err = a.n.client.Upload(ctx, f)
		return err
	})
	return sha, err
}

// uploadTail uploads the last limit bytes of a file.
func (a *attempt) uploadTail(retry func(func(context.Context) error) error, path string, limit int64) (model.Digest, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	start := max(0, info.Size()-limit)
	var sha model.Digest
	err = retry(func(ctx context.Context) error {
		r := io.NewSectionReader(f, start, info.Size()-start)
		var err error
		sha, err = a.n.client.Upload(ctx, r)
		return err
	})
	return sha, err
}

// uploadPublished uploads the regular files under publish/, within the
// count and size bounds, and lists them.
func (a *attempt) uploadPublished(retry func(func(context.Context) error) error) []model.File {
	root := a.dir.Publish()
	var out []model.File
	var total int64
	filepath.WalkDir(root, func(p string, de fs.DirEntry, err error) error {
		if err != nil || !de.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		info, err := de.Info()
		switch {
		case err != nil:
			return nil
		case len(out) >= maxPublishFiles:
			a.log.Warn("publish: too many files; leaving out the rest", "limit", maxPublishFiles, "path", rel)
			return fs.SkipAll
		case info.Size() > maxPublishFile || total+info.Size() > maxPublishTotal:
			a.log.Warn("publish: file too large; left out", "path", rel, "bytes", info.Size())
			return nil
		}
		sha, err := a.uploadFile(retry, p)
		if err != nil {
			a.log.Warn("publish: upload failed", "path", rel, "err", err)
			return nil
		}
		total += info.Size()
		out = append(out, model.File{Path: filepath.ToSlash(rel), Digest: sha, Size: info.Size()})
		return nil
	})
	return out
}
