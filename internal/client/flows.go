package client

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
)

// flowInfos returns the compact sorted list of available built-in flows and
// configured [flows.<name>] presets for StatusResult.
func flowInfos(cfg *config.Config) []FlowInfo {
	byName := make(map[string]FlowInfo, len(config.BuiltInFlowSpecs))
	for _, f := range config.BuiltInFlowSpecs {
		byName[f.Name] = FlowInfo{
			Name:        f.Name,
			Flow:        f.Name,
			Description: f.Description,
		}
	}
	if cfg != nil {
		for name, p := range cfg.Flows {
			base := p.Flow
			if base == "" {
				base = name
			}
			desc := p.Description
			if desc == "" {
				if meta, ok := config.BuiltInFlowByName(base); ok {
					desc = meta.Description
				}
			}
			byName[name] = FlowInfo{
				Name:        name,
				Flow:        base,
				Description: desc,
			}
		}
	}
	out := make([]FlowInfo, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		out = append(out, byName[name])
	}
	return out
}

// SpawnFlow expands a built-in flow or [flows.<name>] preset into a standard
// atomic BatchTaskSpec graph and either returns a side-effect-free preview or
// declares the batch cleanly via SpawnBatch.
func (s *Session) SpawnFlow(ctx context.Context, r SpawnFlowRequest) (*SpawnFlowResult, error) {
	if s.attempt != nil {
		return nil, errors.New("an agent cannot invoke spawn_flow; use spawn_agent for child tasks")
	}
	flowName := strings.TrimSpace(r.Flow)
	if flowName == "" {
		return nil, fmt.Errorf("flow is required; built-in flows are %s", strings.Join(config.BuiltInFlows, ", "))
	}
	if strings.TrimSpace(r.Task) == "" {
		return nil, errors.New("task is empty: describe what the flow should accomplish")
	}
	if r.Workspace != "" && r.Workspace != "none" {
		return nil, fmt.Errorf("workspace %q must be empty or \"none\"", r.Workspace)
	}
	if r.Harness != "" && !knownHarness(r.Harness) {
		return nil, fmt.Errorf("harness %q is not one of claude, codex, agy, pi", r.Harness)
	}
	if r.Prefix != "" && !model.ValidName(r.Prefix) {
		return nil, fmt.Errorf("prefix %q is not a valid name: use lowercase letters, digits, '.', '_' and '-'", r.Prefix)
	}

	cfg, err := s.effectiveConfig()
	if err != nil {
		return nil, err
	}

	// Resolve preset or built-in flow. Gate precedence (highest first):
	// explicit request Gate > configured preset Gate > built-in DefaultGate.
	baseName := flowName
	var presetGate *bool
	mergedRoles := map[string]string{}
	if cfg != nil {
		if preset, ok := cfg.Flows[flowName]; ok {
			if preset.Flow != "" {
				baseName = preset.Flow
			}
			presetGate = preset.Gate
			maps.Copy(mergedRoles, preset.Roles)
		}
	}
	meta, ok := config.BuiltInFlowByName(baseName)
	if !ok {
		avail := flowNames(cfg)
		return nil, fmt.Errorf("unknown flow %q; available flows: %s", flowName, strings.Join(avail, ", "))
	}
	gate := meta.DefaultGate
	if presetGate != nil {
		gate = *presetGate
	}
	if r.Gate != nil {
		gate = *r.Gate
	}
	for k, v := range r.Roles {
		if !slices.Contains(meta.Steps, k) {
			return nil, fmt.Errorf("flow %q has no step %q (valid steps: %s)", baseName, k, strings.Join(meta.Steps, ", "))
		}
		if v != "" {
			mergedRoles[k] = v
		}
	}
	if err := validateFlowResources("flow", FlowResources{
		CPU: r.CPU, MemoryMiB: r.MemoryMiB, TimeoutSeconds: r.TimeoutSeconds,
	}); err != nil {
		return nil, err
	}
	for step, res := range r.StepResources {
		if !slices.Contains(meta.Steps, step) {
			return nil, fmt.Errorf("step_resources: flow %q has no step %q (valid steps: %s)", baseName, step, strings.Join(meta.Steps, ", "))
		}
		if err := validateFlowResources("step_resources["+step+"]", res); err != nil {
			return nil, err
		}
	}

	if r.Workspace == "none" {
		return nil, fmt.Errorf("flow %q requires a repository checkout and cannot run with workspace: \"none\" (use spawn_agent or spawn_agents for scratch runs)", baseName)
	}

	// Validate slices up front.
	seenSliceID := map[string]bool{}
	for i, sl := range r.Slices {
		if strings.TrimSpace(sl.Task) == "" {
			return nil, fmt.Errorf("slices[%d]: task is empty", i)
		}
		if sl.ID != "" {
			if !model.ValidName(sl.ID) {
				return nil, fmt.Errorf("slices[%d]: id %q is not a valid name", i, sl.ID)
			}
			if seenSliceID[sl.ID] {
				return nil, fmt.Errorf("slices[%d]: duplicate slice id %q", i, sl.ID)
			}
			seenSliceID[sl.ID] = true
		}
		if sl.Harness != "" && !knownHarness(sl.Harness) {
			return nil, fmt.Errorf("slices[%d]: harness %q is not one of claude, codex, agy, pi", i, sl.Harness)
		}
		if err := validateFlowResources(fmt.Sprintf("slices[%d]", i), FlowResources{
			CPU: sl.CPU, MemoryMiB: sl.MemoryMiB, TimeoutSeconds: sl.TimeoutSeconds,
		}); err != nil {
			return nil, err
		}
	}

	// Read-only discovery of target run (side-effect-free!).
	views, err := s.refreshAllowEmpty(ctx)
	if err != nil {
		return nil, s.serverErr(err)
	}
	targetInfo, err := s.resolveRunTarget(ctx, views, runSelectOpts{
		Goal: r.Goal, NewRun: r.NewRun, Run: r.Run, MaxTasks: r.MaxTasks, MaxParallel: r.MaxParallel, Workspace: r.Workspace,
		ExternalFrom: r.From, ExternalRef: r.Ref,
	}, cfg)
	if err != nil {
		return nil, err
	}
	target := targetInfo.view
	if target != nil && target.Run.Spec.Workspace.Scratch {
		return nil, fmt.Errorf("flow %q requires a repository run, but target run %s is a scratch run", baseName, target.Run.ID)
	}

	// Resolve roles against target run's frozen spec (or effective config for a new run).
	var targetSpec model.RunSpec
	var availRoles map[string]model.RoleSpec
	var remainingBudget int
	var targetRunID string
	if target != nil {
		targetSpec = target.Run.Spec
		availRoles = targetSpec.Roles
		remainingBudget = target.Run.RemainingRunBudget()
		targetRunID = string(target.Run.ID)
	} else {
		targetSpec = targetInfo.spec
		availRoles = targetSpec.Roles
		remainingBudget = targetSpec.Policy.MaxTasks
	}

	// Pick collision-resistant prefix.
	prefix := r.Prefix
	if prefix == "" {
		prefix = pickFlowPrefix(meta.ShortPrefix, target, views)
	}

	// Build expanded DAG tasks. Sliced implement-accept is always fused
	// directly into writable accept with from_conflict="ref".
	tasks, roleWarnings, err := buildFlowTasks(meta, flowBuildArgs{
		Prefix:        prefix,
		Task:          strings.TrimSpace(r.Task),
		Slices:        r.Slices,
		Roles:         mergedRoles,
		AvailRoles:    availRoles,
		StepResources: r.StepResources,
		Gate:          gate,
		From:          r.From,
		Ref:           r.Ref,
	})
	if err != nil {
		return nil, err
	}
	applyFlowResources(tasks, FlowResources{
		CPU: r.CPU, MemoryMiB: r.MemoryMiB, TimeoutSeconds: r.TimeoutSeconds,
	}, r.StepResources)
	// Reject internal task ID collisions (for example a slice named "accept",
	// "integrate", or "review") up front during preview and execution.
	seenID := make(map[string]bool, len(tasks))
	for i, t := range tasks {
		if r.Harness != "" && targetSpec.NeedsWorker(model.TaskSpec{Role: t.Role, Harness: t.Harness}) {
			tasks[i].Harness = r.Harness
		}
		if seenID[t.ID] {
			return nil, fmt.Errorf("flow generated duplicate task id %q; rename the colliding slice id", t.ID)
		}
		seenID[t.ID] = true
	}

	if target != nil {
		if err := s.checkBindCheckout(target, batchIsReadOnly(availRoles, tasks)); err != nil {
			return nil, err
		}
		for _, t := range tasks {
			if target.Run.Tasks[model.TaskID(t.ID)] != nil {
				return nil, fmt.Errorf("flow task id %q already exists in run %s; pass a different prefix", t.ID, target.Run.ID)
			}
		}
	}

	var worker *api.WorkerChoice
	var batchRes *SpawnBatchResult
	if r.Preview {
		worker, err = s.workerForTasks(ctx, targetInfo, tasks, true)
		if err != nil {
			return nil, err
		}
		if worker != nil {
			targetSpec.Defaults.Harness = worker.Harness
		}
	} else {
		// SpawnBatch performs the preflight. Use the committed choice for
		// warnings in case another lead bound the run at the same time.
		batchRes, err = s.SpawnBatch(ctx, SpawnBatchRequest{
			Goal:        r.Goal,
			NewRun:      r.NewRun,
			Run:         r.Run,
			MaxTasks:    r.MaxTasks,
			MaxParallel: r.MaxParallel,
			Workspace:   r.Workspace,
			Lease:       r.Lease,
			Key:         r.Key,
			Tasks:       tasks,
		})
		if err != nil {
			return nil, err
		}

		targetRunID = batchRes.Run
		if nv := s.view(model.RunID(batchRes.Run)); nv != nil {
			targetSpec = nv.Run.Spec
		}
	}
	resolved := resolveFlowSpecs(&targetSpec, tasks)
	warnings := append([]string{}, roleWarnings...)
	warnings = append(warnings, crossFamilyWarnings(resolved)...)
	if nodes, nerr := s.api.Nodes(ctx); nerr == nil && len(nodes) > 0 {
		leases, _ := s.api.Leases(ctx)
		warnings = append(warnings, gpuFlowWarnings(resolved, nodes, leases, r.Lease, model.RunID(targetRunID))...)
		if r.Preview && baseName == "implement-accept" {
			econCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			econ, eerr := s.api.Economics(econCtx, model.RunID(targetRunID), s.repoKey)
			cancel()
			if eerr == nil && econ != nil {
				warnings = append(warnings, previewCapacityWarnings(resolved, nodes, econ)...)
			}
		}
	}

	budgetKnown := target != nil || targetSpec.Policy.MaxTasks > 0
	potentialChildren := 0
	for _, sp := range resolved {
		if sp.MaxChildren > 0 {
			potentialChildren += sp.MaxChildren
		}
	}
	effectiveAllowance := potentialChildren
	if targetSpec.Policy.MaxDepth > 0 && targetSpec.Policy.MaxDepth <= 1 {
		effectiveAllowance = 0
		if potentialChildren > 0 {
			warnings = append(warnings, fmt.Sprintf("policy.max_depth = %d prevents dynamic child delegation (up to %d requested)", targetSpec.Policy.MaxDepth, potentialChildren))
		}
	}
	if budgetKnown {
		if len(tasks) > remainingBudget {
			warnings = append(warnings, fmt.Sprintf("flow expands to %d tasks, exceeding remaining run budget (%d)", len(tasks), remainingBudget))
		}
		if effectiveAllowance > 0 {
			headroom := max(0, remainingBudget-len(tasks))
			if effectiveAllowance > headroom {
				warnings = append(warnings, fmt.Sprintf("flow declares %d task(s) plus up to %d first-generation children, exceeding remaining policy.max_tasks budget (%d); hard ceiling remains policy.max_tasks",
					len(tasks), potentialChildren, remainingBudget))
				effectiveAllowance = headroom
			}
		}
	}

	if r.Preview {
		previews := make([]FlowTaskPreview, len(tasks))
		for i, t := range tasks {
			sp := resolved[i]
			previews[i] = FlowTaskPreview{
				ID:             t.ID,
				Title:          t.Title,
				Role:           sp.Role,
				Stage:          t.Stage,
				Track:          t.Track,
				Harness:        sp.Harness,
				Model:          sp.Model,
				Models:         slices.Clone(sp.Models),
				Effort:         sp.Effort,
				ReadOnly:       sp.ReadOnly,
				SkipChecks:     sp.SkipChecks,
				Hold:           sp.Hold,
				Isolated:       sp.Isolated,
				MaxChildren:    sp.MaxChildren,
				ChildRole:      sp.ChildRole,
				ChildResources: sp.ChildResources,
				CPU:            sp.Resources.CPU,
				MemoryMiB:      sp.Resources.MemoryMiB,
				TimeoutSeconds: sp.Resources.TimeoutSeconds,
				From:           slices.Clone(t.From),
				FromConflict:   t.FromConflict,
				Ref:            slices.Clone(t.Ref),
				OptionalRef:    slices.Clone(t.OptionalRef),
			}
		}
		return &SpawnFlowResult{
			Worker:                    worker,
			Run:                       targetRunID,
			Flow:                      flowName,
			Prefix:                    prefix,
			Preview:                   true,
			TaskCount:                 len(tasks),
			PotentialFirstGenChildren: potentialChildren,
			RemainingBudget:           remainingBudget,
			EffectiveChildAllowance:   effectiveAllowance,
			Tasks:                     previews,
			Warnings:                  warnings,
		}, nil
	}

	allWarnings := append([]string{}, warnings...)
	for _, w := range batchRes.Warnings {
		if !slices.Contains(allWarnings, w) {
			allWarnings = append(allWarnings, w)
		}
	}
	rem := remainingBudget
	if nv := s.view(model.RunID(batchRes.Run)); nv != nil {
		rem = nv.Run.RemainingRunBudget()
	}
	return &SpawnFlowResult{
		Run:                       batchRes.Run,
		Flow:                      flowName,
		Prefix:                    prefix,
		TaskCount:                 len(batchRes.Agents),
		PotentialFirstGenChildren: potentialChildren,
		RemainingBudget:           rem,
		EffectiveChildAllowance:   effectiveAllowance,
		Agents:                    batchRes.Agents,
		Warnings:                  allWarnings,
	}, nil
}

