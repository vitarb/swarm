package client

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
)

// lastSnapshot is a file in the snapshot store naming its newest snapshot,
// the parent of the next one, so each snapshot is a small increment.
const lastSnapshot = "swarm-last-snapshot"

// snapshotStore opens the repository's bare object store under the cache:
// <name>-<8 hex of the root path>.git, so two checkouts with one name do not
// share it.
func (s *Session) snapshotStore(ctx context.Context) (*repo.Store, error) {
	s.mu.Lock()
	st := s.store
	s.mu.Unlock()
	if st != nil {
		return st, nil
	}
	if s.root == "" {
		return nil, s.hints.noRepo()
	}
	if s.cache == "" {
		return nil, errors.New("no cache directory for snapshots: set HOME or XDG_CACHE_HOME")
	}
	sum := sha256.Sum256([]byte(s.root))
	dir := filepath.Join(s.cache, filepath.Base(s.root)+"-"+hex.EncodeToString(sum[:4])+".git")
	st, err := repo.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.store = st
	s.mu.Unlock()
	return st, nil
}

// openScratchStore opens the shared bare store used to create deterministic
// empty-tree commits for repo-less scratch runs (workspace: "none").
func (s *Session) openScratchStore(ctx context.Context) (*repo.Store, error) {
	s.mu.Lock()
	st := s.scratchStore
	s.mu.Unlock()
	if st != nil {
		return st, nil
	}
	if s.cache == "" {
		return nil, errors.New("no cache directory for snapshots: set HOME or XDG_CACHE_HOME")
	}
	dir := filepath.Join(s.cache, "_empty.git")
	st, err := repo.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.scratchStore = st
	s.mu.Unlock()
	return st, nil
}

// snapshotScratch produces a deterministic commit of git's empty tree.
func (s *Session) snapshotScratch(ctx context.Context) (*repo.Store, model.Base, error) {
	st, err := s.openScratchStore(ctx)
	if err != nil {
		return nil, model.Base{}, err
	}
	snap, err := st.EmptySnapshot(ctx)
	if err != nil {
		return nil, model.Base{}, fmt.Errorf("creating scratch snapshot: %w", err)
	}
	return st, model.Base{Tree: snap.Tree, Commit: snap.Commit}, nil
}

