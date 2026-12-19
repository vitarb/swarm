package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/runtime"
)

// materialize builds the attempt's directory from nothing: inputs fetched,
// start tree checked out, prompt and published inputs downloaded, job.json
// written. It starts from scratch every time, so an agent that stopped
// halfway simply runs it again. It returns the unit to launch.
func (a *attempt) materialize(ctx context.Context) (runtime.Unit, error) {
	d, as := a.dir, a.asg
	// The inbox survives: what it holds was confirmed to the server.
	for _, p := range []string{d.Work(), d.Home(), d.Inputs(), d.Publish(), d.Spool(), d.Socket(), d.Job(), d.Prompt()} {
		if err := removeAll(p); err != nil {
			return runtime.Unit{}, fmt.Errorf("clearing %s: %w", p, err)
		}
	}
	if err := d.Create(); err != nil {
		return runtime.Unit{}, err
	}
	deps := a.deps()

	store, client := a.n.objects, a.n.client
	fetch := func(c model.GitHash, what string) error {
		err := api.Retry(ctx, func(ctx context.Context) error { return store.Fetch(ctx, client, c) })
		if err != nil {
			return fmt.Errorf("fetching %s (commit %s) from the server: %w", what, c, err)
		}
		return nil
	}
	if err := fetch(as.Base.Commit, "the run's base"); err != nil {
		return runtime.Unit{}, err
	}
	if tree, err := store.TreeOf(ctx, as.Base.Commit); err != nil {
		return runtime.Unit{}, err
	} else if tree != as.Base.Tree {
		return runtime.Unit{}, fmt.Errorf("the base commit %s has tree %s, not the run's %s", as.Base.Commit, tree, as.Base.Tree)
	}
	var results []model.GitHash
	for _, f := range as.From {
		if f.Commit == "" {
			return runtime.Unit{}, fmt.Errorf("input %s (attempt %s) has no result commit", f.Task, f.Attempt)
		}
		if err := fetch(f.Commit, "the result of "+string(f.Task)); err != nil {
			return runtime.Unit{}, err
		}
		results = append(results, f.Commit)
	}
	var start model.GitHash
	var demoted []demotedInput
	var demotedIDs []model.TaskID
	var err error
	if as.Task.FromConflict == "ref" && len(results) > 1 {
		var skipped []repo.ConflictError
		start, skipped, err = store.StartCommitPartial(ctx, as.Base.Commit, results...)
		for _, ce := range skipped {
			taskID := model.TaskID(ce.Commit)
			if ce.Index > 0 && ce.Index < len(as.From) {
				taskID = as.From[ce.Index].Task
			} else {
				for _, f := range as.From {
					if f.Commit == ce.Commit {
						taskID = f.Task
						break
					}
				}
			}
			demoted = append(demoted, demotedInput{Task: taskID, Paths: ce.Paths})
			demotedIDs = append(demotedIDs, taskID)
		}
	} else {
		start, err = store.StartCommit(ctx, as.Base.Commit, results...)
	}
	if err != nil {
		return runtime.Unit{}, err // a *repo.ConflictError is the task's input conflict
	}
	startTree, err := store.TreeOf(ctx, start)
	if err != nil {
		return runtime.Unit{}, err
	}
	// Noted at once: a merged start is released when the attempt is over,
	// however it ends.
	a.mu.Lock()
	a.st.Start, a.st.StartTree, a.st.Demoted, a.st.Excludes = start, startTree, demotedIDs, deps.excludes
	a.save()
	a.mu.Unlock()
	hasMergedFrom := len(as.From) > len(demoted)
	var baseTree model.GitHash
	if hasMergedFrom {
		baseTree = as.Base.Tree
	}
	opts := repo.CheckoutOptions{
		LocalGit:  as.Workspace.GitBaseline,
		Excludes:  deps.excludes,
		BaseHead:  as.Base.Head,
		BaseDirty: as.Base.Dirty,
		HasFrom:   hasMergedFrom,
		BaseTree:  baseTree,
	}
	if err := store.Checkout(ctx, start, d.Work(), opts); err != nil {
		return runtime.Unit{}, fmt.Errorf("checking out the start tree: %w", err)
	}

	var prompt []byte
	if as.Task.Prompt != "" {
		if err := a.download(ctx, as.Task.Prompt, d.Prompt()); err != nil {
			return runtime.Unit{}, fmt.Errorf("downloading the prompt: %w", err)
		}
		if prompt, err = os.ReadFile(d.Prompt()); err != nil {
			return runtime.Unit{}, err
		}
	}
	// Optional _prev salvage happens BEFORE the brief: the brief may only
	// name files that actually mounted, and a missing, corrupt or otherwise
	// unusable salvage file is skipped with a warning instead of failing the
	// retry (digest verification inside download still applies).
	asMounted := as
	salvaged := a.salvagePrev(ctx, startTree)
	if !salvaged.empty() {
		asMounted.PrevResult, asMounted.PrevPatch, asMounted.PrevPublished = salvaged.result, salvaged.patch, salvaged.published
	} else {
		asMounted.PrevAttempt = 0
		asMounted.PrevPatch = nil
		asMounted.PrevResult = nil
		asMounted.PrevPublished = nil
	}
	hasSwarmBase := as.Workspace.GitBaseline && !as.Workspace.Scratch && hasMergedFrom && startTree != as.Base.Tree
	if as.Task.Kind == model.KindAgent {
		prompt = append([]byte(briefWithOptions(asMounted, demoted, briefOptions{
			hasSwarmBase:       hasSwarmBase,
			prevPatchApplyable: salvaged.patchApplyable,
		})), prompt...)
	}
	if err := os.WriteFile(d.Prompt(), prompt, 0o600); err != nil {
		return runtime.Unit{}, err
	}
	for _, in := range as.Inputs {
		for _, f := range in.Files {
			dst, ok := inputPath(d, in.Task, f.Path)
			if !ok {
				a.log.Warn("skipping a published input with an unsafe path", "task", in.Task, "path", f.Path)
				continue
			}
			if err := a.download(ctx, f.Digest, dst); err != nil {
				return runtime.Unit{}, fmt.Errorf("downloading %s published by %s: %w", f.Path, in.Task, err)
			}
		}
	}
	for _, f := range as.Task.DiffInputs {
		dst, ok := diffInputPath(d, f.Path)
		if !ok {
			a.log.Warn("skipping a diff input with an unsafe path", "path", f.Path)
			continue
		}
		if err := a.download(ctx, f.Digest, dst); err != nil {
			return runtime.Unit{}, fmt.Errorf("downloading diff input %s: %w", f.Path, err)
		}
	}

	job, unit, err := a.prepare(ctx, deps)
	if err != nil {
		return runtime.Unit{}, err
	}
	if err := spool.WriteJSON(d.Job(), job); err != nil {
		return runtime.Unit{}, err
	}
	return unit, nil
}

