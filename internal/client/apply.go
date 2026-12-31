package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
)

// minSHAPrefix is the shortest patch sha prefix apply accepts.
const minSHAPrefix = 8

// UnrecordedApplyError reports that a patch landed in the checkout but the
// server receipt call failed afterward. Keeping structured paths and ids on
// the error ensures neither CLI nor MCP callers lose partial-mutation state.
type UnrecordedApplyError struct {
	Run     string
	Task    string
	Attempt string
	SHA     string
	Paths   []string
	Cause   error
}

func (e *UnrecordedApplyError) Error() string {
	sha := e.SHA
	if len(sha) > 12 {
		sha = sha[:12]
	}
	pathSummary := "0 paths"
	if len(e.Paths) > 0 {
		shown := e.Paths
		extra := ""
		if len(shown) > 6 {
			extra = fmt.Sprintf(" (+%d more)", len(shown)-6)
			shown = shown[:6]
		}
		pathSummary = fmt.Sprintf("%d path(s): %s%s", len(e.Paths), strings.Join(shown, ", "), extra)
	}
	return fmt.Sprintf(
		"the patch of %s (run %s, attempt %s, sha %s) was applied to the checkout (%s), but recording the receipt failed: %v. Resolve the error and re-run apply with the same sha to record the receipt idempotently",
		e.Task, e.Run, e.Attempt, sha, pathSummary, e.Cause,
	)
}

func (e *UnrecordedApplyError) Unwrap() error { return e.Cause }

// PartialApplyError reports that a filesystem error interrupted disk writes
// after some destination paths had already changed in the checkout. No apply
// receipt was recorded.
type PartialApplyError struct {
	Run   string
	Task  string
	SHA   string
	Paths []string
	Cause error
}

func (e *PartialApplyError) Error() string {
	sha := e.SHA
	if len(sha) > 12 {
		sha = sha[:12]
	}
	return fmt.Sprintf(
		"applying %s (run %s, sha %s) failed mid-write after modifying %d path(s) on disk (%s); no receipt was recorded: %v",
		e.Task, e.Run, sha, len(e.Paths), strings.Join(e.Paths, ", "), e.Cause,
	)
}

func (e *PartialApplyError) Unwrap() error { return e.Cause }

// Apply merges an agent's patch into the Lead's checkout, 3-way against the
// task's effective base so local edits and earlier applies are kept, and
// records a checkout-scoped receipt. It is the only call that changes the
// repository. A conflict writes nothing and returns *ConflictError.
func (s *Session) Apply(ctx context.Context, r ApplyRequest) (*ApplyResult, error) {
	return s.applyOne(ctx, r, nil, false)
}

// A dry-run batch advances the Git tree and checkout-scoped receipts together.
// Explicit targets may refer to several runs that reuse the same task IDs.
type batchPreview struct {
	workspace *repo.ApplyPreview
	receipts  map[model.RunID]map[string]bool
}

