package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Idempotency keys are namespaced by operation so that one client key cannot
// collide with another kind of write.
const runKeyPrefix = "run/"

func declareKey(key string, i int) string {
	if key == "" {
		return ""
	}
	return fmt.Sprintf("declare/%s/%d", key, i)
}

func messageKey(actor, key string) string {
	if key == "" {
		return ""
	}
	return "message/" + actor + "/" + key
}

type resolvedCaller struct {
	task    model.TaskID
	attempt model.AttemptID
	member  *model.Member
}

func (rc resolvedCaller) actor() string {
	switch {
	case rc.task != "":
		return model.ActorTask(rc.task)
	case rc.member != nil:
		return model.ActorMember(rc.member.ID)
	default:
		return model.ActorLead
	}
}

func (rc resolvedCaller) sender() string {
	switch {
	case rc.task != "":
		return string(rc.task)
	case rc.member != nil:
		return model.ActorMember(rc.member.ID)
	default:
		return model.AddrLead
	}
}

func (rc resolvedCaller) authorize(run *model.Run, act Action, target model.TaskID) error {
	return Authorize(run, rc.task, act, target)
}

// CreateRun starts a run. A key already used by an open run returns that run.
func (e *Engine) CreateRun(req api.CreateRunRequest) (model.RunID, error) {
	if e.cfg.HasCommit != nil && req.Base.Commit.Valid() && !e.cfg.HasCommit(req.Base.Commit) {
		return "", conflict("base commit %s is not in the object store; upload it first", req.Base.Commit)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if id, ok := e.runKeys[req.Key]; ok && req.Key != "" {
		return id, nil
	}
	id := newRunID(e.now())
	for e.runs[id] != nil || e.skipped[id] {
		id = newRunID(e.now())
	}
	rs := newRunState(id, new(model.Run))
	evActor := model.ActorLead
	if req.Primary != nil {
		evActor = model.ActorMember(req.Primary.ID)
	}
	ev := model.Event{Actor: evActor, Body: &model.RunCreated{Run: id, Spec: req.Spec, Base: req.Base, Primary: req.Primary}}
	if req.Key != "" {
		ev.Key = runKeyPrefix + req.Key
	}
	if _, err := e.append(rs, ev); err != nil {
		return "", apiError(err)
	}
	if req.Primary != nil {
		rs.touchMember(req.Primary.ID, e.now())
	}
	e.add(rs)
	e.commit()
	return id, nil
}

// CloseRun closes an open run. Without Force, any
// non-terminal task, active attempt, or other non-stale active member causes a
// 409 Conflict.
func (e *Engine) CloseRun(run model.RunID, c Caller, req api.CloseRunRequest) (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return 0, err
	}
	if err := rc.authorize(rs.run, ActCloseRun, ""); err != nil {
		return 0, err
	}
	if rs.run.Status == model.StatusClosed {
		return 0, apiError(model.ErrClosed)
	}
	if !req.Force {
		now := e.now()
		for _, m := range rs.run.ActiveMembers() {
			if rc.member != nil && m.ID == rc.member.ID {
				continue
			}
			if !rs.memberStale(m, now) {
				return 0, conflict("run %s still has active member %q (%s); coordinate with them, remove them, or close with force", run, m.ID, m.Status)
			}
		}
		for _, id := range rs.run.Order {
			t := rs.run.Tasks[id]
			if !t.State.Terminal() {
				return 0, conflict("run %s has non-terminal task %s (%s); wait for it, cancel it, or close with force", run, id, t.State)
			}
			for _, a := range t.ActiveAttempts() {
				if a.Lost == nil {
					return 0, conflict("run %s has active attempt %s on task %s; wait for it or close with force", run, a.ID, id)
				}
			}
		}
	}
	return e.write(rs, model.Event{Actor: rc.actor(), Body: &model.RunClosed{Reason: req.Reason}})
}

// writer resolves a run mutation. A replaced attempt may still submit records,
// but no longer directs tasks or sends messages. Runs with registered members
// require valid active (Swarm-Member, Swarm-Client) credentials on external
// mutations.
func (e *Engine) writer(id model.RunID, c Caller) (*runState, resolvedCaller, error) {
	if c.Attempt != "" && (c.Member != "" || c.ClientID != "") {
		return nil, resolvedCaller{}, forbidden("contradictory attempt and member caller headers")
	}
	rs := e.runs[id]
	if rs == nil {
		return nil, resolvedCaller{}, notFound("no run %s", id)
	}
	if c.Attempt != "" {
		a := rs.run.Attempt(c.Attempt)
		if a == nil {
			return nil, resolvedCaller{}, forbidden("attempt %s is not part of run %s", c.Attempt, id)
		}
		if !a.Active() {
			return nil, resolvedCaller{}, forbidden("attempt %s has finished", c.Attempt)
		}
		if a.Lost != nil || rs.run.Tasks[a.Task].Current() != a || MustStop(rs.run, a) {
			return nil, resolvedCaller{}, conflict("attempt %s no longer controls task %s", c.Attempt, a.Task)
		}
		return rs, resolvedCaller{task: a.Task, attempt: a.ID}, nil
	}
	if c.Member != "" {
		m := rs.run.Members[c.Member]
		if m == nil || !m.Active() {
			return nil, resolvedCaller{}, forbidden("member %q is not active in run %s; call join_run first", c.Member, id)
		}
		if c.ClientID == "" || m.ClientID != c.ClientID {
			return nil, resolvedCaller{}, forbidden("member %q belongs to another session; rejoin or verify Swarm-Client", c.Member)
		}
		rs.touchMember(m.ID, e.now())
		return rs, resolvedCaller{member: m}, nil
	}
	if len(rs.run.Members) > 0 {
		return nil, resolvedCaller{}, forbidden("run %s requires a joined member; call join_run first", id)
	}
	return rs, resolvedCaller{}, nil
}

// Authorize checks a call the engine does not otherwise judge: reads, and
// routes outside a run (creating runs, node routes, bundle uploads). run may
// be empty for those.
func (e *Engine) Authorize(run model.RunID, c Caller, act Action) error {
	if c.Attempt != "" && (c.Member != "" || c.ClientID != "") {
		return forbidden("contradictory attempt and member caller headers")
	}
	if c.Attempt == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, a := e.attempt(c.Attempt)
	if a == nil {
		return forbidden("unknown attempt %s", c.Attempt)
	}
	if run != "" && run != rs.id {
		return forbidden("attempt %s belongs to run %s", c.Attempt, rs.id)
	}
	return Authorize(rs.run, a.Task, act, "")
}

