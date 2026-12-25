package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
)

// titleLen bounds a title taken from the task's first line.
const titleLen = 80

// spawnTries bounds the declarations a spawn with a generated id makes.
const spawnTries = 10

// maxParentPrefix bounds the parent prefix in generated child IDs so 62-63
// character parent IDs still leave room for ".<N>" within model.ValidName's
// 64-byte limit.
const maxParentPrefix = 55

// Spawn starts an agent and returns at once. Without From it starts from the
// working tree as it is now (attaching TaskSpec.Base when the tree differs from
// the run's base); with From it starts from those agents' results.
func (s *Session) Spawn(ctx context.Context, r SpawnRequest) (_ *Agent, retErr error) {
	if err := validateTaskSpecInput(r.ID, r.Task, r.Harness, r.DiffBase, r.From); err != nil {
		return nil, err
	}
	s.spawnMu.Lock()
	defer s.spawnMu.Unlock()

	views, err := s.refreshAllowEmpty(ctx)
	if err != nil {
		return nil, s.serverErr(err)
	}
	title := r.Title
	if title == "" {
		title = titleOf(r.Task)
	}
	selection, err := s.selectOrCreateRun(ctx, views, runSelectOpts{
		Goal:                r.Goal,
		DefaultGoal:         title,
		WorkerTasks:         []BatchTaskSpec{{Harness: r.Harness, Role: r.Role, Model: r.Model, CPU: r.CPU, MemoryMiB: r.MemoryMiB, Node: r.Node, Labels: r.Labels}},
		NewRun:              r.NewRun,
		Run:                 r.Run,
		MaxTasks:            r.MaxTasks,
		MaxParallel:         r.MaxParallel,
		Workspace:           r.Workspace,
		Lease:               r.Lease,
		ExternalFrom:        r.From,
		ExternalRef:         r.Ref,
		ExternalOptionalRef: r.OptionalRef,
		NeedSnapshot:        len(r.From) == 0,
		ReadOnly: func(roles map[string]model.RoleSpec) bool {
			return taskIsReadOnly(roles, r.ReadOnly, r.Role)
		},
	})
	if err != nil {
		return nil, err
	}
	v, taskBase, st := selection.view, selection.taskBase, selection.store
	if r.Key == "" && r.ID != "" && v.Run.Tasks[model.TaskID(r.ID)] != nil {
		return nil, fmt.Errorf("this session already has an agent %s; pick another id, or leave it out to get a fresh one", r.ID)
	}
	views = append(views, v)

	var diffInputs []model.File
	if r.DiffBase != "" {
		effBase := v.Run.Base
		if taskBase != nil {
			effBase = *taskBase
		}
		if diffInputs, err = s.prepareDiffInputs(ctx, st, v, effBase, r.DiffBase); err != nil {
			return nil, err
		}
	}
	var inputFiles []model.File
	if len(r.InputFiles) > 0 {
		if inputFiles, err = s.prepareInputFiles(ctx, r.InputFiles, nil); err != nil {
			return nil, err
		}
	}

	req := api.TaskRequest{
		Title: title, Role: r.Role, Stage: r.Stage, Track: r.Track, Isolated: r.Isolated, Hold: r.Hold,
		Harness: r.Harness, Model: r.Model, Effort: r.Effort, Prompt: r.Task,
		From: stripRunPrefixes(v.Run.ID, r.From), FromConflict: r.FromConflict,
		Ref: stripRunPrefixes(v.Run.ID, r.Ref), OptionalRef: stripRunPrefixes(v.Run.ID, r.OptionalRef), Base: taskBase,
		DiffBase: r.DiffBase, DiffInputs: diffInputs, InputFiles: inputFiles,
		ReadOnly: r.ReadOnly, SkipChecks: r.SkipChecks, MaxChildren: r.MaxChildren, ChildRole: r.ChildRole,
		Resources: model.Resources{CPU: r.CPU, MemoryMiB: r.MemoryMiB, TimeoutSeconds: r.TimeoutSeconds},
		Placement: model.Placement{Node: model.NodeID(r.Node), Labels: r.Labels},
	}

	op, err := s.memberOpContext(ctx, v, nil, true)
	if err != nil {
		return nil, err
	}
	key, err := s.declarationKey(op, r.Key)
	if err != nil {
		return nil, err
	}
	var declared *api.DeclareResponse
	var rejected bool
	defer func() {
		if rejected {
			retErr = errors.Join(retErr, s.rollbackSpawnJoin(ctx, op))
		}
	}()

	for try := 1; ; try++ {
		req.ID = model.TaskID(r.ID)
		if req.ID == "" {
			req.ID = s.nextIDWith(views, nil)
		}
		declared, err = op.api.Declare(ctx, v.Run.ID, api.DeclareRequest{LeadHarness: s.LeadHarness(), Tasks: []api.TaskRequest{req}, Key: key})
		rejected = declarationRejected(err)
		var ae *api.Error
		if try < spawnTries && r.ID == "" && errors.As(err, &ae) && ae.Code == api.CodeConflict && strings.Contains(ae.Message, string(req.ID)) {
			if views, err = s.refreshSpawnViews(ctx, v.Run.ID); err != nil {
				return nil, s.serverErr(err)
			}
			continue
		}
		break
	}
	if err != nil {
		return nil, s.declareErr(err, req.ID)
	}
	nv, err := s.finishDeclaration(ctx, op, selection, declared, 1)
	if err != nil {
		return nil, err
	}
	ag := s.agentOf(ctx, found{view: nv, task: nv.Run.Tasks[declared.Tasks[0]]})
	ag.Warnings = append(s.spawnWarnings(nv, op, selection.autoAttach), declared.Warnings...)
	return &ag, nil
}