func (s *Session) applyOne(ctx context.Context, r ApplyRequest, preview *batchPreview, lockHeld bool) (*ApplyResult, error) {
	if s.attempt != nil {
		return nil, errors.New("an agent cannot apply to the Lead's checkout; `swarm pull <id>` merges a child's result into your workspace")
	}
	targetID, err := TargetID(r.ID, r.Run)
	if err != nil {
		return nil, err
	}
	r.ID = targetID
	f, _, err := s.lookup(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	if preview != nil && preview.receipts[f.view.Run.ID][string(f.task.Spec.ID)] {
		return nil, fmt.Errorf("%s is already applied", f.task.Spec.ID)
	}
	if f.view.Run.Spec.Workspace.Scratch {
		return nil, fmt.Errorf("%s belongs to a scratch run (workspace: \"none\") and cannot be applied to a checkout; read its output with %s",
			r.ID, s.hints.inspect(r.ID, ViewResult))
	}
	if s.root == "" {
		return nil, s.hints.noRepo()
	}

	// Verify the member binding and repository before touching the checkout.
	op, err := s.memberOpContext(ctx, f.view, nil, true)
	if err != nil {
		return nil, err
	}
	if op.memberID == "" && len(f.view.Run.Members) > 0 {
		return nil, s.applyRequiresMembership(f.view.Run.ID)
	}
	if f.view.Run.Spec.RepoKey != "" && s.repoKey != "" && f.view.Run.Spec.RepoKey != s.repoKey {
		return nil, fmt.Errorf("run %s belongs to repository %s, not this checkout (%s); switch to a matching worktree before applying",
			f.view.Run.ID, f.view.Run.Spec.RepoKey, s.repoKey)
	}

	ag := projectAgent(f.view, f.task, nil, op.actor, s.checkoutID, s.now(), s.hints)
	deciding, patch, bypassedChecks, err := applicable(f, ag, s.checkoutID, s.hints, r.Force)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.ExpectedSHA) == "" {
		return nil, fmt.Errorf("give the sha of the patch you reviewed: %s's is %s; review it with %s, then %s",
			r.ID, string(patch.Digest)[:12], s.hints.inspect(r.ID, "diff"), s.hints.apply(r.ID, string(patch.Digest)[:12]))
	}
	if !shaMatches(r.ExpectedSHA, string(patch.Digest)) {
		return nil, fmt.Errorf("sha %q is not the patch of %s, which is %s; review that patch with %s, then apply it by its sha: %s",
			r.ExpectedSHA, r.ID, patch.Digest, s.hints.inspect(r.ID, "diff"), s.hints.apply(r.ID, string(patch.Digest)[:12]))
	}

	st, err := s.snapshotStore(ctx)
	if err != nil {
		return nil, err
	}
	patchBase := f.view.Run.EffectiveBase(f.task).Commit
	for _, c := range []model.GitHash{patchBase, patch.Commit} {
		if err := st.Fetch(ctx, op.api, c); err != nil {
			return nil, fmt.Errorf("fetching %s's result: %w", r.ID, s.serverErr(err))
		}
	}
	if err := st.VerifyPatch(ctx, patchBase, patch.Commit, patch.Digest); err != nil {
		return nil, fmt.Errorf("the result of %s does not match its recorded patch, so it was not applied: %w", r.ID, err)
	}

	// Ask once per verified patch, outside the checkout lock. Rebuild the
	// binding with fresh inputs under the lock before writing anything.
	var approved authz.Action
	opts := repo.ApplyOptions{DryRun: r.DryRun}
	bind := func(f found, attempt *model.Attempt, bypassed, includes []string) (authz.Action, error) {
		// --revs-only returns an empty string for an unborn HEAD.
		head, err := git(ctx, s.root, "rev-parse", "--revs-only", "HEAD")
		if err != nil {
			return authz.Action{}, err
		}
		run := f.view.Run
		rev := op.joinedRev // a lazy join can postdate the initial run view
		if m := run.Members[op.memberID]; m.Active() {
			rev = m.Rev
		}
		return authz.Bind(authz.Action{
			Operation: authz.Apply, Run: run.ID, Task: f.task.Spec.ID,
			Attempt: attempt.ID, Patch: attempt.Result.Patch.Digest, Force: r.Force,
		}, []any{
			run.Spec.RepoKey, run.EffectiveBase(f.task), f.task.Spec, f.task.SpecRev, f.task.State,
			attempt.Result.Patch, bypassed, includes, s.checkoutID, head, opts.Expected.InputTree, opts.Expected.Tree,
			op.memberID, op.clientID, rev,
		})
	}
	authorize := s.authorize != nil && !r.DryRun
	if authorize {
		err = s.withCheckoutLock(ctx, func() error {
			plan, err := st.Apply(ctx, s.root, patchBase, patch.Commit, repo.ApplyOptions{DryRun: true})
			if err != nil {
				return err
			}
			opts.Expected = &plan
			approved, err = bind(f, deciding, bypassedChecks, ag.Includes)
			return err
		})
		if err != nil {
			return nil, s.applyError(err, f.view.Run.ID, r.ID, patch.Digest)
		}
		if err := s.authorize.Check(ctx, approved); err != nil {
			return nil, err
		}
	}

	// Hold the canonical per-worktree checkout lock around the final protocol,
	// membership, applicability, disk apply and HEAD read. Release it before
	// any retried receipt call. When a dry-run batch already holds the lock,
	// reuse it directly to avoid self-blocking and keep preview snapshots atomic.
	var (
		applied repo.Applied
		head    model.GitHash
	)
	runLocked := func() error {
		if !r.DryRun {
			if h, herr := op.api.Health(ctx); herr == nil && h.Protocol != api.ProtocolVersion {
				addr := ""
				if s.cfg != nil {
					addr = s.cfg.Client.Server
				}
				return protocolErr(addr, h, s.version, addr == "" || loopback(addr))
			}
		}
		fresh, err := op.api.Run(ctx, op.run, 0, 0)
		if err != nil {
			return s.serverErr(err)
		}
		s.setView(fresh)
		if op.memberID != "" {
			if err := s.checkMemberBinding(fresh, op.memberID, op.clientID); err != nil {
				return err
			}
		} else if len(fresh.Run.Members) > 0 {
			return s.applyRequiresMembership(op.run)
		}

		// Revalidate applicability against the refreshed run under the checkout
		// lock so a concurrent retry/acceptance/apply cannot cause us to write
		// a superseded attempt's patch before Engine.Applied rejects it.
		freshTask := fresh.Run.Tasks[f.task.Spec.ID]
		if freshTask == nil {
			return fmt.Errorf("task %s no longer exists in run %s", r.ID, op.run)
		}
		freshFound := found{view: fresh, task: freshTask}
		freshAg := projectAgent(fresh, freshTask, nil, op.actor, s.checkoutID, s.now(), s.hints)
		freshDeciding, freshPatch, freshBypassed, err := applicable(freshFound, freshAg, s.checkoutID, s.hints, r.Force)
		if err != nil {
			return err
		}
		if freshDeciding.ID != deciding.ID || freshPatch.Digest != patch.Digest || freshPatch.Commit != patch.Commit {
			shortSHA := string(freshPatch.Digest)
			if len(shortSHA) > 12 {
				shortSHA = shortSHA[:12]
			}
			return fmt.Errorf("%s changed concurrently (deciding attempt is now %s, sha %s); inspect with %s and re-apply",
				r.ID, freshDeciding.ID, shortSHA, s.hints.inspect(r.ID, ViewDiff))
		}
		if authorize {
			current, err := bind(freshFound, freshDeciding, freshBypassed, freshAg.Includes)
			if err != nil {
				return err
			}
			if current != approved {
				return fmt.Errorf("apply inputs for %s changed during authorization; review and re-apply", r.ID)
			}
		}
		deciding, patch, bypassedChecks, ag = freshDeciding, freshPatch, freshBypassed, freshAg

		if preview != nil {
			if preview.workspace == nil {
				preview.workspace, err = st.BeginPreview(ctx, s.root)
				if err != nil {
					return err
				}
			}
			applied, err = preview.workspace.Apply(ctx, patchBase, patch.Commit)
			if err != nil {
				return err
			}
			seen := preview.receipts[op.run]
			if seen == nil {
				seen = map[string]bool{}
				preview.receipts[op.run] = seen
			}
			ag.Includes = slices.DeleteFunc(ag.Includes, func(id string) bool { return seen[id] })
			seen[ag.ID] = true
			for _, id := range ag.Includes {
				seen[id] = true
			}
			return nil
		}

		var applyErr error
		applied, applyErr = st.Apply(ctx, s.root, patchBase, patch.Commit, opts)
		if applyErr != nil {
			return applyErr
		}
		if !r.DryRun {
			head, _ = headOf(ctx, s.root)
		}
		return nil
	}
	if lockHeld {
		err = runLocked()
	} else {
		err = s.withCheckoutLock(ctx, runLocked)
	}
	if err != nil {
		return nil, s.applyError(err, f.view.Run.ID, r.ID, patch.Digest)
	}
	res := &ApplyResult{
		SHA:            string(patch.Digest),
		Paths:          applied.Paths,
		Exact:          applied.Exact,
		Includes:       ag.Includes,
		BypassedChecks: bypassedChecks,
		DryRun:         r.DryRun,
	}
	if len(res.Paths) == 0 {
		res.Paths = []string{}
		res.Note = "its changes are already in the checkout"
		if !r.DryRun {
			res.Note += "; recorded as applied"
		}
	}
	if r.DryRun {
		return res, nil
	}
	req := api.AppliedRequest{
		Attempt:  deciding.ID,
		Tasks:    append(taskIDs(ag.Includes), f.task.Spec.ID),
		Patch:    patch.Digest,
		Checkout: s.checkoutID,
		Head:     head,
	}
	// The checkout has changed: the record must not be lost to a transient blip.
	if err := api.Retry(ctx, func(ctx context.Context) error {
		_, err := op.api.Applied(ctx, f.view.Run.ID, req)
		return err
	}); err != nil {
		return res, &UnrecordedApplyError{
			Run:     string(f.view.Run.ID),
			Task:    r.ID,
			Attempt: string(deciding.ID),
			SHA:     string(patch.Digest),
			Paths:   res.Paths,
			Cause:   s.serverErr(err),
		}
	}
	return res, nil
}