func flowNames(cfg *config.Config) []string {
	infos := flowInfos(cfg)
	names := make([]string, len(infos))
	for i, f := range infos {
		names[i] = f.Name
	}
	return names
}

func pickFlowPrefix(short string, target *api.RunView, views []*api.RunView) string {
	usedPrefix := func(p string) bool {
		pre := p + "-"
		check := func(v *api.RunView) bool {
			for id := range v.Run.Tasks {
				if string(id) == p || strings.HasPrefix(string(id), pre) {
					return true
				}
			}
			return false
		}
		if target != nil {
			return check(target)
		}
		for _, v := range views {
			if v.Run.Status == model.StatusOpen && check(v) {
				return true
			}
		}
		return false
	}
	for n := 1; ; n++ {
		cand := short + "-" + strconv.Itoa(n)
		if !usedPrefix(cand) {
			return cand
		}
	}
}

type flowBuildArgs struct {
	Prefix        string
	Task          string
	Slices        []FlowSlice
	Roles         map[string]string
	AvailRoles    map[string]model.RoleSpec
	StepResources map[string]FlowResources
	Gate          bool
	From          []string
	Ref           []string
}

func resolveFlowRole(step, defaultRole string, defaultRO bool, explicit string, avail map[string]model.RoleSpec, warn *[]string) (role string, ro *bool, err error) {
	if explicit != "" {
		rs, ok := avail[explicit]
		if !ok {
			known := slices.Sorted(maps.Keys(avail))
			if len(known) == 0 {
				return "", nil, fmt.Errorf("step %q requested role %q, but no roles are configured in the target run", step, explicit)
			}
			return "", nil, fmt.Errorf("step %q requested unknown role %q (available: %s)", step, explicit, strings.Join(known, ", "))
		}
		if !defaultRO && rs.ReadOnly != nil && *rs.ReadOnly {
			return "", nil, fmt.Errorf("step %q requires a writable agent, but role %q sets read_only = true", step, explicit)
		}
		if defaultRO {
			ro = new(true)
		} else {
			ro = new(false)
		}
		return explicit, ro, nil
	}
	if rs, ok := avail[defaultRole]; ok {
		if !defaultRO && rs.ReadOnly != nil && *rs.ReadOnly {
			return "", nil, fmt.Errorf("step %q requires a writable agent, but default role %q sets read_only = true; pass an explicit writable role override", step, defaultRole)
		}
		return defaultRole, new(defaultRO), nil
	}
	if len(avail) > 0 && defaultRole != "" && warn != nil {
		msg := fmt.Sprintf("step %q default role %q is not configured; falling back to run defaults", step, defaultRole)
		if !slices.Contains(*warn, msg) {
			*warn = append(*warn, msg)
		}
	}
	return "", new(defaultRO), nil
}