// SpawnBatch declares a graph of agents atomically in one run. Intra-batch
// dependencies are validated for cycles and topologically ordered for
// declaration while preserving the caller's task order in the returned result.
func (s *Session) SpawnBatch(ctx context.Context, r SpawnBatchRequest) (_ *SpawnBatchResult, retErr error) {
	if len(r.Tasks) == 0 {
		return nil, errors.New("tasks is empty: provide at least one task")
	}
	inBatch := make(map[string]int, len(r.Tasks))
	for i, t := range r.Tasks {
		if err := validateTaskSpecInput(t.ID, t.Task, t.Harness, t.DiffBase, t.From); err != nil {
			return nil, fmt.Errorf("tasks[%d]: %w", i, err)
		}
		if t.ID != "" {
			if prev, dup := inBatch[t.ID]; dup {
				return nil, fmt.Errorf("tasks[%d]: duplicate batch task id %q (already at tasks[%d])", i, t.ID, prev)
			}
			inBatch[t.ID] = i
		}
	}

	// Sort batch topologically over intra-batch edges and detect cycles early.
	order, err := topoSortBatch(r.Tasks, inBatch)
	if err != nil {
		return nil, err
	}

	var extFrom, extRef, extOptRef []string
	needSnapshot := false
	for _, t := range r.Tasks {
		if len(t.From) == 0 {
			needSnapshot = true
		}
		for _, d := range t.From {
			if _, ok := inBatch[d]; !ok {
				extFrom = append(extFrom, d)
			}
		}
		for _, d := range t.Ref {
			if _, ok := inBatch[d]; !ok {
				extRef = append(extRef, d)
			}
		}
		for _, d := range t.OptionalRef {
			if _, ok := inBatch[d]; !ok {
				extOptRef = append(extOptRef, d)
			}
		}
	}

	s.spawnMu.Lock()
	defer s.spawnMu.Unlock()

	views, err := s.refreshAllowEmpty(ctx)
	if err != nil {
		return nil, s.serverErr(err)
	}

	defaultGoal := r.Tasks[0].Title
	if defaultGoal == "" {
		defaultGoal = titleOf(r.Tasks[0].Task)
	}
	selection, err := s.selectOrCreateRun(ctx, views, runSelectOpts{
		Goal:                r.Goal,
		DefaultGoal:         defaultGoal,
		WorkerTasks:         r.Tasks,
		NewRun:              r.NewRun,
		Run:                 r.Run,
		MaxTasks:            r.MaxTasks,
		MaxParallel:         r.MaxParallel,
		Workspace:           r.Workspace,
		Lease:               r.Lease,
		ExternalFrom:        extFrom,
		ExternalRef:         extRef,
		ExternalOptionalRef: extOptRef,
		NeedSnapshot:        needSnapshot,
		ReadOnly: func(roles map[string]model.RoleSpec) bool {
			return batchIsReadOnly(roles, r.Tasks)
		},
	})
	if err != nil {
		return nil, err
	}
	v, taskBase, st := selection.view, selection.taskBase, selection.store
	for i, t := range r.Tasks {
		if r.Key == "" && t.ID != "" && v.Run.Tasks[model.TaskID(t.ID)] != nil {
			return nil, fmt.Errorf("tasks[%d]: this session already has an agent %s; pick another id, or leave it out to get a fresh one", i, t.ID)
		}
	}
	views = append(views, v)

	// Precompute diff inputs once per distinct diff_base across the batch,
	// and upload input_files (deduplicating identical host files).
	diffCache := map[string][]model.File{}
	inputFileCache := map[string]model.File{}
	taskInputFiles := make([][]model.File, len(r.Tasks))
	effBase := v.Run.Base
	if taskBase != nil {
		effBase = *taskBase
	}
	for _, idx := range order {
		t := r.Tasks[idx]
		if t.DiffBase != "" {
			if _, ok := diffCache[t.DiffBase]; !ok {
				files, err := s.prepareDiffInputs(ctx, st, v, effBase, t.DiffBase)
				if err != nil {
					return nil, fmt.Errorf("tasks[%d]: %w", idx, err)
				}
				diffCache[t.DiffBase] = files
			}
		}
		if len(t.InputFiles) > 0 {
			files, err := s.prepareInputFiles(ctx, t.InputFiles, inputFileCache)
			if err != nil {
				return nil, fmt.Errorf("tasks[%d]: %w", idx, err)
			}
			taskInputFiles[idx] = files
		}
	}

	// Build TaskRequests in topological order; retry on auto-generated ID conflicts.
	hasGenerated := false
	for _, t := range r.Tasks {
		if t.ID == "" {
			hasGenerated = true
			break
		}
	}

	op, err := s.memberOpContext(ctx, v, nil, true)
	if err != nil {
		return nil, err
	}
	// Snapshot capacity before the batch consumes any slots. Interpret it
	// against the worker actually chosen at declaration.
	var nodes []api.NodeView
	var econ *api.EconomicsResponse
	if s.attempt == nil && len(r.Tasks) >= 2 {
		advCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		nodes, _ = s.api.Nodes(advCtx)
		if len(nodes) > 0 {
			econ, _ = s.api.Economics(advCtx, v.Run.ID, s.repoKey)
		}
		cancel()
	}
	key, err := s.declarationKey(op, r.Key)
	if err != nil {
		return nil, err
	}
	var declared *api.DeclareResponse
	var rejected bool
	defer func() {
		if rejected {
			retErr = errors.Join(retErr, s.rollbackSpawnJoin(ctx, op))
		}
	}()
	for try := 1; ; try++ {
		reserved := map[model.TaskID]bool{}
		for _, t := range r.Tasks {
			if t.ID != "" {
				reserved[model.TaskID(t.ID)] = true
			}
		}
		reqs := make([]api.TaskRequest, len(order))
		for pos, idx := range order {
			t := r.Tasks[idx]
			id := model.TaskID(t.ID)
			if id == "" {
				id = s.nextIDWith(views, reserved)
				reserved[id] = true
			}
			title := t.Title
			if title == "" {
				title = titleOf(t.Task)
			}
			track := t.Track
			var base *model.Base
			if len(t.From) == 0 && !v.Run.Spec.Workspace.Scratch {
				base = taskBase
			}
			reqs[pos] = api.TaskRequest{
				ID: id, Title: title, Role: t.Role, Stage: t.Stage, Track: track, Isolated: t.Isolated, Hold: t.Hold,
				Harness: t.Harness, Model: t.Model, Effort: t.Effort, Prompt: t.Task,
				From: stripRunPrefixes(v.Run.ID, t.From), FromConflict: t.FromConflict,
				Ref: stripRunPrefixes(v.Run.ID, t.Ref), OptionalRef: stripRunPrefixes(v.Run.ID, t.OptionalRef), Base: base,
				DiffBase: t.DiffBase, DiffInputs: slices.Clone(diffCache[t.DiffBase]), InputFiles: slices.Clone(taskInputFiles[idx]),
				ReadOnly: t.ReadOnly, SkipChecks: t.SkipChecks, MaxChildren: t.MaxChildren,
				ChildRole: t.ChildRole, ChildResources: t.ChildResources,
				Resources: model.Resources{CPU: t.CPU, MemoryMiB: t.MemoryMiB, TimeoutSeconds: t.TimeoutSeconds},
				Placement: model.Placement{Node: model.NodeID(t.Node), Labels: t.Labels},
			}
		}
		declared, err = op.api.Declare(ctx, v.Run.ID, api.DeclareRequest{LeadHarness: s.LeadHarness(), Tasks: reqs, Key: key})
		rejected = declarationRejected(err)
		var ae *api.Error
		if try < spawnTries && hasGenerated && errors.As(err, &ae) && ae.Code == api.CodeConflict {
			if views, err = s.refreshSpawnViews(ctx, v.Run.ID); err != nil {
				return nil, s.serverErr(err)
			}
			continue
		}
		break
	}
	if err != nil {
		return nil, s.declareErr(err, "")
	}

	nv, err := s.finishDeclaration(ctx, op, selection, declared, len(order))
	if err != nil {
		return nil, err
	}
	s.fetchAnswers(ctx, []*api.RunView{nv})
	answers := s.answerTexts()
	now := s.now()
	agents := make([]Agent, len(order))
	for pos, idx := range order {
		agents[idx] = projectAgent(nv, nv.Run.Tasks[declared.Tasks[pos]], answers, op.actor, s.checkoutID, now, s.hints)
	}
	warnings := append(s.spawnWarnings(nv, op, selection.autoAttach), declared.Warnings...)
	if econ != nil {
		warnings = append(warnings, batchCapacityWarnings(resolveFlowSpecs(&nv.Run.Spec, r.Tasks), nodes, econ)...)
	}
	return &SpawnBatchResult{
		Run:      string(nv.Run.ID),
		Agents:   agents,
		Warnings: warnings,
	}, nil
}