// write appends one event for a caller and commits.
func (e *Engine) write(rs *runState, ev model.Event) (uint64, error) {
	seq, err := e.append(rs, ev)
	e.commit()
	return seq, apiError(err)
}

// Declare declares tasks, all or none. The parent is the caller's task.
func (e *Engine) Declare(run model.RunID, c Caller, req api.DeclareRequest) (api.DeclareResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return api.DeclareResponse{}, err
	}
	if err := rc.authorize(rs.run, ActDeclare, ""); err != nil {
		return api.DeclareResponse{}, err
	}
	if len(req.Tasks) == 0 {
		return api.DeclareResponse{}, invalidf("no tasks to declare")
	}

	choice, err := e.resolveBatchDefault(rs, rc.task, req)
	if err != nil {
		return api.DeclareResponse{}, err
	}
	defaults := rs.run.Spec
	if choice.Harness != "" {
		defaults.Defaults.Harness = choice.Harness
	}
	// Allocate a unique server-atomic default track for unnamed multi-task
	// Lead batches so concurrent batches never collide on client-side Seq.
	var defaultBatchTrack string
	if rc.task == "" {
		untrackedAgents := 0
		for _, tr := range req.Tasks {
			if (tr.Kind == "" || tr.Kind == model.KindAgent) && tr.Track == "" {
				untrackedAgents++
			}
		}
		if untrackedAgents >= 2 {
			defaultBatchTrack = fmt.Sprintf("w-%d", rs.run.Seq+1)
		}
	}

	// Track effective bases for tasks declared earlier in the same batch so
	// downstream batch entries inherit checkpoint bases atomically.
	batchBases := make(map[model.TaskID]model.Base, len(req.Tasks))
	effectiveBase := func(id model.TaskID) (model.Base, bool) {
		if t := rs.run.Tasks[id]; t != nil {
			return rs.run.EffectiveBase(t), true
		}
		b, ok := batchBases[id]
		return b, ok
	}

	var evs []model.Event
	resp := api.DeclareResponse{Tasks: make([]model.TaskID, len(req.Tasks))}
	for i, tr := range req.Tasks {
		if defaultBatchTrack != "" && (tr.Kind == "" || tr.Kind == model.KindAgent) && tr.Track == "" {
			tr.Track = defaultBatchTrack
		}
		key := declareKey(req.Key, i)
		if seq, ok := rs.keys[key]; ok && key != "" {
			prev := rs.events[seq-1].Body.(*model.TaskDeclared).Spec
			resp.Tasks[i] = prev.ID
			resp.Seq = max(resp.Seq, seq)
			if prev.Base != nil {
				batchBases[prev.ID] = *prev.Base
			} else {
				batchBases[prev.ID] = rs.run.Base
			}
			if w := e.offlineWarning(rs.run, &prev); w != "" {
				resp.Warnings = append(resp.Warnings, w)
			}
			continue
		}
		if err := e.validateTaskBase(tr); err != nil {
			return api.DeclareResponse{}, err
		}
		if tr.Role != "" {
			if _, ok := rs.run.Spec.Roles[tr.Role]; !ok {
				return api.DeclareResponse{}, invalidf("task %s: unknown role %q", tr.ID, tr.Role)
			}
		}
		if tr.ChildRole != "" {
			if _, ok := rs.run.Spec.Roles[tr.ChildRole]; !ok {
				return api.DeclareResponse{}, invalidf("task %s: unknown child_role %q", tr.ID, tr.ChildRole)
			}
		}
		raw := taskSpec(tr, rc.task)
		var parentSpec *model.TaskSpec
		if rc.task != "" {
			if pt := rs.run.Tasks[rc.task]; pt != nil {
				parentSpec = &pt.Spec
				raw = model.ApplyChildDefaults(parentSpec, raw)
			}
		}
		if err := checkNewInputs(rs.run, nil, &raw); err != nil {
			return api.DeclareResponse{}, err
		}
		if len(raw.From) > 0 {
			inherited, err := sharedFromBase(rs.run.Base, raw.ID, raw.From, effectiveBase)
			if err != nil {
				return api.DeclareResponse{}, err
			}
			raw.Base = inherited
		} else if raw.Base != nil && sameBase(*raw.Base, rs.run.Base) {
			raw.Base = nil
		}
		spec := model.ResolveTaskWith(&defaults, raw, model.ResolveOptions{
			ReadOnly:    tr.ReadOnly,
			MaxChildren: tr.MaxChildren,
		})
		if parentSpec != nil {
			spec = model.PropagateChildDefaults(parentSpec, spec)
		}
		if why := e.unrunnable(rs.run, &spec); why != "" {
			return api.DeclareResponse{}, invalidf("%s", why)
		}
		if w := e.offlineWarning(rs.run, &spec); w != "" {
			resp.Warnings = append(resp.Warnings, w)
		}
		if spec.Base != nil {
			batchBases[spec.ID] = *spec.Base
		} else {
			batchBases[spec.ID] = rs.run.Base
		}
		body := &model.TaskDeclared{Spec: spec}
		if choice.Reason != "" && defaults.NeedsWorker(raw) {
			body.DefaultReason = choice.Reason
			choice.Reason = ""
		}
		evs = append(evs, model.Event{Actor: rc.actor(), Key: key, Body: body})
		resp.Tasks[i] = spec.ID
	}
	if len(evs) == 0 {
		return resp, nil
	}
	seq, err := e.appendBatch(rs, evs)
	if err != nil {
		return api.DeclareResponse{}, apiError(err)
	}
	resp.Seq = max(resp.Seq, seq)
	e.commit()
	return resp, nil
}

func sameBase(a, b model.Base) bool {
	return a.Commit == b.Commit && a.Tree == b.Tree
}