// diffInputPath maps a task's DiffInputs file under inputs/_diff/.
// "_diff" starts with '_' so it can never collide with a valid model.TaskID.
func diffInputPath(d spool.Dir, p string) (string, bool) {
	if !model.ValidRelPath(p) {
		return "", false
	}
	return filepath.Join(d.Inputs(), "_diff", filepath.FromSlash(p)), true
}

// prevInputPath maps a prior attempt's partial output under inputs/_prev/.
// "_prev" starts with '_' so it can never collide with a valid model.TaskID.
func prevInputPath(d spool.Dir, p string) (string, bool) {
	if !model.ValidRelPath(p) {
		return "", false
	}
	return filepath.Join(d.Inputs(), "_prev", filepath.FromSlash(p)), true
}

// prevPublishedDir is the subtree under inputs/_prev/ where the prior
// attempt's published files mount, disjoint from the captured outputs
// (/inputs/_prev/diff.patch and /inputs/_prev/result.md) so a published path
// named diff.patch or result.md can never collide with them.
const prevPublishedDir = "published"

// salvagedPrev is the subset of a prior attempt's outputs that actually
// mounted under inputs/_prev/.
type salvagedPrev struct {
	result         *model.File
	patch          *model.File
	patchApplyable bool // true only when _prev/diff.patch is strictly relative to this attempt's startTree
	published      []model.File
}