// snapshot commits the working tree as it is now, holding the canonical
// per-worktree checkout lock so concurrent apply/snapshot processes sharing a
// checkout (even with distinct XDG_CACHE_HOME) never race on disk.
func (s *Session) snapshot(ctx context.Context) (*repo.Store, model.Base, error) {
	st, err := s.snapshotStore(ctx)
	if err != nil {
		return nil, model.Base{}, err
	}
	var base model.Base
	err = s.withCheckoutLock(ctx, func() error {
		marker := filepath.Join(st.Dir(), lastSnapshot)
		var parents []model.GitHash
		if data, err := os.ReadFile(marker); err == nil {
			prev := model.GitHash(strings.TrimSpace(string(data)))
			// A store that lost the commit (gc, a copied cache) starts a new chain.
			if have, err := st.Has(ctx, prev); err == nil && len(have) == 1 {
				parents = append(parents, prev)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		snap, err := st.SnapshotCheckout(ctx, s.root, nil, parents...)
		if err != nil {
			return fmt.Errorf("snapshotting %s: %w", s.root, err)
		}
		head, headTree := headOf(ctx, s.root)
		base = model.Base{Tree: snap.Tree, Commit: snap.Commit, Head: head, Dirty: snap.Tree != headTree}
		// An unchanged tree keeps the previous commit, so spawns on one tree
		// share one base commit and the chain grows only with real changes.
		if len(parents) == 1 {
			if prevTree, err := st.TreeOf(ctx, parents[0]); err == nil && prevTree == snap.Tree {
				st.Release(ctx, snap.Commit)
				base.Commit = parents[0]
				return nil
			}
		}
		return writeAtomic(marker, []byte(string(snap.Commit)+"\n"))
	})
	if err != nil {
		return nil, model.Base{}, err
	}
	return st, base, nil
}

type runSelectOpts struct {
	WorkerTasks         []BatchTaskSpec
	Goal                string
	DefaultGoal         string
	NewRun              bool
	Run                 string
	MaxTasks            int
	MaxParallel         *int
	Workspace           string   // "" or "none"
	Lease               string   // optional pre-acquired lease ID to bind before declaring tasks
	ExternalFrom        []string // external from dependencies
	ExternalRef         []string // external ref dependencies
	ExternalOptionalRef []string // external optional_ref dependencies
	NeedSnapshot        bool     // true if at least one declared task has len(From) == 0
	ReadOnly            func(map[string]model.RoleSpec) bool
}

type runSelection struct {
	view       *api.RunView
	taskBase   *model.Base
	store      *repo.Store
	autoAttach bool
}

// selectOrCreateRun resolves which run a Spawn or SpawnBatch targets, creating
// a new run only on explicit new_run or when no open compatible run exists.
// Whenever a non-scratch task without from starts from a checkout whose tree
// differs from the returned run's Base.Tree, taskBase is returned (with its
// commit already pushed to the server).
func (s *Session) selectOrCreateRun(ctx context.Context, views []*api.RunView, opts runSelectOpts) (runSelection, error) {
	target, err := s.resolveRunTarget(ctx, views, opts, nil)
	if err != nil {
		return runSelection{}, err
	}
	if _, err := s.workerForTasks(ctx, target, opts.WorkerTasks, false); err != nil {
		return runSelection{}, err
	}
	if v := target.view; v != nil {
		if err := s.checkBindCheckout(v, opts.ReadOnly(v.Run.Spec.Roles)); err != nil {
			return runSelection{}, err
		}
		if opts.Lease != "" {
			if _, err := s.api.BindLease(ctx, opts.Lease, v.Run.ID); err != nil {
				return runSelection{}, s.serverErr(err)
			}
		}
		selection, err := s.attachCheckpointBase(ctx, v, s.attempt == nil && opts.NeedSnapshot)
		selection.autoAttach = target.autoAttach
		return selection, err
	}
	spec := target.spec

	var st *repo.Store
	var base model.Base
	if spec.Workspace.Scratch {
		st, base, err = s.snapshotScratch(ctx)
	} else {
		st, base, err = s.snapshot(ctx)
	}
	if err != nil {
		return runSelection{}, err
	}
	spec.Goal = opts.Goal
	if spec.Goal == "" {
		spec.Goal = opts.DefaultGoal
	}
	if err := st.Push(ctx, s.api, base.Commit); err != nil {
		return runSelection{}, fmt.Errorf("uploading the snapshot: %w", s.serverErr(err))
	}
	var key string
	if opts.NewRun {
		var rnd [8]byte
		_, _ = rand.Read(rnd[:])
		key = fmt.Sprintf("new/%s/%d/%s", s.id, s.now().UnixNano(), hex.EncodeToString(rnd[:]))
	} else {
		key = runCoalesceKey(spec)
	}
	cid, err := s.ensureClientID()
	if err != nil {
		return runSelection{}, err
	}
	primaryID := s.defaultMemberID()
	resp, err := s.api.CreateRun(ctx, api.CreateRunRequest{
		Spec: spec,
		Base: base,
		Key:  key,
		Primary: &model.MemberJoined{
			ID:       primaryID,
			ClientID: cid,
			Status:   model.MemberActive,
			Checkout: s.checkoutID,
		},
	})
	if err != nil {
		return runSelection{}, s.serverErr(err)
	}
	v, err := s.api.Run(ctx, resp.Run, 0, 0)
	if err != nil {
		return runSelection{}, s.serverErr(err)
	}
	if opts.Lease != "" {
		if _, err := s.api.BindLease(ctx, opts.Lease, v.Run.ID); err != nil {
			return runSelection{}, s.serverErr(err)
		}
	}
	s.setView(v)
	if m := v.Run.Members[primaryID]; m != nil && m.Left == nil && m.ClientID == cid {
		_ = s.updateSessionCursors(func(c *cursors) {
			c.setMember(v.Run.ID, MemberBinding{ID: m.ID, ClientID: cid, Status: m.Status})
			c.seePeerSeq(v.Run.ID, m.ID, m.Rev)
		})
	}

	// Always compare against the returned run's Base.Tree: if two concurrent
	// first spawns raced with different checkouts and coalesced on key, the
	// later tree attaches as TaskSpec.Base (already pushed above).
	var taskBase *model.Base
	if !v.Run.Spec.Workspace.Scratch && opts.NeedSnapshot && base.Tree != v.Run.Base.Tree {
		b := base
		taskBase = &b
	}
	return runSelection{view: v, taskBase: taskBase, store: st}, nil
}

// checkBindCheckout enforces the cross-worktree deps=bind policy: read-only
// discovery/planning is allowed from sibling worktrees, while writable
// execution must run from the origin checkout (or switch deps to none/setup).
func (s *Session) checkBindCheckout(target *api.RunView, allReadOnly bool) error {
	if s.attempt != nil || allReadOnly || target == nil {
		return nil
	}
	ws := target.Run.Spec.Workspace
	if ws.Scratch || ws.Deps != model.DepsBind || ws.Origin == nil {
		return nil
	}
	sameNode := ws.Origin.Node == s.node
	samePath := realPath(ws.Origin.Path) == realPath(s.root)
	if sameNode && samePath {
		return nil
	}
	return fmt.Errorf("run %s uses workspace deps=bind anchored to %s:%s; cross-worktree writable execution from %s:%s is refused (use read_only tasks, run from the origin checkout, or switch [workspace] deps to \"setup\" or \"none\")",
		target.Run.ID, ws.Origin.Node, ws.Origin.Path, s.node, s.root)
}

// attachCheckpointBase snapshots the checkout when targeting an existing
// non-scratch run for tasks without from, pushing and returning TaskSpec.Base
// if the working tree has moved past run.Base.Tree.
func (s *Session) attachCheckpointBase(ctx context.Context, v *api.RunView, needSnapshot bool) (runSelection, error) {
	if v.Run.Spec.Workspace.Scratch || !needSnapshot {
		return runSelection{view: v}, nil
	}
	st, snapBase, err := s.snapshot(ctx)
	if err != nil {
		return runSelection{}, err
	}
	var taskBase *model.Base
	if snapBase.Tree != v.Run.Base.Tree {
		if err := st.Push(ctx, s.api, snapBase.Commit); err != nil {
			return runSelection{}, fmt.Errorf("uploading the snapshot: %w", s.serverErr(err))
		}
		b := snapBase
		taskBase = &b
	}
	return runSelection{view: v, taskBase: taskBase, store: st}, nil
}

// findRun finds id among views, or probes the server allowing runs owned by
// this session, matching this repository's RepoKey, explicitly joined, or
// where this instance holds a membership binding.
func (s *Session) findRun(ctx context.Context, views []*api.RunView, id model.RunID) (*api.RunView, error) {
	for _, v := range views {
		if v.Run.ID == id {
			return v, nil
		}
	}
	cli := s.api
	if s.attempt == nil {
		cur := s.loadSessionCursors()
		if b, ok := cur.RunMembers[id]; ok && b.ID != "" {
			cli = s.api.WithMember(b.ID, b.ClientID)
		}
	}
	v, err := cli.Run(ctx, id, 0, 0)
	if err != nil {
		var ae *api.Error
		if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
			return nil, fmt.Errorf("no run %q", id)
		}
		return nil, s.serverErr(err)
	}
	cur := s.loadSessionCursors()
	_, hasMember := cur.RunMembers[id]
	sameRepo := s.repoKey != "" && v.Run.Spec.RepoKey == s.repoKey
	if v.Run.Spec.Session != s.id && cur.JoinedRun != id && !hasMember && !sameRepo {
		return nil, fmt.Errorf("run %s belongs to session %q, not %q; join it with %s or pass session %q",
			id, v.Run.Spec.Session, s.id, s.hints.join(string(id)), v.Run.Spec.Session)
	}
	s.setView(v)
	return v, nil
}

// findRunReadOnly resolves id among views, probing the server for runs the
// session does not own. It is for read-only Lead calls that name a run
// explicitly (status --run, inspect --run, follow): any run this operator's
// token can read is readable, matching `swarm top --run`. The view is not
// cached and no cursor or membership is touched, so a read never changes what
// the session shows or belongs to. Mutating commands must keep using findRun,
// which refuses cross-session runs unless joined. An attempt has no cross-run
// reads at all: only its own run resolves; anything else is refused.
// errNoSuchRun marks a run the server reports as not existing, so read-only
// lookups can tell a genuinely missing run (report it as an unknown agent) from
// an authorization or transport failure (which must be preserved).
var errNoSuchRun = errors.New("no such run")

func (s *Session) findRunReadOnly(ctx context.Context, views []*api.RunView, id model.RunID) (*api.RunView, error) {
	for _, v := range views {
		if v.Run.ID == id {
			return v, nil
		}
	}
	if s.attempt != nil && id != s.attempt.run {
		return nil, fmt.Errorf("run %s is not this agent's run %s; an agent reads only its own run", id, s.attempt.run)
	}
	cli := s.api
	if s.attempt == nil {
		cur := s.loadSessionCursors()
		if b, ok := cur.RunMembers[id]; ok && b.ID != "" {
			cli = s.api.WithMember(b.ID, b.ClientID)
		}
	}
	v, err := cli.Run(ctx, id, 0, 0)
	if err != nil {
		var ae *api.Error
		// Only the server's OWN authoritative 404 means the run is gone; an
		// intermediary's non-authoritative 404 (a proxy page, a misrouted
		// request) stays a transport error the caller must not turn into
		// "no such run".
		if errors.As(err, &ae) && ae.Code == api.CodeNotFound && ae.Authoritative {
			return nil, fmt.Errorf("%w: no run %q", errNoSuchRun, id)
		}
		return nil, s.serverErr(err)
	}
	return v, nil
}

type runTarget struct {
	view       *api.RunView
	autoAttach bool
	spec       model.RunSpec // desired spec when creating a run
}

// resolveRunTarget is shared by preview and execution. It only reads the
// server and session state, leaving snapshots and membership to execution.
func (s *Session) resolveRunTarget(ctx context.Context, views []*api.RunView, opts runSelectOpts, cfg *config.Config) (runTarget, error) {
	if opts.Workspace != "" && opts.Workspace != "none" {
		return runTarget{}, fmt.Errorf("workspace %q must be empty or \"none\"", opts.Workspace)
	}
	if opts.MaxTasks < 0 {
		return runTarget{}, fmt.Errorf("max_tasks must not be negative (got %d)", opts.MaxTasks)
	}
	if opts.MaxParallel != nil && *opts.MaxParallel <= 0 {
		return runTarget{}, fmt.Errorf("max_parallel must be >= 1 (got %d)", *opts.MaxParallel)
	}
	deps := slices.Concat(opts.ExternalFrom, opts.ExternalRef, opts.ExternalOptionalRef)
	reqDepCount := len(opts.ExternalFrom) + len(opts.ExternalRef)
	if s.attempt != nil {
		if opts.NewRun || opts.Run != "" || opts.Goal != "" || opts.MaxTasks > 0 || opts.MaxParallel != nil || opts.Workspace != "" {
			return runTarget{}, errors.New("an agent cannot select or create a different run")
		}
		v := views[0]
		for i, d := range deps {
			t := v.Run.Tasks[model.TaskID(d)]
			if t == nil {
				return runTarget{}, unknownf("no agent %q in this run", d)
			}
			if i < reqDepCount {
				if err := s.checkDependency(v.Run, nil, t, i < len(opts.ExternalFrom)); err != nil {
					return runTarget{}, err
				}
			}
		}
		return runTarget{view: v}, nil
	}

	if opts.NewRun && opts.Run != "" {
		return runTarget{}, errors.New("new_run and run cannot both be set")
	}
	if opts.NewRun && len(deps) > 0 {
		return runTarget{}, errors.New("new_run cannot be combined with from/ref dependencies in an existing run")
	}
	if (opts.Run != "" || len(deps) > 0) && (opts.Goal != "" || opts.MaxTasks > 0 || opts.MaxParallel != nil) {
		return runTarget{}, errors.New("goal, max_tasks, and max_parallel can only be set when starting a new run")
	}

	var target runTarget
	var err error
	switch {
	case opts.Run != "":
		target.view, err = s.findRun(ctx, views, model.RunID(opts.Run))
	case len(deps) > 0:
		target, err = s.resolveDependencyTarget(ctx, views, deps, opts.Workspace)
	case !opts.NewRun:
		if joined := s.loadSessionCursors().JoinedRun; joined != "" {
			// Independent scratch requests ignore a repository pin.
			target.view, err = s.joinedTarget(ctx, views, joined, opts)
		}
	}
	if err != nil {
		return runTarget{}, err
	}
	if v := target.view; v != nil {
		if v.Run.Status != model.StatusOpen {
			return runTarget{}, fmt.Errorf("run %s is closed; omit run or pass new_run to start a new run", v.Run.ID)
		}
		if opts.Workspace == "none" && !v.Run.Spec.Workspace.Scratch {
			return runTarget{}, fmt.Errorf("run %s is a repository run, not a scratch run", v.Run.ID)
		}
		for i, d := range deps {
			f, err := s.locateErr([]*api.RunView{v}, d, s.visible)
			if err != nil {
				if other, otherErr := s.locateErr(views, d, s.visible); otherErr == nil {
					return runTarget{}, fmt.Errorf("dependency %s and target run %s belong to different runs (%s and %s)", d, v.Run.ID, other.view.Run.ID, v.Run.ID)
				}
				if run, _, qualified := strings.Cut(d, "/"); qualified && run != string(v.Run.ID) {
					return runTarget{}, fmt.Errorf("dependency %s targets run %s, not %s; dependencies must be in the same run", d, run, v.Run.ID)
				}
				return runTarget{}, err
			}
			if i < reqDepCount {
				if err := s.checkDependency(v.Run, nil, f.task, i < len(opts.ExternalFrom)); err != nil {
					return runTarget{}, err
				}
			}
		}
		return target, nil
	}

	if cfg == nil {
		cfg, err = s.effectiveConfig()
		if err != nil {
			return runTarget{}, err
		}
	}
	if opts.Workspace == "none" {
		target.spec = cfg.ScratchSpec()
	} else {
		if s.root == "" {
			return runTarget{}, s.hints.noRepo()
		}
		target.spec, _ = cfg.CheckoutSpec(model.Origin{Node: s.node, Path: s.root})
		target.spec.Repo = filepath.Base(s.root)
		target.spec.RepoKey = s.repoKey
	}
	target.spec.Session = s.id
	if opts.MaxTasks > 0 {
		target.spec.Policy.MaxTasks = opts.MaxTasks
	}
	if opts.MaxParallel != nil {
		target.spec.Policy.MaxParallel = *opts.MaxParallel
	}
	if opts.NewRun {
		return target, nil
	}
	target.view, target.autoAttach, err = s.findImplicitRun(ctx, views, target.spec, opts)
	return target, err
}

func (s *Session) joinedTarget(ctx context.Context, views []*api.RunView, id model.RunID, opts runSelectOpts) (*api.RunView, error) {
	var v *api.RunView
	for _, candidate := range views {
		if candidate.Run.ID == id {
			v = candidate
			break
		}
	}
	if opts.Workspace == "none" && (v == nil || !v.Run.Spec.Workspace.Scratch) {
		return nil, nil
	}
	if v == nil {
		var err error
		v, err = s.api.Run(ctx, id, 0, 0)
		if err != nil {
			var ae *api.Error
			if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
				return nil, fmt.Errorf("joined run %s no longer exists; call %s to leave it", id, s.hints.leave())
			}
			return nil, s.serverErr(err)
		}
	}
	if opts.Goal != "" || opts.MaxTasks > 0 || opts.MaxParallel != nil {
		return nil, fmt.Errorf("joined to run %s; omit goal/max_tasks/max_parallel to add a new track to %s, or pass new_run: true only if you deliberately want a separate run", id, id)
	}
	if v.Run.Status != model.StatusOpen {
		return nil, fmt.Errorf("joined run %s is closed; call %s to leave it or join another run", id, s.hints.leave())
	}
	return v, nil
}