// Recheck the client's preflight under the writer lock. Inputs declared
// earlier in this batch are still unstarted. The fold validates their IDs.
func checkNewInputs(run *model.Run, consumer *model.Task, spec *model.TaskSpec) error {
	for i, ids := range [][]model.TaskID{spec.From, spec.Ref} {
		for _, id := range ids {
			if src := run.Task(id); src != nil {
				if err := run.CheckNewInput(consumer, src, i == 0); err != nil {
					return apiError(err)
				}
			}
		}
	}
	return nil
}

func sharedFromBase(runBase model.Base, id model.TaskID, from []model.TaskID, lookup func(model.TaskID) (model.Base, bool)) (*model.Base, error) {
	first, ok := lookup(from[0])
	if !ok {
		return nil, nil // unknown dep will be caught by model.checkDeclare/checkUpdate
	}
	for _, d := range from[1:] {
		b, ok := lookup(d)
		if !ok {
			return nil, nil
		}
		if !sameBase(first, b) {
			return nil, invalidf("task %s: from inputs %s and %s have different base snapshots (%s vs %s); cross-worktree or post-apply inputs with divergent bases cannot be merged via from (use ref, or spawn from one input instead)",
				id, from[0], d, first.Commit, b.Commit)
		}
	}
	if sameBase(first, runBase) {
		return nil, nil
	}
	b := first
	return &b, nil
}

// TaskPrompt returns a task's current prompt digest after verifying caller
// authorization and expectedRev, so httpapi can construct PromptAppend safely.
func (e *Engine) TaskPrompt(run model.RunID, c Caller, task model.TaskID, act Action, expectedRev uint64) (model.Digest, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return "", err
	}
	if err := rc.authorize(rs.run, act, task); err != nil {
		return "", err
	}
	t := rs.run.Task(task)
	if t == nil {
		return "", notFound("no task %s in run %s", task, run)
	}
	if t.Spec.Kind != model.KindAgent {
		return "", invalidf("task %s is not an agent task", task)
	}
	if expectedRev != t.SpecRev {
		return "", conflict("task %s is at spec_rev %d, not %d; refresh and retry", task, t.SpecRev, expectedRev)
	}
	return t.Spec.Prompt, nil
}

// UpdateTask updates an unstarted agent task in place (prompt, role, model,
// resources, placement, dependencies, or hold gate).
func (e *Engine) UpdateTask(run model.RunID, c Caller, task model.TaskID, req api.UpdateTaskRequest) (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return 0, err
	}
	if err := rc.authorize(rs.run, ActUpdate, task); err != nil {
		return 0, err
	}
	t := rs.run.Task(task)
	if t == nil {
		return 0, notFound("no task %s in run %s", task, run)
	}
	if t.Spec.Kind != model.KindAgent {
		return 0, conflict("task %s is not an agent task", task)
	}
	if t.State.Terminal() || t.Accepted != nil {
		return 0, conflict("task %s is %s", task, t.State)
	}
	var retirePending model.AttemptID
	if t.HasStartedAttempt() {
		return 0, conflict("task %s already has attempts; use retry to override and re-run", task)
	}
	if cur := t.GoverningAttempt(); cur != nil {
		if t.State == model.StatePending && cur.Phase == model.PhaseCreated && cur.Node == "" {
			retirePending = cur.ID
		} else {
			return 0, conflict("task %s already has attempts; use retry to override and re-run", task)
		}
	}
	for p := t.Spec.Parent; p != ""; {
		pt := rs.run.Tasks[p]
		if pt == nil {
			break
		}
		if pt.State.Terminal() {
			return 0, conflict("task %s: ancestor %s is %s", task, p, pt.State)
		}
		p = pt.Spec.Parent
	}
	if req.ExpectedRev != t.SpecRev {
		return 0, conflict("task %s is at spec_rev %d, not %d; refresh and retry", task, t.SpecRev, req.ExpectedRev)
	}
	spec, err := e.applyUpdateSpec(rs.run, rc.task, t, req)
	if err != nil {
		return 0, err
	}
	if t.Spec.Parent != "" && t.Spec.MaxChildren == 0 && spec.MaxChildren > 0 && req.ChildRole == nil {
		if pt := rs.run.Tasks[t.Spec.Parent]; pt != nil {
			spec = model.PropagateChildDefaults(&pt.Spec, spec)
		}
	}
	if err := checkNewInputs(rs.run, t, &spec); err != nil {
		return 0, err
	}
	if consumer, anc := rs.run.UpdateViolatesLiveAncestor(task, spec.From, spec.Ref, spec.OptionalRef); anc != "" {
		if consumer == task {
			return 0, invalidf("task %s: cannot depend on live ancestor %s", task, anc)
		}
		return 0, invalidf("task %s: updating dependencies would cause %s to depend on live ancestor %s", task, consumer, anc)
	}
	reason, err := e.resolveEditedDefault(rs.run, req.LeadHarness, &spec)
	if err != nil {
		return 0, err
	}
	if why := e.unrunnable(rs.run, &spec); why != "" {
		return 0, invalidf("%s", why)
	}
	if retirePending != "" {
		evs := []model.Event{
			{Actor: rc.actor(), Body: &model.AttemptFinished{Attempt: retirePending, Outcome: model.OutcomeStopped}},
			{Actor: rc.actor(), Body: &model.TaskUpdated{Task: task, Spec: spec, DefaultReason: reason}},
		}
		seq, err := e.appendBatch(rs, evs)
		if err != nil {
			return 0, apiError(err)
		}
		e.commit()
		return seq, nil
	}
	return e.write(rs, model.Event{Actor: rc.actor(), Body: &model.TaskUpdated{Task: task, Spec: spec, DefaultReason: reason}})
}