func (s salvagedPrev) empty() bool { return s.result == nil && s.patch == nil && len(s.published) == 0 }

// salvagePrev downloads the prior attempt's partial outputs best-effort: the
// captured patch and answer keep their fixed names, published files go under
// _prev/published/, and any file that fails to download or verify is skipped
// with a warning instead of failing the retry. For downstream tasks with From
// inputs, diff.patch is regenerated strictly relative to startTree when the
// prior attempt started from the exact same tree (preventing double-application
// of inherited upstream edits); otherwise base-relative PrevPatch is mounted
// for inspection only.
func (a *attempt) salvagePrev(ctx context.Context, startTree model.GitHash) salvagedPrev {
	var out salvagedPrev
	as := a.asg
	if as.PrevAttempt <= 0 {
		return out
	}
	// One shared total deadline across all optional salvage files so a flaky
	// server with many published artifacts can never delay launch by N*timeout.
	sctx, cancel := context.WithTimeout(ctx, prevSalvageTimeout)
	defer cancel()
	d := a.dir
	if as.PrevResult != nil && sctx.Err() == nil {
		if dst, ok := prevInputPath(d, resultFile); ok && a.downloadPrev(sctx, as.PrevResult.Digest, dst, resultFile) {
			out.result = as.PrevResult
		}
	}
	if sctx.Err() == nil {
		if dst, ok := prevInputPath(d, diffFile); ok {
			out.patch, out.patchApplyable = a.salvagePrevPatch(sctx, startTree, dst)
		}
	}
	for _, f := range as.PrevPublished {
		if sctx.Err() != nil {
			a.log.Warn("stopping optional previous-attempt salvage: total budget exhausted")
			break
		}
		// Validate the RAW published path BEFORE joining it under the reserved
		// published subtree: joining first would normalize away an escape (e.g.
		// "published/../x" -> "x") and silently mount the file outside
		// _prev/published/, undermining the reserved subtree.
		if !model.ValidRelPath(f.Path) {
			a.log.Warn("skipping a previous attempt's published input with an unsafe path", "path", f.Path)
			continue
		}
		dst, ok := prevInputPath(d, path.Join(prevPublishedDir, f.Path))
		if !ok {
			a.log.Warn("skipping a previous attempt's published input with an unsafe path", "path", f.Path)
			continue
		}
		if a.downloadPrev(sctx, f.Digest, dst, f.Path) {
			out.published = append(out.published, f)
		}
	}
	return out
}

func (a *attempt) salvagePrevPatch(ctx context.Context, startTree model.GitHash, dst string) (*model.File, bool) {
	as := a.asg
	// Without From inputs, startTree equals run.Base.Tree, so base-relative
	// PrevPatch is already exact and directly apply-able.
	if len(as.From) == 0 {
		if as.PrevPatch != nil && a.downloadPrev(ctx, as.PrevPatch.Digest, dst, diffFile) {
			return as.PrevPatch, true
		}
		return nil, false
	}
	// With From inputs, only generate and recommend `git apply` when the prior
	// attempt started from the exact same materialized startTree.
	if as.PrevCommit != "" && as.PrevStartTree != "" && startTree != "" && as.PrevStartTree == startTree && a.n.objects != nil {
		f, suppressed, ok := a.writeStartRelativePrevPatch(ctx, startTree, as.PrevCommit, dst)
		if suppressed {
			return nil, false
		}
		if ok {
			return f, true
		}
	}
	// Different start tree or unavailable prior commit: mount the base-relative
	// patch for inspection only (never recommend `git apply`).
	if as.PrevPatch != nil && a.downloadPrev(ctx, as.PrevPatch.Digest, dst, diffFile) {
		return as.PrevPatch, false
	}
	return nil, false
}