func (s *Session) declarationKey(op opContext, key string) (string, error) {
	if key == "" {
		return "", nil
	}
	if s.attempt != nil {
		return "attempt/" + string(s.attempt.attempt) + "/" + key, nil
	}
	cid := op.clientID
	if cid == "" {
		var err error
		cid, err = s.ensureClientID()
		if err != nil {
			return "", err
		}
	}
	return "client/" + cid + "/" + key, nil
}

// A transport or internal error can leave the outcome unknown. Keep the
// membership in that case so a retry can recover an accepted declaration.
func declarationRejected(err error) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Authoritative && ae.Code != api.CodeInternal
}

func (s *Session) rollbackSpawnJoin(ctx context.Context, op opContext) error {
	if op.joinedRev == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, err := op.api.LeaveMember(ctx, op.run, op.memberID, api.LeaveMemberRequest{
		Reason: "declaration failed", ExpectedRev: op.joinedRev,
	})
	if err != nil {
		return fmt.Errorf("leaving provisional member %q in run %s: %w", op.memberID, op.run, s.serverErr(err))
	}
	return s.updateSessionCursors(func(c *cursors) {
		if b := c.RunMembers[op.run]; b.ID == op.memberID && b.ClientID == op.clientID {
			delete(c.RunMembers, op.run)
		}
	})
}