func (e *Engine) applyUpdateSpec(run *model.Run, caller model.TaskID, t *model.Task, req api.UpdateTaskRequest) (model.TaskSpec, error) {
	cur := t.Spec.Clone()
	next, err := applyRoleHarnessOverrides(run, cur, specOverrides{
		Role:           req.Role,
		Harness:        req.Harness,
		Model:          req.Model,
		Effort:         req.Effort,
		Prompt:         req.Prompt,
		PromptSHA:      req.PromptSHA,
		FromConflict:   req.FromConflict,
		MaxChildren:    req.MaxChildren,
		ChildRole:      req.ChildRole,
		ChildResources: req.ChildResources,
		Resources:      req.Resources,
		Placement:      req.Placement,
	}, true)
	if err != nil {
		return model.TaskSpec{}, err
	}
	if req.Title != nil {
		next.Title = *req.Title
	}
	if req.Stage != nil {
		next.Stage = *req.Stage
	}
	if req.Hold != nil {
		next.Hold = *req.Hold
	}
	if req.Ref != nil {
		next.Ref = slices.Clone(*req.Ref)
	}
	if req.OptionalRef != nil {
		next.OptionalRef = slices.Clone(*req.OptionalRef)
	}
	if req.DiffBase != nil {
		next.DiffBase = *req.DiffBase
	}
	if req.DiffInputs != nil {
		next.DiffInputs = slices.Clone(*req.DiffInputs)
	}
	if req.From != nil {
		newFrom := slices.Clone(*req.From)
		if len(cur.From) > 0 && len(newFrom) == 0 {
			if caller != "" || req.Base == nil {
				return model.TaskSpec{}, invalidf("task %s: clearing from requires an explicit replacement base snapshot from the Lead", cur.ID)
			}
			if err := e.validateBaseSnapshot(req.Base); err != nil {
				return model.TaskSpec{}, err
			}
			next.From = nil
			if sameBase(*req.Base, run.Base) {
				next.Base = nil
			} else {
				b := *req.Base
				next.Base = &b
			}
		} else if len(newFrom) > 0 {
			if req.Base != nil {
				return model.TaskSpec{}, invalidf("task %s: base and from cannot both be set", cur.ID)
			}
			inherited, err := sharedFromBase(run.Base, cur.ID, newFrom, func(id model.TaskID) (model.Base, bool) {
				dt := run.Tasks[id]
				if dt == nil {
					return model.Base{}, false
				}
				return run.EffectiveBase(dt), true
			})
			if err != nil {
				return model.TaskSpec{}, err
			}
			next.From = newFrom
			next.Base = inherited
		} else {
			next.From = nil
			if req.Base != nil {
				if caller != "" {
					return model.TaskSpec{}, invalidf("task %s: only the Lead may replace base directly", cur.ID)
				}
				if err := e.validateBaseSnapshot(req.Base); err != nil {
					return model.TaskSpec{}, err
				}
				if sameBase(*req.Base, run.Base) {
					next.Base = nil
				} else {
					b := *req.Base
					next.Base = &b
				}
			}
		}
	} else if req.Base != nil {
		if caller != "" {
			return model.TaskSpec{}, invalidf("task %s: only the Lead may replace base directly", cur.ID)
		}
		if len(next.From) > 0 {
			return model.TaskSpec{}, invalidf("task %s: base and from cannot both be set", cur.ID)
		}
		if err := e.validateBaseSnapshot(req.Base); err != nil {
			return model.TaskSpec{}, err
		}
		if sameBase(*req.Base, run.Base) {
			next.Base = nil
		} else {
			b := *req.Base
			next.Base = &b
		}
	}
	return next, nil
}

type specOverrides struct {
	Title          *string
	Role           *string
	Harness        *string
	Model          *string
	Effort         *string
	Prompt         *string
	PromptSHA      model.Digest
	FromConflict   *string
	MaxChildren    *int
	ChildRole      *string
	ChildResources *api.ResourcePatch
	Resources      *api.ResourcePatch
	Placement      *api.PlacementPatch
}

func applyRoleHarnessOverrides(run *model.Run, cur model.TaskSpec, ov specOverrides, allowMaxChildren bool) (model.TaskSpec, error) {
	next := cur.Clone()
	if ov.Title != nil {
		next.Title = *ov.Title
	}
	roleChanged := ov.Role != nil && *ov.Role != cur.Role
	if roleChanged {
		newRoleName := *ov.Role
		if newRoleName != "" {
			role, ok := run.Spec.Roles[newRoleName]
			if !ok {
				return model.TaskSpec{}, invalidf("task %s: unknown role %q", cur.ID, newRoleName)
			}
			if role.ReadOnly != nil && *role.ReadOnly != cur.ReadOnly {
				return model.TaskSpec{}, invalidf("task %s: role %q sets read_only=%v, conflicting with immutable read_only=%v",
					cur.ID, newRoleName, *role.ReadOnly, cur.ReadOnly)
			}
		}
		next.Role = newRoleName
		// Reset role-derived fields so the new role + run defaults take over cleanly.
		next.Harness = ""
		next.HarnessExplicit = false
		next.Model = ""
		next.Models = nil
		next.Effort = ""
		next.Resources = model.Resources{}
		next.Placement = model.Placement{}
		if allowMaxChildren {
			next.MaxChildren = 0
		}
	}
	harnessChanged := ov.Harness != nil && *ov.Harness != cur.Harness
	if ov.Harness != nil {
		next.Harness = *ov.Harness
		next.HarnessExplicit = next.Harness != ""
		if !roleChanged && harnessChanged {
			next.Model = ""
			next.Models = nil
			next.Effort = ""
			if cur.Role != "" {
				if role, ok := run.Spec.Roles[cur.Role]; ok && role.Harness != "" && role.Harness != *ov.Harness {
					next.Role = ""
				}
			}
		}
	}
	if ov.Model != nil {
		next.Model = *ov.Model
		next.Models = nil
	}
	if ov.Effort != nil {
		next.Effort = *ov.Effort
	}
	if ov.PromptSHA != "" {
		next.Prompt = ov.PromptSHA
	} else if ov.Prompt != nil {
		sum := sha256.Sum256([]byte(*ov.Prompt))
		next.Prompt = model.Digest(hex.EncodeToString(sum[:]))
	}
	if ov.FromConflict != nil {
		next.FromConflict = *ov.FromConflict
	}
	if ov.ChildRole != nil {
		if *ov.ChildRole != "" {
			if _, ok := run.Spec.Roles[*ov.ChildRole]; !ok {
				return model.TaskSpec{}, invalidf("task %s: unknown child_role %q", cur.ID, *ov.ChildRole)
			}
		}
		next.ChildRole = *ov.ChildRole
	}
	if ov.ChildResources != nil {
		if ov.ChildResources.CPU != nil {
			next.ChildResources.CPU = *ov.ChildResources.CPU
		}
		if ov.ChildResources.MemoryMiB != nil {
			next.ChildResources.MemoryMiB = *ov.ChildResources.MemoryMiB
		}
		if ov.ChildResources.PIDs != nil {
			next.ChildResources.PIDs = *ov.ChildResources.PIDs
		}
		if ov.ChildResources.TimeoutSeconds != nil {
			next.ChildResources.TimeoutSeconds = *ov.ChildResources.TimeoutSeconds
		}
	}
	if ov.Resources != nil {
		if ov.Resources.CPU != nil {
			next.Resources.CPU = *ov.Resources.CPU
		}
		if ov.Resources.MemoryMiB != nil {
			next.Resources.MemoryMiB = *ov.Resources.MemoryMiB
		}
		if ov.Resources.PIDs != nil {
			next.Resources.PIDs = *ov.Resources.PIDs
		}
		if ov.Resources.TimeoutSeconds != nil {
			next.Resources.TimeoutSeconds = *ov.Resources.TimeoutSeconds
		}
	}
	if ov.Placement != nil {
		if ov.Placement.Node != nil {
			next.Placement.Node = *ov.Placement.Node
		}
		if ov.Placement.Labels != nil {
			if len(*ov.Placement.Labels) == 0 {
				next.Placement.Labels = nil
			} else {
				next.Placement.Labels = maps.Clone(*ov.Placement.Labels)
			}
		}
	}
	ro := cur.ReadOnly
	opts := model.ResolveOptions{ReadOnly: &ro}
	if allowMaxChildren {
		if ov.MaxChildren != nil {
			v := *ov.MaxChildren
			opts.MaxChildren = &v
		} else if !roleChanged {
			v := cur.MaxChildren
			opts.MaxChildren = &v
		}
	} else {
		v := cur.MaxChildren
		opts.MaxChildren = &v
	}
	resolved := model.ResolveTaskWith(&run.Spec, next, opts)
	if resolved.MaxChildren == 0 {
		resolved.ChildRole = ""
		resolved.ChildResources = model.Resources{}
	}
	return resolved, nil
}