func (s *Session) resolveDependencyTarget(ctx context.Context, views []*api.RunView, deps []string, workspace string) (runTarget, error) {
	// A qualifier names the run directly, even for a peer's unjoined run.
	for _, d := range deps {
		if id, _, ok := strings.Cut(d, "/"); ok {
			v, err := s.findRun(ctx, views, model.RunID(id))
			return runTarget{view: v}, err
		}
	}
	// A known dependency pins its run ahead of repository discovery.
	var unknown error
	for _, d := range deps {
		f, err := s.locateErr(views, d, s.visible)
		if err == nil {
			return runTarget{view: f.view}, nil
		}
		if !errors.Is(err, ErrUnknownAgent) {
			return runTarget{}, err
		}
		if unknown == nil {
			unknown = err
		}
	}
	if workspace != "none" {
		v, err := s.findRepoRun(ctx)
		if err != nil {
			return runTarget{}, errors.Join(unknown, err)
		}
		if v != nil {
			return runTarget{view: v, autoAttach: v.Run.Spec.Session != s.id}, nil
		}
	}
	return runTarget{}, unknown
}

// findRepoRun checks repository-wide ambiguity before any unpinned local reuse.
func (s *Session) findRepoRun(ctx context.Context) (*api.RunView, error) {
	if s.repoKey == "" {
		return nil, nil
	}
	runs, err := s.api.RunsFiltered(ctx, api.RunsFilter{Status: model.StatusOpen, RepoKey: s.repoKey})
	if err != nil {
		return nil, s.serverErr(err)
	}
	switch len(runs) {
	case 0:
		return nil, nil
	case 1:
		v, err := s.api.Run(ctx, runs[0].ID, 0, 0)
		if err != nil {
			return nil, s.serverErr(err)
		}
		if v.Run.Status != model.StatusOpen {
			return nil, fmt.Errorf("repo run %s closed during selection; retry or pass new_run: true", v.Run.ID)
		}
		if v.Run.Spec.Workspace.Scratch {
			return nil, fmt.Errorf("repo run %s uses a scratch workspace; pass new_run: true to start a repository run", v.Run.ID)
		}
		return v, nil
	default:
		options := make([]string, 0, len(runs))
		for _, run := range runs {
			options = append(options, fmt.Sprintf("%s (primary: %s, goal: %q)", run.ID, run.Primary, titleOf(run.Goal)))
		}
		return nil, fmt.Errorf("multiple open repo runs: %s; pass run: %q, use join_run to pick a run, or pass new_run: true",
			strings.Join(options, ", "), "<id>")
	}
}