func (s *Session) finishDeclaration(ctx context.Context, op opContext, selection runSelection, declared *api.DeclareResponse, count int) (*api.RunView, error) {
	if len(declared.Tasks) != count {
		return nil, fmt.Errorf("run %s returned %d declared task IDs for %d tasks", op.run, len(declared.Tasks), count)
	}
	if err := s.updateSessionCursors(func(c *cursors) {
		for _, id := range declared.Tasks {
			c.markSpawned(op.run, id)
		}
		if s.attempt == nil {
			c.ActiveRun = op.run
		}
		if selection.autoAttach {
			c.JoinedRun = op.run
		}
	}); err != nil {
		return nil, fmt.Errorf("saving cursors after declaration in run %s: %w", op.run, err)
	}
	nv, err := op.api.Run(ctx, op.run, 0, 0)
	if err != nil {
		return nil, s.serverErr(err)
	}
	s.setView(nv)
	for _, id := range declared.Tasks {
		if nv.Run.Tasks[id] == nil {
			return nil, fmt.Errorf("declared task %q is missing from run %s", id, op.run)
		}
	}
	return nv, nil
}

func (s *Session) spawnWarnings(v *api.RunView, op opContext, autoAttach bool) []string {
	var warnings []string
	if autoAttach {
		warnings = append(warnings, fmt.Sprintf("attached to existing repo run %s (lead: %s); pass new_run: true for an isolated run",
			v.Run.ID, v.Run.Primary))
	}
	if member := v.Run.Members[op.memberID]; member.Active() {
		if len(member.Scope) == 0 && (autoAttach || slices.ContainsFunc(v.Run.MemberOrder, func(id string) bool {
			return id != member.ID && v.Run.Members[id].Active()
		})) {
			warnings = append(warnings, "scope overlap was unevaluated because you have no declared scope. Use join_run(focus, scope) to record it.")
		}
		overlaps, _ := v.Run.ScopeOverlaps(member.ID, member.Scope)
		for _, ov := range overlaps {
			warnings = append(warnings, fmt.Sprintf("scope overlaps with %s (%s): %s", ov.With, ov.Kind, strings.Join(ov.Paths, ", ")))
		}
	}
	return warnings
}