func buildFlowTasks(meta config.BuiltInFlowSpec, a flowBuildArgs) ([]BatchTaskSpec, []string, error) {
	var warnings []string
	var tasks []BatchTaskSpec
	var err error
	switch meta.Name {
	case "implement-accept":
		tasks, err = buildImplementAcceptFlow(a, &warnings)
	case "implement-concurrent":
		tasks, err = buildImplementConcurrentFlow(a, &warnings)
	default:
		return nil, nil, fmt.Errorf("unsupported built-in flow %q", meta.Name)
	}
	return tasks, warnings, err
}

func flowTaskID(prefix, suffix string) (string, error) {
	id := prefix + "-" + suffix
	if !model.ValidName(id) {
		return "", fmt.Errorf("generated flow task id %q exceeds valid name rules; pass a shorter prefix", id)
	}
	return id, nil
}

func buildImplementAcceptFlow(a flowBuildArgs, warn *[]string) ([]BatchTaskSpec, error) {
	tasks, outIDs, buildRefs, sliceSpecs, err := buildCodeBuilders(a, "accept", warn)
	if err != nil {
		return nil, err
	}

	fused := len(a.Slices) > 0
	acceptFrom := outIDs
	acceptFromConflict := ""
	if fused {
		acceptFromConflict = "ref"
	}

	acceptID, err := flowTaskID(a.Prefix, "accept")
	if err != nil {
		return nil, err
	}
	acceptRole, acceptRO, err := resolveFlowRole("accept", "architect", false, a.Roles["accept"], a.AvailRoles, warn)
	if err != nil {
		return nil, err
	}
	sliceBlock := ""
	if len(sliceSpecs) > 0 {
		var b strings.Builder
		b.WriteString("\nOriginal slice requirements to verify completeness against:\n")
		for _, s := range sliceSpecs {
			fmt.Fprintf(&b, "- %s: %s\n", s.id, s.task)
		}
		sliceBlock = b.String()
	}

	var acceptPrompt string
	if fused {
		acceptPrompt = fmt.Sprintf(
			"Perform a focused, adversarial acceptance review, conflict reconciliation, and root-cause fix pass on the parallel slices (%s).\n"+
				"1. Orient in one batch using the exact `/inputs/` manifest and git instructions in the brief above: inspect `/inputs/_index.json` (only if listed), slice handoff summaries, the requirements below, and the combined upstream diff (`git diff swarm-base..HEAD` only if the brief lists a 2-commit `swarm-base`, else `/inputs/<id>/diff.patch`). Read independent source definitions and searches in parallel batches rather than sequential single-file turns; skip individual merged `diff.patch` files unless checking attribution. If any slice conflicted and was demoted, inspect `/inputs/_conflicts/manifest.json` (only if listed) and reconcile ALL of its changes—including non-conflicting files—before auditing. If implementation evidence for any slice is missing or empty, write `VERDICT: NEEDS_WORK` and report exactly what is missing.\n"+
				"2. Prioritize audit depth by risk: (a) missing/empty requirements, (b) demoted conflicts and shared-interface consistency, (c) cross-slice wiring and structural concurrency, lifecycle/cleanup, resource-bound, and error-handling invariants, and (d) unsupported claims or thin tests.\n"+
				"3. Fix every P0/P1 defect and structural invariant violation directly in /workspace—you are explicitly authorized to refactor flawed implementations and edit supporting files outside the initial slice diff when needed to eliminate a root cause (avoid unrelated cosmetic churn). Use focused tests while iterating, inspect your final delta, and run required final verification not already covered by post-run auto-checks once on the final tree (run independent test suites in parallel when safe; repeat only on failure or concurrency risk).\n"+
				"4. Write a concise, evidence-based severity-ranked findings and incorporated-fixes report ending with `VERDICT: ACCEPTED` or `VERDICT: NEEDS_WORK` to /publish/acceptance_review.md.\n%s\nOverall task:\n%s",
			strings.Join(outIDs, ", "), sliceBlock, a.Task,
		)
	} else {
		buildOutID := acceptFrom[0]
		acceptPrompt = fmt.Sprintf(
			"Perform a focused, adversarial acceptance review and root-cause fix pass on the implementation from %s.\n"+
				"1. Orient in one batch using the exact `/inputs/` manifest and git instructions in the brief above: inspect `/inputs/_index.json` (only if listed), the handoff summary, the requirements below, and the upstream diff (`git diff swarm-base..HEAD` only if the brief lists a 2-commit `swarm-base`, else `/inputs/%s/diff.patch`). Read independent source definitions and searches in parallel batches rather than sequential single-file turns; consult `/inputs/%s/result.md` only as needed. If implementation evidence is missing or empty, write `VERDICT: NEEDS_WORK` and report exactly what is missing.\n"+
				"2. Prioritize audit depth by risk: (a) missing/empty requirements, (b) shared-interface consistency and regressions, (c) structural concurrency, lifecycle/cleanup, resource-bound, and error-handling invariants, and (d) unsupported claims or thin tests.\n"+
				"3. Fix every P0/P1 defect and structural invariant violation directly in /workspace—you are explicitly authorized to refactor flawed implementations and edit supporting files outside the initial slice diff when needed to eliminate a root cause (avoid unrelated cosmetic churn). Use focused tests while iterating, inspect your final delta, and run required final verification not already covered by post-run auto-checks once on the final tree (run independent test suites in parallel when safe; repeat only on failure or concurrency risk).\n"+
				"4. Write a concise, evidence-based severity-ranked findings and incorporated-fixes report ending with `VERDICT: ACCEPTED` or `VERDICT: NEEDS_WORK` to /publish/acceptance_review.md.\n%s\nOverall task:\n%s",
			buildOutID, buildOutID, buildOutID, sliceBlock, a.Task,
		)
	}

	tasks = append(tasks, BatchTaskSpec{
		ID:           acceptID,
		Title:        titleOf("Accept & fix: " + a.Task),
		Role:         acceptRole,
		Stage:        "accept",
		Track:        a.Prefix,
		Hold:         a.Gate,
		ReadOnly:     acceptRO,
		From:         acceptFrom,
		FromConflict: acceptFromConflict,
		Ref:          buildRefs,
		Task:         acceptPrompt,
	})
	return tasks, nil
}