// unrunnable refuses at declaration a task that no registered node could
// ever take, so that it does not wait out the pending timeout for nothing.
// What changes later (a node leaving, a login expiring) is left to the
// unschedulable rule. Tasks the reconciler declares do not come this way.
func wantForSpec(run *model.Run, spec *model.TaskSpec) Want {
	return Want{
		Harness:   harnessOf(spec),
		Model:     spec.Model,
		Models:    spec.Models,
		Res:       spec.Resources,
		Placement: spec.Placement,
		Pin:       originPin(run),
	}
}

func (e *Engine) unrunnable(run *model.Run, spec *model.TaskSpec) string {
	w := wantForSpec(run, spec)
	now, lease := e.now(), e.cfg.timing().Lease
	return unrunnable(w, e.nodes, func(n *NodeState) bool { return n.Live(now, lease) })
}

func (e *Engine) offlineWarning(run *model.Run, spec *model.TaskSpec) string {
	if spec.Kind != model.KindAgent {
		return ""
	}
	w := wantForSpec(run, spec)
	now, lease := e.now(), e.cfg.timing().Lease
	why := offlineDeclarationWarning(w, e.nodes, now, func(n *NodeState) bool { return n.Live(now, lease) })
	if why == "" {
		return ""
	}
	if spec.Hold || len(spec.From) > 0 || len(spec.Ref) > 0 || len(spec.OptionalRef) > 0 {
		return fmt.Sprintf("task %s: %s (currently held/blocked; ensure it is online before running or retarget with update)", spec.ID, why)
	}
	return fmt.Sprintf("task %s: %s; it will stay pending until online or retargeted with update", spec.ID, why)
}

func (e *Engine) validateTaskBase(tr api.TaskRequest) error {
	if tr.Base == nil {
		return nil
	}
	if tr.Kind != "" && tr.Kind != model.KindAgent {
		return invalidf("base is only valid on agent tasks")
	}
	if len(tr.From) > 0 {
		return invalidf("base and from cannot both be set")
	}
	return e.validateBaseSnapshot(tr.Base)
}

func (e *Engine) validateBaseSnapshot(b *model.Base) error {
	if !b.Commit.Valid() || !b.Tree.Valid() {
		return invalidf("base commit and tree must be valid git hashes")
	}
	if b.Head != "" && !b.Head.Valid() {
		return invalidf("base head must be a valid git hash")
	}
	if e.cfg.HasCommit != nil && !e.cfg.HasCommit(b.Commit) {
		return conflict("base commit %s is not in the object store; upload it first", b.Commit)
	}
	return nil
}

func taskSpec(tr api.TaskRequest, parent model.TaskID) model.TaskSpec {
	prompt := tr.PromptSHA
	if prompt == "" && tr.Prompt != "" {
		sum := sha256.Sum256([]byte(tr.Prompt))
		prompt = model.Digest(hex.EncodeToString(sum[:]))
	}
	var base *model.Base
	if tr.Base != nil && tr.Base.Commit != "" && tr.Base.Tree != "" {
		b := *tr.Base
		base = &b
	}
	return model.TaskSpec{
		ID: tr.ID, Kind: tr.Kind, Title: tr.Title, Role: tr.Role, Track: tr.Track, Stage: tr.Stage,
		Isolated: tr.Isolated, Hold: tr.Hold,
		Parent: parent, Base: base, From: slices.Clone(tr.From), FromConflict: tr.FromConflict,
		Ref: slices.Clone(tr.Ref), OptionalRef: slices.Clone(tr.OptionalRef), DiffBase: tr.DiffBase, DiffInputs: slices.Clone(tr.DiffInputs), InputFiles: slices.Clone(tr.InputFiles),
		Harness: tr.Harness, HarnessExplicit: tr.Harness != "", Model: tr.Model, Effort: tr.Effort, Prompt: prompt, SkipChecks: tr.SkipChecks,
		ChildRole: tr.ChildRole, ChildResources: tr.ChildResources,
		Check: tr.Check, Command: tr.Command, Offline: tr.Offline != nil && *tr.Offline,
		Resources: tr.Resources, Placement: tr.Placement,
	}
}

// Cancel cancels a task; the reconciler cascades to its descendants and
// dependents.
func (e *Engine) Cancel(run model.RunID, c Caller, task model.TaskID, reason string) (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return 0, err
	}
	if err := rc.authorize(rs.run, ActCancel, task); err != nil {
		return 0, err
	}
	return e.write(rs, model.Event{Actor: rc.actor(), Body: &model.TaskCancelled{Task: task, Reason: reason}})
}