// refreshSpawnViews keeps the selected run in view for ID allocation even
// when it was explicitly targeted from another checkout.
func (s *Session) refreshSpawnViews(ctx context.Context, run model.RunID) ([]*api.RunView, error) {
	views, err := s.refreshAllowEmpty(ctx)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(views, func(v *api.RunView) bool { return v.Run.ID == run }) {
		return views, nil
	}
	v, err := s.findRun(ctx, views, run)
	if err != nil {
		return nil, err
	}
	return append(views, v), nil
}

func validateTaskSpecInput(id, task, harness, diffBase string, from []string) error {
	if strings.TrimSpace(task) == "" {
		return errors.New("the task is empty: say what the agent should do")
	}
	if id != "" && !model.ValidName(id) {
		return fmt.Errorf("id %q is not a valid name: use lowercase letters, digits, '.', '_' and '-' (or leave it out)", id)
	}
	if id != "" && model.ReservedTaskID(model.TaskID(id)) {
		return fmt.Errorf("id %q is reserved for addressing messages; pick another", id)
	}
	if harness != "" && !knownHarness(harness) {
		return fmt.Errorf("harness %q is not one of claude, codex, agy, pi", harness)
	}
	if diffBase != "" && len(from) > 0 {
		return errors.New("diff_base cannot be combined with from (agents with from already see merged inputs in /workspace)")
	}
	return nil
}