func buildImplementConcurrentFlow(a flowBuildArgs, warn *[]string) ([]BatchTaskSpec, error) {
	for i, sl := range a.Slices {
		if sl.Role != "" || sl.Harness != "" || sl.Model != "" || sl.Effort != "" {
			label := sl.ID
			if label == "" {
				label = fmt.Sprintf("slices[%d]", i)
			}
			return nil, fmt.Errorf("implement-concurrent slice %q cannot override role, harness, model, or effort; configure child execution defaults via roles.impl", label)
		}
	}
	ownerID, err := flowTaskID(a.Prefix, "owner")
	if err != nil {
		return nil, err
	}
	defaultAcceptRole := "architect"
	if rs, ok := a.AvailRoles["owner"]; ok && (rs.ReadOnly == nil || !*rs.ReadOnly) {
		defaultAcceptRole = "owner"
	}
	ownerRole, ownerRO, err := resolveFlowRole("accept", defaultAcceptRole, false, a.Roles["accept"], a.AvailRoles, warn)
	if err != nil {
		return nil, err
	}
	childRole, _, err := resolveFlowRole("impl", "worker", false, a.Roles["impl"], a.AvailRoles, warn)
	if err != nil {
		return nil, err
	}
	maxChildren := 6
	if len(a.Slices) > maxChildren {
		maxChildren = len(a.Slices)
	}
	childRes := a.StepResources["impl"]
	childResHint := ""
	if childRes.CPU > 0 {
		childResHint += fmt.Sprintf(`, "cpu": %g`, childRes.CPU)
	}
	if childRes.MemoryMiB > 0 {
		childResHint += fmt.Sprintf(`, "memory_mib": %d`, childRes.MemoryMiB)
	}
	if childRes.TimeoutSeconds > 0 {
		childResHint += fmt.Sprintf(`, "timeout_seconds": %d`, childRes.TimeoutSeconds)
	}
	roleField := ""
	if childRole != "" {
		roleField = fmt.Sprintf(`"role": %q, `, childRole)
	}
	var ownerSliceHint, reqSliceHint strings.Builder
	if len(a.Slices) > 0 {
		ownerSliceHint.WriteString("\nSuggested independent work items (advisory only—no children exist until you declare them; delegate or absorb directly as appropriate):\n")
		reqSliceHint.WriteString("\nWork items to verify completeness against:\n")
		for i, sl := range a.Slices {
			id := sl.ID
			if id == "" {
				id = fmt.Sprintf("slice-%d", i+1)
			}
			var resParts []string
			if sl.CPU > 0 {
				resParts = append(resParts, fmt.Sprintf("cpu=%g", sl.CPU))
			}
			if sl.MemoryMiB > 0 {
				resParts = append(resParts, fmt.Sprintf("memory_mib=%d", sl.MemoryMiB))
			}
			if sl.TimeoutSeconds > 0 {
				resParts = append(resParts, fmt.Sprintf("timeout_seconds=%d", sl.TimeoutSeconds))
			}
			if len(resParts) > 0 {
				fmt.Fprintf(&ownerSliceHint, "- %s [suggested resources: %s]: %s\n", id, strings.Join(resParts, ", "), sl.Task)
			} else {
				fmt.Fprintf(&ownerSliceHint, "- %s: %s\n", id, sl.Task)
			}
			fmt.Fprintf(&reqSliceHint, "- %s: %s\n", id, sl.Task)
		}
	}
	prompt := fmt.Sprintf(
		"## Delegation Target\n"+
			"- Before batch-delegating, check `swarm status --json` (`budget.effective_child_allowance`) to size fan-out within live run headroom.\n"+
			"- For genuinely independent subsystems, you may batch-delegate up to %d children via `swarm plan --file /tmp/children.json` with `{\"tasks\": [{\"id\": ..., %s\"skip_checks\": true%s, \"task\": ...}]}` (omitted child role/resources inherit your configured child defaults automatically).\n"+
			"- If requirements are small or tightly coupled in the same shared files, implement them directly in `/workspace` without spawning children.\n"+
			"- When delegating, include the relevant original requirements verbatim (never drop invariants) and keep final cross-boundary integration and requirement-by-requirement verification in `/workspace`.\n%s\n%s",
		maxChildren, roleField, childResHint, ownerSliceHint.String(), a.Task,
	)
	hasFinalize := a.Roles["finalize"] != ""
	ownerTask := BatchTaskSpec{
		ID:          ownerID,
		Title:       titleOf("Own & deliver: " + a.Task),
		Role:        ownerRole,
		Stage:       "accept",
		Track:       a.Prefix,
		Hold:        a.Gate && !hasFinalize,
		SkipChecks:  hasFinalize,
		ReadOnly:    ownerRO,
		MaxChildren: new(maxChildren),
		ChildRole:   childRole,
		ChildResources: model.Resources{
			CPU:            childRes.CPU,
			MemoryMiB:      childRes.MemoryMiB,
			TimeoutSeconds: childRes.TimeoutSeconds,
		},
		From: slices.Clone(a.From),
		Ref:  slices.Clone(a.Ref),
		Task: prompt,
	}
	tasks := []BatchTaskSpec{ownerTask}
	if hasFinalize {
		finID, err := flowTaskID(a.Prefix, "finalize")
		if err != nil {
			return nil, err
		}
		finRole, finRO, err := resolveFlowRole("finalize", "architect", false, a.Roles["finalize"], a.AvailRoles, warn)
		if err != nil {
			return nil, err
		}
		finPrompt := fmt.Sprintf(
			"Independent cross-family final audit and repair of upstream delivery (%s).\n\n"+
				"You are a fresh-context writable finalizer auditing the completed implementation in /workspace.\n"+
				"Upstream changes are committed at HEAD (inspect with `git diff swarm-base..HEAD`; upstream summary is under /inputs/%s/).\n\n"+
				"Audit discipline:\n"+
				"1. Verify every requirement below against the actual code in /workspace, including unchanged callers, sibling code paths, lock ordering, failure/retry/timeout/cancellation/shutdown/cleanup paths, and resource bounds.\n"+
				"2. Audit test honesty: reject or replace sleeps, loosened assertions, or skipped paths that mask real concurrency or durability defects.\n"+
				"3. Restraint: if a subsystem is already sound and meets every requirement cleanly, leave it untouched. If everything passes with no real defects, make zero edits and report PASS concisely.\n"+
				"4. When you find concrete defects or missing paths, fix root causes directly, strengthen targeted deterministic regression tests, and run required verification once before reporting.\n%s\n## Task Requirements\n%s",
			ownerID, ownerID, reqSliceHint.String(), a.Task,
		)
		tasks = append(tasks, BatchTaskSpec{
			ID:       finID,
			Title:    titleOf("Finalize & audit: " + a.Task),
			Role:     finRole,
			Stage:    "finalize",
			Track:    a.Prefix,
			Hold:     a.Gate,
			ReadOnly: finRO,
			From:     []string{ownerID},
			Ref:      slices.Clone(a.Ref),
			Task:     finPrompt,
		})
	}
	return tasks, nil
}