// Interrupt requests SIGINT delivery to active child tool subprocesses of
// task's running attempt without stopping the worker harness session itself.
func (e *Engine) Interrupt(run model.RunID, c Caller, task model.TaskID) (api.InterruptResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return api.InterruptResponse{}, err
	}
	if err := rc.authorize(rs.run, ActInterrupt, task); err != nil {
		return api.InterruptResponse{}, err
	}
	t := rs.run.Task(task)
	if t == nil {
		return api.InterruptResponse{}, notFound("no task %s in run %s", task, run)
	}
	a := t.Current()
	if a == nil || !a.Active() || a.Lost != nil || a.Node == "" {
		return api.InterruptResponse{}, conflict("task %s is %s and has no running attempt to interrupt", task, t.State)
	}
	n := e.nodes[a.Node]
	if n == nil || !n.Live(e.now(), e.cfg.Lease) {
		return api.InterruptResponse{}, conflict("node %s running task %s is offline", a.Node, task)
	}
	seq := e.interrupts[a.ID] + 1
	e.interrupts[a.ID] = seq
	if conn := e.conns[a.Node]; conn != nil {
		conn.notify()
	}
	return api.InterruptResponse{Attempt: a.ID, Seq: seq}, nil
}

// AcceptTask permanently promotes a terminal non-done agent task's partial
// output so downstream tasks can consume it while keeping its true state.
func (e *Engine) AcceptTask(run model.RunID, c Caller, task model.TaskID, req api.AcceptTaskRequest) (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return 0, err
	}
	if err := rc.authorize(rs.run, ActAccept, task); err != nil {
		return 0, err
	}
	t := rs.run.Task(task)
	if t == nil {
		return 0, notFound("no task %s in run %s", task, run)
	}
	if req.Attempt == "" {
		return 0, invalidf("attempt is required")
	}
	dec := rs.run.Deciding(t)
	if dec == nil || dec.ID != req.Attempt {
		return 0, conflict("attempt %s is not the deciding attempt of task %s", req.Attempt, task)
	}
	if err := rs.run.CheckAcceptance(t); err != nil {
		return 0, apiError(err)
	}
	return e.write(rs, model.Event{Actor: rc.actor(), Body: &model.TaskAccepted{
		Task: task, Attempt: req.Attempt, Reason: req.Reason,
	}})
}

// Retry creates a new attempt of a task that is not done, not cancelled, not
// accepted, not applied and has no live attempt. When req carries spec
// overrides, task.updated and attempt.created are appended atomically.
func (e *Engine) Retry(run model.RunID, c Caller, task model.TaskID, req api.RetryRequest) (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return 0, err
	}
	if err := rc.authorize(rs.run, ActRetry, task); err != nil {
		return 0, err
	}
	t := rs.run.Task(task)
	if t == nil {
		return 0, notFound("no task %s in run %s", task, run)
	}
	if anc, st := rs.run.SettledAncestor(task); anc != "" {
		return 0, conflict("cannot retry %s: ancestor %s is %s", task, anc, st)
	}
	from, ref, opt, ok := rs.run.ResolveAttemptInputs(task, model.CauseManual)
	if !ok {
		return 0, conflict("task %s is blocked on %v", task, t.BlockedOn)
	}
	if req.HasOverrides() {
		if t.Spec.Kind != model.KindAgent {
			return 0, invalidf("spec overrides are only valid on agent tasks")
		}
		if req.ExpectedRev != t.SpecRev {
			return 0, conflict("task %s is at spec_rev %d, not %d; refresh and retry", task, t.SpecRev, req.ExpectedRev)
		}
		spec, err := applyRoleHarnessOverrides(rs.run, t.Spec, specOverrides{
			Title:        req.Title,
			Role:         req.Role,
			Harness:      req.Harness,
			Model:        req.Model,
			Effort:       req.Effort,
			Prompt:       req.Prompt,
			PromptSHA:    req.PromptSHA,
			FromConflict: req.FromConflict,
			Resources:    req.Resources,
			Placement:    req.Placement,
		}, false)
		if err != nil {
			return 0, err
		}
		reason, err := e.resolveEditedDefault(rs.run, req.LeadHarness, &spec)
		if err != nil {
			return 0, err
		}
		if why := e.unrunnable(rs.run, &spec); why != "" {
			return 0, invalidf("%s", why)
		}
		var evs []model.Event
		newRev := rs.run.Seq + 1
		// An unplaced pending attempt (e.g. waiting on an offline model or
		// missing node label) can be cleanly retired and re-targeted in one
		// atomic batch without cancelling the task or its downstream DAG.
		// Title-only retries on a pending task are rejected so cosmetic edits
		// never churn an unplaced attempt.
		if cur := t.Current(); t.State == model.StatePending && cur != nil && cur.Phase == model.PhaseCreated {
			if !req.HasExecutionOverrides() {
				return 0, conflict("task %s is still pending; pass execution/placement overrides to re-target it, or use update if it has not started yet", task)
			}
			evs = append(evs, model.Event{
				Actor: rc.actor(),
				Body:  &model.AttemptFinished{Attempt: cur.ID, Outcome: model.OutcomeStopped},
			})
			newRev = rs.run.Seq + 2
		}
		evs = append(evs,
			model.Event{Actor: rc.actor(), Body: &model.TaskUpdated{Task: task, Spec: spec, DefaultReason: reason}},
			model.Event{Actor: rc.actor(), Body: &model.AttemptCreated{
				Task: task, Attempt: attemptID(rs.id, attemptCount(rs.run)+1),
				Cause: model.CauseManual, SpecRev: newRev, From: from, Ref: ref, OptionalRef: opt,
			}},
		)
		seq, err := e.appendBatch(rs, evs)
		if err != nil {
			return 0, apiError(err)
		}
		e.commit()
		return seq, nil
	}
	if req.ExpectedRev != 0 && req.ExpectedRev != t.SpecRev {
		return 0, conflict("task %s is at spec_rev %d, not %d; refresh and retry", task, t.SpecRev, req.ExpectedRev)
	}
	body := &model.AttemptCreated{
		Task: task, Attempt: attemptID(rs.id, attemptCount(rs.run)+1),
		Cause: model.CauseManual, SpecRev: t.SpecRev, From: from, Ref: ref, OptionalRef: opt,
	}
	return e.write(rs, model.Event{Actor: rc.actor(), Body: body})
}