// topoSortBatch orders batch task indices so intra-batch dependencies precede
// dependents, preserving original relative order among ready tasks.
func topoSortBatch(tasks []BatchTaskSpec, inBatch map[string]int) ([]int, error) {
	n := len(tasks)
	inDeg := make([]int, n)
	adj := make([][]int, n)
	for i, t := range tasks {
		seenDep := map[int]bool{}
		for _, d := range slices.Concat(t.From, t.Ref, t.OptionalRef) {
			j, ok := inBatch[d]
			if !ok {
				continue
			}
			if j == i {
				return nil, fmt.Errorf("tasks[%d] (%s): cannot depend on itself", i, t.ID)
			}
			if !seenDep[j] {
				seenDep[j] = true
				adj[j] = append(adj[j], i)
				inDeg[i]++
			}
		}
	}
	order := make([]int, 0, n)
	done := make([]bool, n)
	for len(order) < n {
		next := -1
		for i := 0; i < n; i++ {
			if !done[i] && inDeg[i] == 0 {
				next = i
				break
			}
		}
		if next < 0 {
			var cyc []string
			for i := 0; i < n; i++ {
				if !done[i] {
					label := tasks[i].ID
					if label == "" {
						label = fmt.Sprintf("tasks[%d]", i)
					}
					cyc = append(cyc, label)
				}
			}
			return nil, fmt.Errorf("cycle in batch dependencies involving %s", strings.Join(cyc, ", "))
		}
		done[next] = true
		order = append(order, next)
		for _, dep := range adj[next] {
			inDeg[dep]--
		}
	}
	return order, nil
}

const maxInputFileBytes = 16 << 20

// prepareInputFiles reads host files (PATH or DEST=PATH), uploads each as a
// content-addressed artifact, and returns model.File descriptors mounted
// read-only under /inputs/_files/<DEST>.
func (s *Session) prepareInputFiles(ctx context.Context, specs []string, cache map[string]model.File) ([]model.File, error) {
	if s.attempt != nil {
		return nil, errors.New("input_files is only supported for Lead-declared tasks")
	}
	out := make([]model.File, 0, len(specs))
	seen := make(map[string]struct{}, len(specs))
	for _, raw := range specs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil, errors.New("input_files entry is empty")
		}
		var dest, src string
		if before, after, ok := strings.Cut(raw, "="); ok {
			dest = strings.TrimSpace(before)
			src = strings.TrimSpace(after)
			if dest == "" || src == "" {
				return nil, fmt.Errorf("invalid input_files entry %q: use PATH or DEST=PATH", raw)
			}
		} else {
			src = raw
		}
		absSrc := src
		if !filepath.IsAbs(absSrc) {
			absSrc = filepath.Join(s.dir, absSrc)
		}
		absSrc = filepath.Clean(absSrc)
		if dest == "" {
			dest = filepath.Base(absSrc)
		}
		dest = path.Clean(filepath.ToSlash(dest))
		if !model.ValidRelPath(dest) {
			return nil, fmt.Errorf("input_files destination %q is not a safe relative path", dest)
		}
		if _, dup := seen[dest]; dup {
			return nil, fmt.Errorf("duplicate input_files destination %q", dest)
		}
		seen[dest] = struct{}{}

		if cache != nil {
			if cached, ok := cache[absSrc]; ok {
				f := cached
				f.Path = dest
				out = append(out, f)
				continue
			}
		}
		info, err := os.Stat(absSrc)
		if err != nil {
			return nil, fmt.Errorf("input_files %q: %w", src, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("input_files %q must be a regular file", src)
		}
		if info.Size() > maxInputFileBytes {
			return nil, fmt.Errorf("input_files %q is %d bytes (max %d)", src, info.Size(), maxInputFileBytes)
		}
		data, err := os.ReadFile(absSrc)
		if err != nil {
			return nil, fmt.Errorf("reading input_files %q: %w", src, err)
		}
		sum := sha256.Sum256(data)
		d := model.Digest(hex.EncodeToString(sum[:]))
		if err := s.api.PutArtifact(ctx, d, bytes.NewReader(data)); err != nil {
			return nil, fmt.Errorf("uploading input_files %q: %w", dest, s.serverErr(err))
		}
		f := model.File{Path: dest, Digest: d, Size: int64(len(data))}
		if cache != nil {
			cache[absSrc] = f
		}
		out = append(out, f)
	}
	return out, nil
}