func (s *Session) findImplicitRun(ctx context.Context, views []*api.RunView, desired model.RunSpec, opts runSelectOpts) (*api.RunView, bool, error) {
	var v *api.RunView
	var fromRepo bool
	var autoAttach bool
	if opts.Workspace != "none" {
		var err error
		v, err = s.findRepoRun(ctx)
		if err != nil {
			return nil, false, err
		}
		fromRepo = v != nil
		autoAttach = v != nil && v.Run.Spec.Session != s.id
	}
	if v == nil {
		v = s.findReusableRun(views, desired, opts.MaxTasks > 0, opts.MaxParallel != nil)
	}
	if v == nil {
		return nil, false, nil
	}
	if opts.Goal != "" && opts.Goal != v.Run.Spec.Goal {
		return nil, false, fmt.Errorf("active run %s is already open (goal %q); omit goal to add a new track to %s, or pass new_run: true only if you want a separate run with goal %q",
			v.Run.ID, v.Run.Spec.Goal, v.Run.ID, opts.Goal)
	}
	if opts.MaxTasks > 0 && v.Run.Spec.Policy.MaxTasks != opts.MaxTasks {
		return nil, false, fmt.Errorf("active run %s is already open with max_tasks=%d; pass new_run to start a new run with max_tasks=%d",
			v.Run.ID, v.Run.Spec.Policy.MaxTasks, opts.MaxTasks)
	}
	if opts.MaxParallel != nil && v.Run.Spec.Policy.MaxParallel != *opts.MaxParallel {
		return nil, false, fmt.Errorf("active run %s is already open with max_parallel=%d; pass new_run to start a new run with max_parallel=%d",
			v.Run.ID, v.Run.Spec.Policy.MaxParallel, *opts.MaxParallel)
	}
	if fromRepo {
		if autoAttach && desired.Workspace.Deps == model.DepsBind && v.Run.Spec.Workspace.Deps == model.DepsBind {
			desired.Workspace.Origin = v.Run.Spec.Workspace.Origin
		}
		if opts.MaxTasks == 0 {
			desired.Policy.MaxTasks = v.Run.Spec.Policy.MaxTasks
		}
		if opts.MaxParallel == nil {
			desired.Policy.MaxParallel = v.Run.Spec.Policy.MaxParallel
		}
		if diffs := diffConfigSections(v.Run.Spec, desired); len(diffs) > 0 {
			return nil, false, fmt.Errorf("open repo run %s uses different run configuration (%s); pass run: %q to reuse its frozen configuration or new_run: true to start a separate run",
				v.Run.ID, strings.Join(diffs, ", "), v.Run.ID)
		}
	} else if !runConfigCompatible(v.Run.Spec, desired, opts.MaxTasks > 0, opts.MaxParallel != nil) {
		return nil, false, nil
	}
	return v, autoAttach, nil
}