const (
	maxBoardBodyBytes       = 512
	maxBoardPostsPerAttempt = 3
)

func messageResponseFromEvent(ev model.Event) api.MessageResponse {
	b := ev.Body.(*model.MessagePosted)
	return api.MessageResponse{
		ID:         b.ID,
		Seq:        ev.Seq,
		Time:       ev.Time,
		From:       b.From,
		To:         b.To,
		Recipients: slices.Clone(b.Recipients),
		Kind:       b.Kind,
		ReplyTo:    b.ReplyTo,
		Body:       b.Body,
		Attempt:    b.Attempt,
		Track:      b.Track,
		Supersedes: b.Supersedes,
		Notified:   len(b.NotifyAttempts),
	}
}

func normalizeBoardBody(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// Post posts a message, resolving its address into recipients (or publishing
// to the Run Blackboard when To == AddrBoard).
func (e *Engine) Post(run model.RunID, c Caller, req api.MessageRequest) (api.MessageResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return api.MessageResponse{}, err
	}
	if err := rc.authorize(rs.run, ActPost, ""); err != nil {
		return api.MessageResponse{}, err
	}
	key := messageKey(rc.actor(), req.Key)
	if seq, ok := rs.keys[key]; ok && key != "" {
		return messageResponseFromEvent(rs.events[seq-1]), nil
	}
	sender := rc.sender()
	if req.To == model.AddrBoard || req.Kind.IsBoard() {
		return e.postBoard(rs, rc, key, req)
	}
	if req.NotifyActive {
		return api.MessageResponse{}, invalidf("notify_active is only supported for board posts")
	}
	if req.Kind == model.MsgAnswer {
		if req.ReplyTo == "" {
			return api.MessageResponse{}, invalidf("answer requires reply_to")
		}
		var q *model.Message
		for i := range rs.run.Messages {
			if rs.run.Messages[i].ID == req.ReplyTo {
				q = &rs.run.Messages[i]
				break
			}
		}
		if q == nil {
			return api.MessageResponse{}, notFound("no message %q in run %s", req.ReplyTo, run)
		}
		if err := canAnswerQuestion(rs.run, *q, sender); err != nil {
			return api.MessageResponse{}, err
		}
	}
	to, err := recipients(rs.run, sender, req.To, req.Kind)
	if err != nil {
		return api.MessageResponse{}, err
	}
	body := &model.MessagePosted{
		ID: messageID(rs.run.Seq + 1), From: sender, To: req.To, Recipients: to,
		Kind: req.Kind, ReplyTo: req.ReplyTo, Body: req.Body, Artifacts: req.Artifacts,
	}
	seq, err := e.write(rs, model.Event{Actor: rc.actor(), Key: key, Body: body})
	if err != nil {
		return api.MessageResponse{}, err
	}
	return messageResponseFromEvent(rs.events[seq-1]), nil
}

func (e *Engine) postBoard(rs *runState, rc resolvedCaller, key string, req api.MessageRequest) (api.MessageResponse, error) {
	if req.To != "" && req.To != model.AddrBoard {
		return api.MessageResponse{}, invalidf("board kind %q must target %q", req.Kind, model.AddrBoard)
	}
	if req.ReplyTo != "" {
		return api.MessageResponse{}, invalidf("board posts do not use reply_to; use supersedes")
	}
	if len(req.Artifacts) != 0 {
		return api.MessageResponse{}, invalidf("board posts do not support file attachments")
	}
	bodyText := strings.TrimSpace(req.Body)
	kind := req.Kind
	if kind == "" || kind == model.MsgNote {
		if req.Supersedes != "" && bodyText == "" {
			kind = model.MsgRetraction
		} else {
			kind = model.MsgFinding
		}
	}
	if !kind.IsBoard() {
		return api.MessageResponse{}, invalidf("board target requires finding, warning, decision, or retraction kind (got %q)", kind)
	}
	if kind == model.MsgRetraction {
		if req.Supersedes == "" {
			return api.MessageResponse{}, invalidf("retraction requires supersedes")
		}
	} else {
		if bodyText == "" {
			return api.MessageResponse{}, invalidf("board %s body cannot be empty", kind)
		}
		if len(bodyText) > maxBoardBodyBytes {
			return api.MessageResponse{}, invalidf("board %s exceeds %d UTF-8 bytes (%d bytes); keep discoveries concise", kind, maxBoardBodyBytes, len(bodyText))
		}
	}
	if len(bodyText) > maxBoardBodyBytes {
		return api.MessageResponse{}, invalidf("board retraction note exceeds %d UTF-8 bytes (%d bytes)", maxBoardBodyBytes, len(bodyText))
	}

	sender := rc.sender()
	isLead := rc.task == ""
	var track string
	var attempt model.AttemptID
	if !isLead {
		if kind == model.MsgDecision {
			return api.MessageResponse{}, forbidden("only leads may post board decisions; use finding or warning")
		}
		t := rs.run.Tasks[rc.task]
		if t == nil {
			return api.MessageResponse{}, notFound("no task %s in run %s", rc.task, rs.id)
		}
		if t.Spec.Isolated {
			return api.MessageResponse{}, forbidden("isolated task %s may not post to the run board", rc.task)
		}
		if t.Spec.Track == "" {
			return api.MessageResponse{}, invalidf("standalone untracked task %s has no board scope; use swarm message or a tracked wave", rc.task)
		}
		if req.Track != "" && req.Track != t.Spec.Track {
			return api.MessageResponse{}, forbidden("task %s may post only to its own track %q, not %q", rc.task, t.Spec.Track, req.Track)
		}
		track = t.Spec.Track
		attempt = rc.attempt
	} else {
		track = strings.TrimSpace(req.Track)
		if track == "" && req.Supersedes != "" {
			for i := range rs.run.Messages {
				if rs.run.Messages[i].ID == req.Supersedes && rs.run.Messages[i].To == model.AddrBoard {
					track = rs.run.Messages[i].Track
					break
				}
			}
		}
		if track != "" && !model.ValidName(track) {
			return api.MessageResponse{}, invalidf("invalid board track %q", track)
		}
	}

	// Provenance-aware deduplication BEFORE consuming the per-attempt cap.
	// A duplicate post never re-notifies active attempts.
	norm := normalizeBoardBody(bodyText)
	for _, m := range rs.run.Messages {
		if m.To == model.AddrBoard && m.From == sender && m.Attempt == attempt &&
			m.Kind == kind && m.Track == track && m.Supersedes == req.Supersedes &&
			normalizeBoardBody(m.Body) == norm {
			resp := messageResponseFromEvent(rs.events[m.Seq-1])
			resp.Notified = 0
			return resp, nil
		}
	}

	// Enforce per-attempt worker cap (retractions do not consume budget).
	if !isLead && kind != model.MsgRetraction {
		posted := 0
		for _, m := range rs.run.Messages {
			if m.To == model.AddrBoard && m.Attempt == attempt && m.Kind != model.MsgRetraction {
				posted++
			}
		}
		if posted >= maxBoardPostsPerAttempt {
			return api.MessageResponse{}, conflict("attempt %s already reached the limit of %d board posts; use --supersedes to update an existing entry", attempt, maxBoardPostsPerAttempt)
		}
	}

	var notifyAttempts []model.AttemptID
	if req.NotifyActive {
		notifyAttempts = boardNotifyTargets(rs.run, rc.task, track, isLead)
	}
	boardBody := &model.MessagePosted{
		ID:             messageID(rs.run.Seq + 1),
		From:           sender,
		To:             model.AddrBoard,
		NotifyAttempts: notifyAttempts,
		Kind:           kind,
		Body:           bodyText,
		Attempt:        attempt,
		Track:          track,
		Supersedes:     req.Supersedes,
	}
	seq, err := e.write(rs, model.Event{Actor: rc.actor(), Key: key, Body: boardBody})
	if err != nil {
		return api.MessageResponse{}, err
	}
	return messageResponseFromEvent(rs.events[seq-1]), nil
}