// prepareDiffInputs resolves diffBase against effectiveBase, generates
// diff.patch and changed_files.txt, uploads both as artifacts, and returns the
// model.File references to mount under /inputs/_diff/.
func (s *Session) prepareDiffInputs(ctx context.Context, st *repo.Store, v *api.RunView, effectiveBase model.Base, diffBase string) ([]model.File, error) {
	if s.attempt != nil {
		return nil, errors.New("diff_base is only supported for Lead-declared tasks")
	}
	if v.Run.Spec.Workspace.Scratch || s.root == "" {
		return nil, errors.New("diff_base requires a repository checkout and cannot be used in scratch runs")
	}
	if st == nil {
		var err error
		if st, err = s.snapshotStore(ctx); err != nil {
			return nil, err
		}
	}
	ensureCommit := func(c model.GitHash) error {
		if have, err := st.Has(ctx, c); err == nil && len(have) == 1 {
			return nil
		}
		return st.Fetch(ctx, s.api, c)
	}
	if err := ensureCommit(effectiveBase.Commit); err != nil {
		return nil, fmt.Errorf("fetching task base commit for diff_base: %w", s.serverErr(err))
	}

	var fromTree model.GitHash
	var altObjects string
	if diffBase == "run_base" {
		if err := ensureCommit(v.Run.Base.Commit); err != nil {
			return nil, fmt.Errorf("fetching run base commit for diff_base: %w", s.serverErr(err))
		}
		fromTree = v.Run.Base.Tree
	} else {
		var err error
		fromTree, altObjects, err = repo.ResolveTree(ctx, s.root, diffBase)
		if err != nil {
			return nil, fmt.Errorf("resolving diff_base %q: %w", diffBase, err)
		}
	}

	patch, changedFiles, _, err := st.DiffTrees(ctx, altObjects, fromTree, effectiveBase.Tree, repo.DefaultMaxDiffBytes)
	if err != nil {
		return nil, fmt.Errorf("computing diff against %q: %w", diffBase, err)
	}
	if len(patch) == 0 && len(changedFiles) == 0 {
		patch = []byte(fmt.Sprintf("# no changes between %s and workspace base\n", diffBase))
	}

	upload := func(name string, data []byte) (model.File, error) {
		sum := sha256.Sum256(data)
		d := model.Digest(hex.EncodeToString(sum[:]))
		if err := s.api.PutArtifact(ctx, d, bytes.NewReader(data)); err != nil {
			return model.File{}, fmt.Errorf("uploading %s: %w", name, s.serverErr(err))
		}
		return model.File{Path: name, Digest: d, Size: int64(len(data))}, nil
	}
	fPatch, err := upload("diff.patch", patch)
	if err != nil {
		return nil, err
	}
	fFiles, err := upload("changed_files.txt", changedFiles)
	if err != nil {
		return nil, err
	}
	return []model.File{fPatch, fFiles}, nil
}

// checkDependency adds surface-specific recovery steps to the server's
// admission rule for both new agents and updates to existing agents.
func (s *Session) checkDependency(run *model.Run, consumer, src *model.Task, from bool) error {
	err := run.CheckNewInput(consumer, src, from)
	if err == nil {
		return nil
	}
	if errors.Is(err, model.ErrInvalid) || src.State == model.StateDone || src.Accepted != nil {
		return errors.New(model.Reason(err))
	}
	if dep, ok := run.DeadDependency(src); ok {
		return fmt.Errorf("%s %s", src.Spec.ID, s.hints.unblock(run, src, dep))
	}
	relation := "referencing"
	if from {
		relation = "built on"
	}
	return fmt.Errorf("%s, so an agent %s it could never start; %s", model.Reason(err), relation, s.redo(run, src, from))
}

// redo is the way on from an agent that ended without a result: run it
// again, promote its partial output, or (cancelled) start afresh.
func (s *Session) redo(run *model.Run, t *model.Task, needCommit bool) string {
	id := string(t.Spec.ID)
	if options := s.hints.recovery(run, t, needCommit); len(options) > 0 {
		return "see " + s.hints.inspect(id, "log") + ", then " + strings.Join(options, " or ")
	}
	return "spawn a fresh agent with what " + s.hints.inspect(id, "log") + " shows"
}