type builtSliceSpec struct {
	id   string
	task string
}

// buildCodeBuilders builds the single-impl or parallel-slices builder wave
// without appending an integrate task, so callers (such as fused
// implement-accept) can wire downstream consumers directly or append integrate.
func buildCodeBuilders(a flowBuildArgs, downstreamLabel string, warn *[]string) ([]BatchTaskSpec, []string, []string, []builtSliceSpec, error) {
	buildRefs := slices.Clone(a.Ref)

	var tasks []BatchTaskSpec
	var outIDs []string
	var sliceSpecs []builtSliceSpec

	if len(a.Slices) == 0 {
		implID, err := flowTaskID(a.Prefix, "impl")
		if err != nil {
			return nil, nil, nil, nil, err
		}
		implRole, implRO, err := resolveFlowRole("impl", "worker", false, a.Roles["impl"], a.AvailRoles, warn)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		outIDs = []string{implID}
		tasks = append(tasks, BatchTaskSpec{
			ID:       implID,
			Title:    titleOf("Implement: " + a.Task),
			Role:     implRole,
			Stage:    "build",
			Track:    a.Prefix,
			ReadOnly: implRO,
			From:     slices.Clone(a.From),
			Ref:      buildRefs,
			Task: fmt.Sprintf(
				"Implement the task below cleanly and run targeted tests for changed packages synchronously (do not background test commands or run full-repo race suites inside the sandbox; Swarm checks run automatically).\n\nTask:\n%s",
				a.Task,
			),
		})
		return tasks, outIDs, buildRefs, nil, nil
	}

	for i, sl := range a.Slices {
		suf := sl.ID
		if suf == "" {
			suf = "w" + strconv.Itoa(i+1)
		}
		wid, err := flowTaskID(a.Prefix, suf)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		expRole := sl.Role
		if expRole == "" {
			expRole = a.Roles["impl"]
		}
		wRole, wRO, err := resolveFlowRole("impl", "worker", false, expRole, a.AvailRoles, warn)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		outIDs = append(outIDs, wid)
		sliceSpecs = append(sliceSpecs, builtSliceSpec{id: wid, task: strings.TrimSpace(sl.Task)})
		tasks = append(tasks, BatchTaskSpec{
			ID:             wid,
			Title:          titleOf("Build (" + suf + "): " + sl.Task),
			Role:           wRole,
			Stage:          "build",
			Track:          a.Prefix,
			ReadOnly:       wRO,
			SkipChecks:     true, // checked downstream on accept/integrate
			Harness:        sl.Harness,
			Model:          sl.Model,
			Effort:         sl.Effort,
			CPU:            sl.CPU,
			MemoryMiB:      sl.MemoryMiB,
			TimeoutSeconds: sl.TimeoutSeconds,
			From:           slices.Clone(a.From), // propagate top-level from to every builder
			Ref:            buildRefs,
			Task: fmt.Sprintf(
				"Implement your owned slice cleanly without editing unrelated files, leave concise persistent unit/regression tests covering your owned behavior (unless slice instructions restrict test file edits), run ONLY focused tests for your changed files/packages synchronously (skip unrelated subpackages and full-repo race suites; downstream %s owns full verification), coordinate shared interfaces with same-stage siblings via `swarm message peers` if needed (`peers` delivers to active and queued siblings), and end with a terse 4-bullet handoff (to /publish/ or your final summary: requirements/symbols, tests added, focused verification results, caveats).\n\n"+
					"Your slice:\n%s\n\nOverall task:\n%s",
				downstreamLabel, sl.Task, a.Task,
			),
		})
	}
	return tasks, outIDs, buildRefs, sliceSpecs, nil
}