func (s *Session) applyError(err error, run model.RunID, id string, sha model.Digest) error {
	var ce *repo.ConflictError
	if errors.As(err, &ce) {
		return &ConflictError{ID: id, Paths: ce.Paths, byHand: s.hints.byHand(id)}
	}
	var pwe *repo.PartialWriteError
	if errors.As(err, &pwe) {
		return &PartialApplyError{
			Run:   string(run),
			Task:  id,
			SHA:   string(sha),
			Paths: slices.Clone(pwe.Paths),
			Cause: pwe,
		}
	}
	return err
}

func (s *Session) applyRequiresMembership(run model.RunID) error {
	return fmt.Errorf("cannot apply patches from run %s without joining it first; call %s", run, s.hints.join(string(run)))
}

// applicable returns the deciding attempt and its patch if it may be applied,
// any required checks bypassed via force, or an explanation of why apply is
// refused. Already-applied checks are scoped to checkoutID so sibling
// worktrees record independent checkout receipts.
func applicable(f found, ag Agent, checkoutID string, h Hints, force bool) (*model.Attempt, *model.Patch, []string, error) {
	id := ag.ID
	if f.task.State != model.StateDone {
		if !force || !f.task.State.Terminal() {
			msg := fmt.Sprintf("%s is %s, not done; only a done agent's patch can be applied", id, f.task.State)
			if ag.Why != "" {
				msg += " (" + ag.Why + ")"
			}
			if !f.task.State.Terminal() {
				msg += "; wait for it with " + h.wait(id)
			} else if a := f.view.Run.Deciding(f.task); a != nil && a.Result != nil && a.Result.Patch != nil && a.Result.Patch.Bytes > 0 {
				sha := string(a.Result.Patch.Digest)
				if len(sha) > 12 {
					sha = sha[:12]
				}
				msg += fmt.Sprintf("; it left a partial patch (%s) — review with %s and pass --force to apply it anyway",
					sha, h.inspect(id, ViewDiff))
			}
			return nil, nil, nil, errors.New(msg)
		}
	}
	alreadyHere := f.task.Applied
	if checkoutID != "" {
		alreadyHere = f.task.AppliedInCheckout(checkoutID)
	}
	if alreadyHere {
		return nil, nil, nil, fmt.Errorf("%s is already applied", id)
	}
	var bypassed []string
	if f.task.Spec.SkipChecks && !f.view.Run.Spec.Workspace.Scratch {
		var reqNames []string
		for _, c := range f.view.Run.Spec.Checks {
			if c.Required {
				reqNames = append(reqNames, c.Name)
			}
		}
		if len(reqNames) > 0 {
			if !force {
				return nil, nil, nil, fmt.Errorf("required checks (%s) were skipped on %s; apply the checked downstream integration task or pass --force",
					strings.Join(reqNames, ", "), id)
			}
			bypassed = append(bypassed, reqNames...)
		}
	}
	for _, c := range ag.Checks {
		if c.Advisory {
			continue
		}
		st := model.TaskState(c.State)
		if st == model.StateDone {
			continue
		}
		if force {
			bypassed = append(bypassed, c.Name)
			continue
		}
		if !st.Terminal() {
			state := c.State
			if c.Reason != "" {
				state += " (" + c.Reason + ")"
			}
			return nil, nil, nil, fmt.Errorf("required check %s is still %s on %s; wait for it with %s", c.Name, state, id, h.wait(id))
		}
		if c.Reason != "" {
			return nil, nil, nil, fmt.Errorf("required check %s could not finish on %s: %s. See %s and check the node and its limits", c.Name, id, c.Reason, h.inspect(id, "checks"))
		}
		detail := c.State
		if c.Exit != nil {
			detail = fmt.Sprintf("exit %d", *c.Exit)
		}
		return nil, nil, nil, fmt.Errorf("required check %s failed on %s (%s); see %s, and spawn a fix with %s",
			c.Name, id, detail, h.inspect(id, "checks"), h.spawnFrom(id))
	}
	if f.task.Spec.ReadOnly {
		return nil, nil, nil, fmt.Errorf("%s ran read-only, so there is nothing to apply; its answer is in %s", id, h.inspect(id, ViewResult))
	}
	w := f.view.Run.Attempt(f.task.Winner)
	if w == nil && force {
		w = f.view.Run.Deciding(f.task)
	}
	if w == nil || w.Result == nil || w.Result.Patch == nil || w.Result.Patch.Bytes == 0 {
		return nil, nil, nil, fmt.Errorf("%s changed nothing relative to its base, so there is nothing to apply. See %s", id, h.inspect(id, "result"))
	}
	return w, w.Result.Patch, bypassed, nil
}