// diffConfigSections returns human-readable names of runConfigTuple sections
// that differ between existing and desired specs (empty when compatible).
func diffConfigSections(existing, desired model.RunSpec) []string {
	a, b := configTuple(existing), configTuple(desired)
	eq := func(x, y any) bool {
		jx, err1 := json.Marshal(x)
		jy, err2 := json.Marshal(y)
		return err1 == nil && err2 == nil && string(jx) == string(jy)
	}
	var diffs []string
	if !eq(a.Workspace, b.Workspace) {
		diffs = append(diffs, "workspace")
	}
	if !eq(a.Checks, b.Checks) {
		diffs = append(diffs, "checks")
	}
	if !eq(a.Roles, b.Roles) {
		diffs = append(diffs, "roles")
	}
	if !eq(a.Defaults, b.Defaults) {
		diffs = append(diffs, "defaults")
	}
	if !eq(a.Policy, b.Policy) {
		if a.Policy.MaxDepth != b.Policy.MaxDepth {
			diffs = append(diffs, fmt.Sprintf("policy.max_depth %d vs %d", a.Policy.MaxDepth, b.Policy.MaxDepth))
		} else {
			diffs = append(diffs, "policy")
		}
	}
	if !eq(a.Placement, b.Placement) {
		diffs = append(diffs, "placement")
	}
	return diffs
}