// boardNotifyTargets resolves the governing running or placed attempts that
// should receive an attempt-scoped inbox delivery for a board post.
// Worker posts stay strictly within EligiblePeers (matching Parent, By, Track,
// Stage); Lead posts follow Board scope (matching track or run-wide across all
// non-isolated, non-check agent tasks).
func boardNotifyTargets(run *model.Run, senderTask model.TaskID, track string, isLead bool) []model.AttemptID {
	eligibleAttempt := func(t *model.Task) (model.AttemptID, bool) {
		if t == nil || t.Spec.Kind != model.KindAgent || t.Spec.Isolated || t.Cancelled != nil {
			return "", false
		}
		ga := t.GoverningAttempt()
		if ga == nil || ga.Lost != nil || MustStop(run, ga) {
			return "", false
		}
		if ga.Phase != model.PhaseRunning && ga.Phase != model.PhasePlaced {
			return "", false
		}
		return ga.ID, true
	}
	var out []model.AttemptID
	if !isLead {
		for _, pt := range run.EligiblePeers(senderTask, true) {
			if aid, ok := eligibleAttempt(pt); ok {
				out = append(out, aid)
			}
		}
		return out
	}
	for _, tid := range run.Order {
		t := run.Tasks[tid]
		if track != "" && t.Spec.Track != track {
			continue
		}
		if aid, ok := eligibleAttempt(t); ok {
			out = append(out, aid)
		}
	}
	return out
}

// Applied records that a member applied a patch to a specific checkout.
func (e *Engine) Applied(run model.RunID, c Caller, req api.AppliedRequest) (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, rc, err := e.writer(run, c)
	if err != nil {
		return 0, err
	}
	if err := rc.authorize(rs.run, ActApplied, ""); err != nil {
		return 0, err
	}
	if len(req.Tasks) == 0 {
		return 0, invalidf("integration names no tasks")
	}
	target := req.Tasks[len(req.Tasks)-1]
	t := rs.run.Tasks[target]
	if t == nil {
		return 0, notFound("no task %s in run %s", target, run)
	}
	attemptID := req.Attempt
	if attemptID != "" {
		a := rs.run.Attempt(attemptID)
		if a == nil || a.Task != target {
			return 0, conflict("attempt %s does not belong to task %s", attemptID, target)
		}
		if dec := rs.run.Deciding(t); dec != nil && dec.ID != attemptID && t.Winner != attemptID {
			return 0, conflict("attempt %s is no longer the deciding attempt of %s (now %s); refresh and retry", attemptID, target, dec.ID)
		}
	}
	tasks := slices.Clone(req.Tasks)
	if attemptID != "" {
		if a := rs.run.Attempt(attemptID); a != nil {
			tasks = append(mergedPredecessors(rs.run, t, a), target)
		}
	}
	body := &model.IntegrationApplied{
		Tasks: tasks, Attempt: attemptID, Patch: req.Patch, Checkout: req.Checkout, Head: req.Head,
	}
	// Checkout-scoped idempotency key: two worktrees applying the same patch
	// each record an independent receipt, while a retry in the same checkout is
	// idempotent.
	key := fmt.Sprintf("applied/%s/%s/%s/%s", target, attemptID, req.Patch, req.Checkout)
	return e.write(rs, model.Event{Actor: rc.actor(), Key: key, Body: body})
}

func mergedPredecessors(run *model.Run, t *model.Task, a *model.Attempt) []model.TaskID {
	var out []model.TaskID
	seen := map[model.TaskID]bool{t.Spec.ID: true}
	var walk func(*model.Attempt)
	walk = func(cur *model.Attempt) {
		if cur == nil {
			return
		}
		demoted := make(map[model.TaskID]bool, len(cur.Demoted))
		for _, d := range cur.Demoted {
			demoted[d] = true
		}
		for _, in := range cur.From {
			if demoted[in.Task] || seen[in.Task] {
				continue
			}
			p := run.Tasks[in.Task]
			if p == nil {
				continue
			}
			seen[in.Task] = true
			pa := run.Attempt(in.Attempt)
			if pa == nil {
				pa = run.Deciding(p)
			}
			walk(pa)
			if p.State == model.StateDone || (p.Accepted != nil && pa != nil && pa.Result != nil && pa.Result.Patch != nil) {
				out = append(out, in.Task)
			}
		}
	}
	walk(a)
	return out
}