func validateFlowResources(scope string, res FlowResources) error {
	if res.CPU < 0 {
		return fmt.Errorf("%s: cpu must be >= 0 (got %g)", scope, res.CPU)
	}
	if res.MemoryMiB < 0 {
		return fmt.Errorf("%s: memory_mib must be >= 0 (got %d)", scope, res.MemoryMiB)
	}
	if res.TimeoutSeconds < 0 {
		return fmt.Errorf("%s: timeout_seconds must be >= 0 (got %d)", scope, res.TimeoutSeconds)
	}
	return nil
}

func flowStepForStage(stage string) string {
	if stage == "build" {
		return "impl"
	}
	return stage
}

// applyFlowResources applies optional step-level and flow-wide resource
// overrides with precedence: slice > step_resources[step] > flow > role/defaults,
// and propagates flow-wide defaults into dynamic child resource defaults as well.
func applyFlowResources(tasks []BatchTaskSpec, top FlowResources, byStep map[string]FlowResources) {
	for i := range tasks {
		t := &tasks[i]
		stepRes := byStep[flowStepForStage(t.Stage)]
		if t.CPU == 0 {
			if stepRes.CPU > 0 {
				t.CPU = stepRes.CPU
			} else if top.CPU > 0 {
				t.CPU = top.CPU
			}
		}
		if t.MemoryMiB == 0 {
			if stepRes.MemoryMiB > 0 {
				t.MemoryMiB = stepRes.MemoryMiB
			} else if top.MemoryMiB > 0 {
				t.MemoryMiB = top.MemoryMiB
			}
		}
		if t.TimeoutSeconds == 0 {
			if stepRes.TimeoutSeconds > 0 {
				t.TimeoutSeconds = stepRes.TimeoutSeconds
			} else if top.TimeoutSeconds > 0 {
				t.TimeoutSeconds = top.TimeoutSeconds
			}
		}
		if t.MaxChildren != nil && *t.MaxChildren > 0 {
			implRes := byStep["impl"]
			if t.ChildResources.CPU == 0 {
				if implRes.CPU > 0 {
					t.ChildResources.CPU = implRes.CPU
				} else if top.CPU > 0 {
					t.ChildResources.CPU = top.CPU
				}
			}
			if t.ChildResources.MemoryMiB == 0 {
				if implRes.MemoryMiB > 0 {
					t.ChildResources.MemoryMiB = implRes.MemoryMiB
				} else if top.MemoryMiB > 0 {
					t.ChildResources.MemoryMiB = top.MemoryMiB
				}
			}
			if t.ChildResources.TimeoutSeconds == 0 {
				if implRes.TimeoutSeconds > 0 {
					t.ChildResources.TimeoutSeconds = implRes.TimeoutSeconds
				} else if top.TimeoutSeconds > 0 {
					t.ChildResources.TimeoutSeconds = top.TimeoutSeconds
				}
			}
		}
	}
}

func resolveFlowSpecs(runSpec *model.RunSpec, tasks []BatchTaskSpec) []model.TaskSpec {
	out := make([]model.TaskSpec, len(tasks))
	for i, t := range tasks {
		raw := model.TaskSpec{
			ID:             model.TaskID(t.ID),
			Kind:           model.KindAgent,
			Title:          t.Title,
			Role:           t.Role,
			Track:          t.Track,
			Stage:          t.Stage,
			Isolated:       t.Isolated,
			Hold:           t.Hold,
			From:           toTaskIDs(t.From),
			FromConflict:   t.FromConflict,
			Ref:            toTaskIDs(t.Ref),
			OptionalRef:    toTaskIDs(t.OptionalRef),
			Harness:        t.Harness,
			Model:          t.Model,
			Effort:         t.Effort,
			SkipChecks:     t.SkipChecks,
			ChildRole:      t.ChildRole,
			ChildResources: t.ChildResources,
			Resources: model.Resources{
				CPU:            t.CPU,
				MemoryMiB:      t.MemoryMiB,
				TimeoutSeconds: t.TimeoutSeconds,
			},
			Placement: model.Placement{Node: model.NodeID(t.Node), Labels: maps.Clone(t.Labels)},
		}
		out[i] = model.ResolveTaskWith(runSpec, raw, model.ResolveOptions{
			ReadOnly:    t.ReadOnly,
			MaxChildren: t.MaxChildren,
		})
	}
	return out
}

func toTaskIDs(in []string) []model.TaskID {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.TaskID, len(in))
	for i, s := range in {
		out[i] = model.TaskID(s)
	}
	return out
}

// modelFamily returns a coarse provider/model family name for cross-family
// independence warnings (empty when unknown).
func modelFamily(harness, sel string) string {
	s := strings.ToLower(strings.TrimSpace(sel))
	if s != "" {
		if _, tail, ok := strings.Cut(s, "/"); ok {
			s = tail
		}
		switch {
		case strings.Contains(s, "gemini") || strings.Contains(s, "neon") || strings.Contains(s, "helium") || strings.Contains(s, "carbon"):
			return "gemini"
		case strings.Contains(s, "gpt-") || strings.Contains(s, "o1") || strings.Contains(s, "o3") || strings.Contains(s, "o4") || strings.Contains(s, "codex") || strings.Contains(s, "astra") || strings.Contains(s, "sol"):
			return "openai"
		case strings.Contains(s, "claude") || strings.Contains(s, "sonnet") || strings.Contains(s, "opus") || strings.Contains(s, "haiku"):
			return "claude"
		case strings.Contains(s, "deepseek"):
			return "deepseek"
		case strings.Contains(s, "mistral"):
			return "mistral"
		case strings.Contains(s, "qwen"):
			return "qwen"
		case strings.Contains(s, "muse"):
			return "muse"
		}
	}
	switch harness {
	case "agy":
		return "gemini"
	case "codex":
		return "openai"
	case "claude":
		return "claude"
	}
	return ""
}

func specSingleFamily(sp model.TaskSpec) string {
	var cands []string
	if len(sp.Models) > 0 {
		cands = sp.Models
	} else {
		cands = []string{sp.Model}
	}
	fam := ""
	for _, m := range cands {
		f := modelFamily(sp.Harness, m)
		if f == "" {
			return ""
		}
		if fam == "" {
			fam = f
		} else if fam != f {
			return ""
		}
	}
	return fam
}