// findReusableRun picks the active open run if compatible, else the newest open
// compatible run in views.
func (s *Session) findReusableRun(views []*api.RunView, desired model.RunSpec, explicitMaxTasks, explicitMaxParallel bool) *api.RunView {
	cur := s.loadSessionCursors()
	if cur.ActiveRun != "" {
		for _, v := range views {
			if v.Run.ID == cur.ActiveRun && v.Run.Status == model.StatusOpen && runConfigCompatible(v.Run.Spec, desired, explicitMaxTasks, explicitMaxParallel) {
				return v
			}
		}
	}
	for _, v := range slices.Backward(views) {
		if v.Run.Status == model.StatusOpen && runConfigCompatible(v.Run.Spec, desired, explicitMaxTasks, explicitMaxParallel) {
			return v
		}
	}
	return nil
}

type runConfigTuple struct {
	Workspace model.Workspace           `json:"workspace"`
	Checks    []model.CheckSpec         `json:"checks,omitempty"`
	Roles     map[string]model.RoleSpec `json:"roles,omitempty"`
	Defaults  model.Defaults            `json:"defaults"`
	Policy    model.Policy              `json:"policy"`
	Placement model.Placement           `json:"placement"`
}

func configTuple(spec model.RunSpec) runConfigTuple {
	// The policy identifies the run, independent of which lead first used it.
	if spec.Defaults.HarnessReason != "" {
		spec.Defaults.Harness = model.AutoHarness
		spec.Defaults.HarnessReason = ""
	}
	ws := spec.Workspace
	if ws.Deps != model.DepsBind {
		ws.Origin = nil
	}
	return runConfigTuple{
		Workspace: ws,
		Checks:    spec.Checks,
		Roles:     spec.Roles,
		Defaults:  spec.Defaults,
		Policy:    spec.Policy,
		Placement: spec.Placement,
	}
}