// builtOn lists the done or accepted-with-patch agents whose work was actually
// merged into t's deciding attempt (excluding inputs demoted by
// from_conflict="ref" and inputs already applied in checkoutID), earliest first.
func builtOn(run *model.Run, t *model.Task, checkoutID string) []string {
	var out []string
	seen := map[model.TaskID]bool{t.Spec.ID: true}
	var walk func(*model.Task)
	walk = func(cur *model.Task) {
		a := run.Deciding(cur)
		if a == nil {
			return
		}
		demoted := make(map[model.TaskID]bool, len(a.Demoted))
		for _, d := range a.Demoted {
			demoted[d] = true
		}
		for _, in := range a.From {
			id := in.Task
			if demoted[id] || seen[id] {
				continue
			}
			p := run.Tasks[id]
			if p == nil {
				continue
			}
			seen[id] = true
			walk(p)
			if checkoutID != "" {
				if p.AppliedInCheckout(checkoutID) {
					continue
				}
			} else if p.Applied {
				continue
			}
			if p.State == model.StateDone {
				out = append(out, string(id))
				continue
			}
			if p.Accepted != nil {
				if pa := run.Deciding(p); pa != nil && pa.Result != nil && pa.Result.Patch != nil {
					out = append(out, string(id))
				}
			}
		}
	}
	walk(t)
	return out
}