// crossFamilyWarnings warns when an accept, finalize, review, or judge step
// resolves to the same model family as its upstream producer task(s).
func crossFamilyWarnings(specs []model.TaskSpec) []string {
	byID := make(map[model.TaskID]model.TaskSpec, len(specs))
	for _, sp := range specs {
		byID[sp.ID] = sp
	}
	var out []string
	seen := map[string]bool{}
	for _, sp := range specs {
		if sp.Stage != "accept" && sp.Stage != "finalize" && sp.Stage != "review" && sp.Stage != "judge" {
			continue
		}
		vfam := specSingleFamily(sp)
		if vfam == "" {
			continue
		}
		for _, dep := range slices.Concat(sp.From, sp.Ref) {
			up, ok := byID[dep]
			if !ok {
				continue
			}
			if up.Stage != "build" && up.Stage != "accept" {
				continue
			}
			ufam := specSingleFamily(up)
			if ufam != "" && ufam == vfam {
				msg := fmt.Sprintf("cross-family warning: %s (%s) shares model family %q with upstream %s (%s); independent verification works best across distinct families",
					sp.ID, cmpOr(sp.Role, sp.Harness), vfam, up.ID, cmpOr(up.Role, up.Harness))
				if !seen[msg] {
					seen[msg] = true
					out = append(out, msg)
				}
			}
		}
	}
	return out
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type flowCandidate struct {
	node  model.NodeID
	model string
	topo  map[string]api.ModelTopology
}

// gpuFlowWarnings inspects resolved DAG tasks against live fleet topology and
// leases, distinguishing sequential model switching (plus lease blocking) from
// unavoidable parallel GPU conflicts.
func gpuFlowWarnings(specs []model.TaskSpec, nodes []api.NodeView, leases []api.Lease, intendedLease string, targetRun model.RunID) []string {
	if len(specs) == 0 || len(nodes) == 0 {
		return nil
	}
	// Resolve feasible local candidates per task.
	candsByTask := make([][]flowCandidate, len(specs))
	idToIdx := make(map[model.TaskID]int, len(specs))
	for i, sp := range specs {
		idToIdx[sp.ID] = i
		candsByTask[i] = resolveFlowTaskCandidates(sp, nodes)
	}
	// Build transitive reachability over From, Ref, and OptionalRef.
	reach := make([][]bool, len(specs))
	for i := range specs {
		reach[i] = make([]bool, len(specs))
	}
	for i, sp := range specs {
		for _, dep := range slices.Concat(sp.From, sp.Ref, sp.OptionalRef) {
			if j, ok := idToIdx[dep]; ok {
				reach[j][i] = true
			}
		}
	}
	for k := range specs {
		for i := range specs {
			if !reach[i][k] {
				continue
			}
			for j := range specs {
				if reach[k][j] {
					reach[i][j] = true
				}
			}
		}
	}

	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}

	// Simulate intended/active run leases to flag downstream GPU blocking.
	var activeRunLeases []api.Lease
	for _, l := range leases {
		if l.ExclusiveNode {
			continue
		}
		if (intendedLease != "" && l.ID == intendedLease) || (targetRun != "" && l.Run == targetRun) {
			activeRunLeases = append(activeRunLeases, l)
		}
	}
	for i, sp := range specs {
		cands := candsByTask[i]
		if len(cands) == 0 {
			continue
		}
		for _, l := range activeRunLeases {
			allBlocked := true
			for _, c := range cands {
				if c.node != l.Node || !api.ModelsConflictGPU(c.topo, c.model, l.Model) {
					allBlocked = false
					break
				}
			}
			if allBlocked {
				add(fmt.Sprintf("lease conflict: lease %s on %s (%s) blocks task %s (%s) on shared %s unless released before that stage",
					l.ID, l.Node, l.Model, sp.ID, cands[0].model, api.SharedGPULabel(cands[0].topo, cands[0].model, l.Model)))
			}
		}
	}

	// Check pairs of tasks for sequential model switches vs unavoidable parallel conflicts.
	for i := 0; i < len(specs); i++ {
		ci := candsByTask[i]
		if len(ci) == 0 {
			continue
		}
		for j := i + 1; j < len(specs); j++ {
			cj := candsByTask[j]
			if len(cj) == 0 {
				continue
			}
			// Check whether ANY compatible simultaneous (non-conflicting) pair exists.
			compatible := false
			var sampleA, sampleB flowCandidate
			for _, a := range ci {
				for _, b := range cj {
					if a.node != b.node || !api.ModelsConflictGPU(a.topo, a.model, b.model) {
						compatible = true
						break
					}
					if sampleA.node == "" {
						sampleA, sampleB = a, b
					}
				}
				if compatible {
					break
				}
			}
			if compatible || sampleA.node == "" {
				continue
			}
			gpuLbl := api.SharedGPULabel(sampleA.topo, sampleA.model, sampleB.model)
			switch {
			case reach[i][j]:
				add(fmt.Sprintf("GPU switch required: sequential stages %s (%s) -> %s (%s) use mutually exclusive models on %s (%s)",
					specs[i].ID, sampleA.model, specs[j].ID, sampleB.model, sampleA.node, gpuLbl))
			case reach[j][i]:
				add(fmt.Sprintf("GPU switch required: sequential stages %s (%s) -> %s (%s) use mutually exclusive models on %s (%s)",
					specs[j].ID, sampleB.model, specs[i].ID, sampleA.model, sampleA.node, gpuLbl))
			default:
				add(fmt.Sprintf("GPU conflict: parallel tasks %s (%s) and %s (%s) have no compatible simultaneous placement on %s (%s) and will serialize or need retargeting",
					specs[i].ID, sampleA.model, specs[j].ID, sampleB.model, sampleA.node, gpuLbl))
			}
		}
	}
	return out
}

// flowModelKey keeps an omitted Pi selector in its own cohort. Its concrete
// model can differ by node and is resolved when computing available slots.
func flowModelKey(sp model.TaskSpec) string {
	if len(sp.Models) > 0 {
		return strings.Join(sp.Models, ",")
	}
	return sp.Model
}