// nextIDWith picks the next free generated id above every generated id in views
// and reserved: a<N> for the Lead, <caller>.<N> for an agent (bounding the
// parent prefix so 62-63 char parent IDs cannot exceed ValidName's 64-byte cap).
func (s *Session) nextIDWith(views []*api.RunView, reserved map[model.TaskID]bool) model.TaskID {
	prefix := "a"
	if s.attempt != nil {
		p := string(s.attempt.task)
		if len(p) > maxParentPrefix {
			p = p[:maxParentPrefix]
		}
		prefix = p + "."
	}
	n := 0
	used := map[model.TaskID]bool{}
	for id := range reserved {
		used[id] = true
		if rest, ok := strings.CutPrefix(string(id), prefix); ok {
			if k, err := strconv.Atoi(rest); err == nil && k > n {
				n = k
			}
		}
	}
	for _, v := range views {
		for id := range v.Run.Tasks {
			used[id] = true
			if rest, ok := strings.CutPrefix(string(id), prefix); ok {
				if k, err := strconv.Atoi(rest); err == nil && k > n {
					n = k
				}
			}
		}
	}
	for {
		n++
		id := model.TaskID(prefix + strconv.Itoa(n))
		if !used[id] && model.ValidName(string(id)) {
			return id
		}
	}
}

// declareErr turns the server's refusal of a declaration into advice.
func (s *Session) declareErr(err error, id model.TaskID) error {
	var ae *api.Error
	if !errors.As(err, &ae) {
		return s.serverErr(err)
	}
	switch ae.Code {
	case api.CodeBudget:
		if s.attempt != nil {
			return fmt.Errorf("over budget: %s; an agent cannot raise its budget, so do this part yourself", ae.Message)
		}
		return fmt.Errorf("over budget: %s; raise it under [policy] in swarm.toml (or pass max_tasks with new_run)", ae.Message)
	case api.CodeClosed:
		return fmt.Errorf("the run is closed (%s); start the agent from the working tree instead", ae.Message)
	case api.CodeForbidden:
		return fmt.Errorf("not allowed: %s", ae.Message)
	case api.CodeConflict:
		if id != "" && strings.Contains(ae.Message, string(id)) {
			return fmt.Errorf("this session already has an agent %s (%s); pick another id, or leave it out to get a fresh one", id, ae.Message)
		}
	}
	return err
}

// titleOf is the task's first non-empty line, cut to titleLen.
func titleOf(task string) string {
	t := firstLine(task)
	if utf8.RuneCountInString(t) > titleLen {
		t = string([]rune(t)[:titleLen-1]) + "…"
	}
	return t
}

func taskIDs(ids []string) []model.TaskID {
	if len(ids) == 0 {
		return nil
	}
	out := make([]model.TaskID, len(ids))
	for i, id := range ids {
		out[i] = model.TaskID(id)
	}
	return out
}

// stripRunPrefixes removes a matching "<run>/" qualifier from dependency ids.
func stripRunPrefixes(run model.RunID, ids []string) []model.TaskID {
	if len(ids) == 0 {
		return nil
	}
	prefix := string(run) + "/"
	out := make([]model.TaskID, len(ids))
	for i, id := range ids {
		out[i] = model.TaskID(strings.TrimPrefix(id, prefix))
	}
	return out
}

func knownHarness(name string) bool {
	// fake is the test harness; a node offers it only when told to.
	return name == "fake" || config.ValidHarness(name)
}

func taskIsReadOnly(roles map[string]model.RoleSpec, explicit *bool, role string) bool {
	if explicit != nil {
		return *explicit
	}
	if role != "" {
		if rs, ok := roles[role]; ok && rs.ReadOnly != nil {
			return *rs.ReadOnly
		}
	}
	return false
}

func batchIsReadOnly(roles map[string]model.RoleSpec, tasks []BatchTaskSpec) bool {
	for _, t := range tasks {
		if !taskIsReadOnly(roles, t.ReadOnly, t.Role) {
			return false
		}
	}
	return true
}