// shaMatches accepts the full digest or a prefix of at least minSHAPrefix
// hex digits. A prefix that long names one patch among any a person reviews.
func shaMatches(expected, actual string) bool {
	expected = strings.ToLower(strings.TrimSpace(expected))
	if expected == actual {
		return actual != ""
	}
	if len(expected) < minSHAPrefix || len(expected) > len(actual) {
		return false
	}
	for _, c := range expected {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	if !strings.HasPrefix(actual, expected) {
		return false
	}
	return true
}

// ApplyBatch merges multiple settled patches sequentially into the Lead's
// checkout. When AllSettled is true, it discovers every settled unapplied agent
// with a non-empty patch in the target run and skips ancestors already covered
// by a downstream task's Includes. When SkipConflicts is true, conflicting
// patches are recorded in Skipped instead of aborting the batch. A dry run
// advances a virtual tree after each clean merge. If a target fails, the
// result includes the successful prefix and the failure alongside the error.
func (s *Session) ApplyBatch(ctx context.Context, r ApplyBatchRequest) (*ApplyBatchResult, error) {
	if s.attempt != nil {
		return nil, errors.New("an agent cannot apply to the Lead's checkout; `swarm pull <id>` merges a child's result into your workspace")
	}
	if s.root == "" {
		return nil, s.hints.noRepo()
	}
	if r.AllSettled && len(r.Targets) > 0 {
		return nil, errors.New("cannot combine all_settled with explicit targets")
	}
	if !r.AllSettled && len(r.Targets) == 0 {
		return nil, errors.New("no patches specified to apply")
	}

	res := &ApplyBatchResult{
		Run:     r.Run,
		DryRun:  r.DryRun,
		Applied: []ApplyBatchItem{},
	}
	targets := r.Targets
	if r.AllSettled {
		views, err := s.refreshAllowEmpty(ctx)
		if err != nil {
			return nil, s.serverErr(err)
		}
		v, err := s.resolveBatchApplyRun(ctx, views, r.Run)
		if err != nil {
			return nil, err
		}
		res.Run = string(v.Run.ID)

		// Eligibility needs the checks and merged inputs, never the answer
		// blobs. Project once per task without fetching the run's answers.
		me := s.readOpContext(v, nil).actor
		superseded := map[string]bool{}
		for _, id := range v.Run.Order {
			t := v.Run.Tasks[id]
			if t == nil || t.Spec.Kind != model.KindAgent {
				continue
			}
			ag := projectAgent(v, t, nil, me, s.checkoutID, s.now(), s.hints)
			_, patch, _, err := applicable(found{view: v, task: t}, ag, s.checkoutID, s.hints, r.Force)
			if err != nil {
				continue
			}
			targets = append(targets, ApplyTarget{ID: ag.ID, ExpectedSHA: string(patch.Digest)})
			for _, inc := range ag.Includes {
				superseded[inc] = true
			}
		}
		targets = slices.DeleteFunc(targets, func(target ApplyTarget) bool { return superseded[target.ID] })
		if len(targets) == 0 {
			return res, nil
		}
	}

	var preview *batchPreview
	if r.DryRun {
		preview = &batchPreview{receipts: make(map[model.RunID]map[string]bool)}
		defer func() {
			if preview.workspace != nil {
				preview.workspace.Close()
			}
		}()
	}
	runLoop := func(lockHeld bool) error {
		for _, tgt := range targets {
			one, err := s.applyOne(ctx, ApplyRequest{
				Run:         res.Run,
				ID:          tgt.ID,
				ExpectedSHA: tgt.ExpectedSHA,
				DryRun:      r.DryRun,
				Force:       r.Force,
			}, preview, lockHeld)
			if err == nil {
				res.Applied = append(res.Applied, ApplyBatchItem{ID: tgt.ID, Result: *one})
				continue
			}
			problem := ApplyBatchIssue{ID: tgt.ID, SHA: tgt.ExpectedSHA, Reason: err.Error()}
			var ce *ConflictError
			if errors.As(err, &ce) {
				problem.Paths = ce.Paths
				if r.SkipConflicts {
					res.Skipped = append(res.Skipped, problem)
					continue
				}
			}
			var pae *PartialApplyError
			if errors.As(err, &pae) {
				problem.PartialPaths = slices.Clone(pae.Paths)
			}
			// A failed receipt happens after disk was changed completely. Preserve
			// the complete write result so callers know which files actually landed.
			if one != nil {
				problem.Written = one
			}
			res.Failed = &problem
			return fmt.Errorf("batch stopped at %s: %w", tgt.ID, err)
		}
		return nil
	}
	if r.DryRun {
		if err := s.withCheckoutLock(ctx, func() error { return runLoop(true) }); err != nil {
			return res, err
		}
		return res, nil
	}
	if err := runLoop(false); err != nil {
		return res, err
	}
	return res, nil
}

func (s *Session) resolveBatchApplyRun(ctx context.Context, views []*api.RunView, explicitRun string) (*api.RunView, error) {
	if explicitRun != "" {
		return s.findRun(ctx, views, model.RunID(explicitRun))
	}
	cur := s.loadSessionCursors()
	if cur.JoinedRun != "" {
		for _, v := range views {
			if v.Run.ID == cur.JoinedRun {
				return v, nil
			}
		}
		return s.findRun(ctx, views, cur.JoinedRun)
	}
	if cur.ActiveRun != "" {
		for _, v := range views {
			if v.Run.ID == cur.ActiveRun && v.Run.Status == model.StatusOpen {
				return v, nil
			}
		}
	}
	var open []*api.RunView
	for _, v := range views {
		if v.Run.Status == model.StatusOpen {
			open = append(open, v)
		}
	}
	switch len(open) {
	case 0:
		return nil, errors.New("no open run to apply from; pass --run ID")
	case 1:
		return open[0], nil
	default:
		ids := make([]string, len(open))
		for i, v := range open {
			ids[i] = string(v.Run.ID)
		}
		return nil, fmt.Errorf("multiple open runs (%s); pass --run ID", strings.Join(ids, ", "))
	}
}