// runConfigCompatible reports whether an existing open run matches the current
// configuration. When the caller did not specify max_tasks explicitly, a run
// created with a higher custom max_tasks (e.g. via new_run --max-tasks 64)
// stays compatible so follow-up spawns do not fragment out of it. Likewise,
// when max_parallel is omitted, follow-up spawns inherit the open run's frozen
// max_parallel in either direction (higher or lower than local config).
func runConfigCompatible(existing, desired model.RunSpec, explicitMaxTasks, explicitMaxParallel bool) bool {
	if !explicitMaxTasks && existing.Policy.MaxTasks > desired.Policy.MaxTasks {
		desired.Policy.MaxTasks = existing.Policy.MaxTasks
	}
	if !explicitMaxParallel {
		desired.Policy.MaxParallel = existing.Policy.MaxParallel
	}
	a, err1 := json.Marshal(configTuple(existing))
	b, err2 := json.Marshal(configTuple(desired))
	return err1 == nil && err2 == nil && string(a) == string(b)
}

// runCoalesceKey is the server idempotency key for coalescing concurrent first
// spawns in the same session, repository, and configuration (independent of git
// tree hash). Including RepoKey prevents an explicitly shared SWARM_SESSION
// across different repositories from wrongly coalescing.
func runCoalesceKey(spec model.RunSpec) string {
	data, _ := json.Marshal(struct {
		RepoKey string         `json:"repo_key,omitempty"`
		Repo    string         `json:"repo,omitempty"`
		Tuple   runConfigTuple `json:"tuple"`
	}{
		RepoKey: spec.RepoKey,
		Repo:    spec.Repo,
		Tuple:   configTuple(spec),
	})
	sum := sha256.Sum256(data)
	return spec.Session + "/" + hex.EncodeToString(sum[:])
}

// writeAtomic replaces a file so that readers see the old or the new
// content, never a mix.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}