// previewCapacityWarnings emits bounded, preview-only capacity advice when a
// homogeneous parallel local Pi build wave exceeds bounded warm free slots
// reported by /v1/economics. Abstains on unknown occupancy, queues, mixed
// cohorts, or wildcard selectors, and caps per-node contribution by shared
// harness headroom so aliases never double-count.
func previewCapacityWarnings(specs []model.TaskSpec, nodes []api.NodeView, econ *api.EconomicsResponse) []string {
	if econ == nil || len(econ.Candidates) == 0 {
		return nil
	}
	var builds []model.TaskSpec
	for _, sp := range specs {
		if sp.Stage == "build" && sp.Kind == model.KindAgent {
			builds = append(builds, sp)
		}
	}
	if len(builds) < 2 {
		return nil
	}
	first := builds[0]
	if first.Harness != "pi" {
		return nil
	}
	cohortKey := flowModelKey(first)
	if strings.Contains(cohortKey, "*") {
		return nil
	}
	for _, sp := range builds[1:] {
		if sp.Harness != "pi" || flowModelKey(sp) != cohortKey || sp.Placement.Node != first.Placement.Node || !maps.Equal(sp.Placement.Labels, first.Placement.Labels) {
			return nil
		}
	}
	cands := resolveFlowTaskCandidates(first, nodes)
	totalFree, ok := localModelWarmFreeSlots(cands, nodes, econ)
	if !ok {
		return nil
	}
	if len(builds) > totalFree {
		return []string{fmt.Sprintf(
			"capacity advice: %d parallel build slices exceed %d bounded warm local free slot(s) for %s (subject to CPU/memory and max_parallel caps); excess slices will queue",
			len(builds), totalFree, cmpOr(cohortKey, "Pi node defaults"),
		)}
	}
	return nil
}

// batchCapacityWarnings emits bounded warm-slot oversubscription advice when a
// batch declares multiple concurrent ready local Pi tasks targeting the same
// model/placement cohort and exceeding bounded warm free slots.
func batchCapacityWarnings(specs []model.TaskSpec, nodes []api.NodeView, econ *api.EconomicsResponse) []string {
	if econ == nil || len(econ.Candidates) == 0 || len(nodes) == 0 {
		return nil
	}
	type cohortID struct {
		modelKey string
		node     model.NodeID
		labels   string
	}
	cohorts := map[cohortID][]model.TaskSpec{}
	var order []cohortID
	for _, sp := range specs {
		if sp.Kind != model.KindAgent || sp.Hold || len(sp.From) > 0 || len(sp.Ref) > 0 || sp.Harness != "pi" {
			continue
		}
		mk := flowModelKey(sp)
		if strings.Contains(mk, "*") {
			continue
		}
		var lparts []string
		for k, v := range sp.Placement.Labels {
			lparts = append(lparts, k+"="+v)
		}
		slices.Sort(lparts)
		cid := cohortID{modelKey: mk, node: sp.Placement.Node, labels: strings.Join(lparts, ",")}
		if _, exists := cohorts[cid]; !exists {
			order = append(order, cid)
		}
		cohorts[cid] = append(cohorts[cid], sp)
	}
	var out []string
	for _, cid := range order {
		group := cohorts[cid]
		if len(group) < 2 {
			continue
		}
		cands := resolveFlowTaskCandidates(group[0], nodes)
		totalFree, ok := localModelWarmFreeSlots(cands, nodes, econ)
		if !ok || len(group) <= totalFree {
			continue
		}
		label := cmpOr(cid.modelKey, "Pi node defaults")
		if totalFree > 0 {
			waves := (len(group) + totalFree - 1) / totalFree
			out = append(out, fmt.Sprintf(
				"capacity advice: %d concurrent ready task(s) exceed %d bounded warm local free slot(s) for %s (~%d waves; excess tasks will queue)",
				len(group), totalFree, label, waves,
			))
		} else {
			out = append(out, fmt.Sprintf(
				"capacity advice: %d concurrent ready task(s) for %s have 0 bounded warm local free slots right now (excess tasks will queue)",
				len(group), label,
			))
		}
	}
	return out
}

func localModelWarmFreeSlots(cands []flowCandidate, nodes []api.NodeView, econ *api.EconomicsResponse) (int, bool) {
	if len(cands) == 0 || econ == nil || len(econ.Candidates) == 0 {
		return 0, false
	}
	type nodeModelKey struct {
		node  string
		model string
	}
	econByNM := make(map[nodeModelKey]api.CandidateEconomics, len(econ.Candidates))
	for _, c := range econ.Candidates {
		if c.Harness == "pi" && c.Locality == "local" {
			econByNM[nodeModelKey{c.Node, c.Model}] = c
		}
	}
	perNodeFree := map[string]int{}
	perNodeHarnessCap := map[string]int{}
	matchedReady := 0
	seenNM := map[nodeModelKey]bool{}
	for _, fc := range cands {
		k := nodeModelKey{string(fc.node), fc.model}
		if seenNM[k] {
			continue
		}
		seenNM[k] = true
		ce, ok := econByNM[k]
		if !ok {
			continue
		}
		capInfo := ce.Capacity
		if capInfo.InferenceState != api.ModelReady {
			continue
		}
		if (capInfo.InferenceBusy != nil && *capInfo.InferenceBusy == -1) || capInfo.InferenceQueued > 0 || capInfo.EffectiveFreeSlots == nil {
			return 0, false
		}
		free := max(0, *capInfo.EffectiveFreeSlots)
		if capInfo.InferenceSlots > 0 && capInfo.InferenceBusy != nil {
			occ := max(*capInfo.InferenceBusy, capInfo.ActiveSwarmAttempts)
			probeFree := max(0, capInfo.InferenceSlots-occ)
			free = min(free, probeFree)
		}
		perNodeFree[k.node] += free
		if capInfo.HarnessFreeSlots != nil {
			hc := max(0, *capInfo.HarnessFreeSlots)
			if prev, exists := perNodeHarnessCap[k.node]; !exists || hc < prev {
				perNodeHarnessCap[k.node] = hc
			}
		}
		matchedReady++
	}
	if matchedReady == 0 {
		return 0, false
	}
	totalFree := 0
	for n, f := range perNodeFree {
		if hc, ok := perNodeHarnessCap[n]; ok && f > hc {
			f = hc
		}
		totalFree += f
	}
	return totalFree, true
}

func resolveFlowTaskCandidates(sp model.TaskSpec, nodes []api.NodeView) []flowCandidate {
	if sp.Kind != model.KindAgent || sp.Harness != "pi" {
		return nil
	}
	wants := sp.Models
	if len(wants) == 0 {
		wants = []string{sp.Model}
	}
	var out []flowCandidate
	for _, n := range nodes {
		if n.State != api.NodeReady {
			continue
		}
		if sp.Placement.Node != "" && n.ID != sp.Placement.Node {
			continue
		}
		labelsOK := true
		for k, v := range sp.Placement.Labels {
			if n.Info.Labels[k] != v {
				labelsOK = false
				break
			}
		}
		if !labelsOK {
			continue
		}
		hs := n.Info.Harnesses["pi"]
		if !hs.Installed || !hs.Ready {
			continue
		}
		for _, want := range wants {
			concrete, _, ok := hs.ResolveModel(want)
			if !ok {
				continue
			}
			// Slot counts can be known without GPU topology. Only GPU
			// conflict checks require that extra information.
			out = append(out, flowCandidate{node: n.ID, model: concrete, topo: n.Info.ModelTopology})
		}
	}
	return out
}