func (a *attempt) writeStartRelativePrevPatch(ctx context.Context, startTree, prevCommit model.GitHash, dst string) (f *model.File, suppressed bool, ok bool) {
	store := a.n.objects
	if err := api.Retry(ctx, func(ctx context.Context) error { return store.Fetch(ctx, a.n.client, prevCommit) }); err != nil {
		a.log.Warn("skipping start-relative previous-attempt diff: could not fetch prior commit", "commit", prevCommit, "err", err)
		return nil, false, false
	}
	prevTree, err := store.TreeOf(ctx, prevCommit)
	if err != nil {
		a.log.Warn("skipping start-relative previous-attempt diff: could not resolve prior tree", "commit", prevCommit, "err", err)
		return nil, false, false
	}
	if prevTree == startTree {
		// Prior attempt made zero edits relative to startTree: suppress empty patch.
		return nil, true, false
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		a.log.Warn("skipping start-relative previous-attempt diff: mkdir failed", "err", err)
		return nil, false, false
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".prevpatch-*")
	if err != nil {
		a.log.Warn("skipping start-relative previous-attempt diff: temp file failed", "err", err)
		return nil, false, false
	}
	defer os.Remove(tmp.Name())
	dig, n, err := store.WritePatch(ctx, startTree, prevTree, tmp)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		a.log.Warn("skipping start-relative previous-attempt diff: diff failed", "err", err)
		return nil, false, false
	}
	if n == 0 {
		return nil, true, false
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		a.log.Warn("skipping start-relative previous-attempt diff: rename failed", "err", err)
		return nil, false, false
	}
	return &model.File{Path: diffFile, Digest: dig, Size: n}, false, true
}

// prevSalvageTimeout bounds total optional _prev salvage time per retry: a
// server that persistently fails optional artifacts (e.g. 503 across many
// published files) must never stall retry materialization indefinitely.
// A variable so fast tests can shrink it.
var prevSalvageTimeout = 10 * time.Second

// downloadPrev downloads one optional salvage artifact within the shared
// salvage context: strict digest verification stays, and any failure skips
// only that file with a warning.
func (a *attempt) downloadPrev(ctx context.Context, sha model.Digest, dst, what string) bool {
	if err := a.download(ctx, sha, dst); err != nil {
		a.log.Warn("skipping an optional previous-attempt output "+what, "err", err)
		return false
	}
	return true
}

// inputPath is where a published file of task appears under inputs/.
func inputPath(d spool.Dir, task model.TaskID, p string) (string, bool) {
	clean := path.Clean(p)
	if !model.ValidName(string(task)) || p == "" || path.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return filepath.Join(d.Inputs(), string(task), filepath.FromSlash(clean)), true
}

// download writes an artifact to dst, checking its digest.
func (a *attempt) download(ctx context.Context, sha model.Digest, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	return api.Retry(ctx, func(ctx context.Context) error {
		body, err := a.n.client.GetArtifact(ctx, sha)
		if err != nil {
			return err
		}
		defer body.Close()
		tmp, err := os.CreateTemp(filepath.Dir(dst), ".download-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		h := sha256.New()
		_, err = io.Copy(io.MultiWriter(tmp, h), body)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		if got := model.Digest(hex.EncodeToString(h.Sum(nil))); got != sha {
			return fmt.Errorf("artifact %s arrived with digest %s", sha, got)
		}
		return os.Rename(tmp.Name(), dst)
	})
}

// deps are what the workspace's dependency mode adds to the job.
type deps struct {
	binds    []runtime.Bind
	excludes []string
	env      map[string]string
	setup    string // run before the worker, in its sandbox
}

func (a *attempt) deps() deps {
	ws := a.asg.Workspace
	var d deps
	switch ws.Deps {
	case model.DepsBind:
		if ws.Origin == nil || ws.Origin.Node != a.n.id {
			a.log.Warn("deps = bind, but this node does not hold the origin checkout; running without dependency directories")
			return d
		}
		for _, name := range ws.BindDirs {
			d.excludes = append(d.excludes, name)
			src := filepath.Join(ws.Origin.Path, name)
			if !exists(src) {
				continue
			}
			d.binds = append(d.binds, runtime.Bind{Source: src, Target: path.Join(runtime.SandboxWorkspace, name)})
			if name == ".venv" {
				d.env = map[string]string{"VIRTUAL_ENV": path.Join(runtime.SandboxWorkspace, ".venv")}
			}
		}
	case model.DepsSetup:
		if ws.Setup != nil {
			d.setup = ws.Setup.Command
		}
	}
	return d
}
