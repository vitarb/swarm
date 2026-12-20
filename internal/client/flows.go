package client

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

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

	if r.Workspace == "none" && !meta.ScratchOK {
		return nil, fmt.Errorf("flow %q requires a repository checkout and cannot run with workspace: \"none\"", baseName)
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
		Goal: r.Goal, NewRun: r.NewRun, Run: r.Run, MaxTasks: r.MaxTasks, Workspace: r.Workspace,
		ExternalFrom: r.From, ExternalRef: r.Ref,
	}, cfg)
	if err != nil {
		return nil, err
	}
	target := targetInfo.view
	if target != nil && target.Run.Spec.Workspace.Scratch && !meta.ScratchOK {
		return nil, fmt.Errorf("flow %q requires a repository run, but target run %s is a scratch run", baseName, target.Run.ID)
	}

	// Resolve roles against target run's frozen spec (or effective config for a new run).
	var availRoles map[string]model.RoleSpec
	var remainingBudget int
	var targetRunID string
	if target != nil {
		availRoles = target.Run.Spec.Roles
		remainingBudget = max(0, target.Run.Spec.Policy.MaxTasks-target.Run.AgentTasks())
		targetRunID = string(target.Run.ID)
	} else {
		availRoles = targetInfo.spec.Roles
		remainingBudget = targetInfo.spec.Policy.MaxTasks
	}

	// Pick collision-resistant prefix.
	prefix := r.Prefix
	if prefix == "" {
		prefix = pickFlowPrefix(meta.ShortPrefix, target, views)
	}

	// Build expanded DAG tasks. For sliced implement-accept, omit the separate
	// serial integrate step by default and fuse mechanical merging directly into
	// writable accept unless the caller/preset explicitly configured integrate
	// (via roles.integrate or step_resources.integrate).
	hasIntStepRes := false
	if ir, ok := r.StepResources["integrate"]; ok && (ir.CPU > 0 || ir.MemoryMiB > 0 || ir.TimeoutSeconds > 0) {
		hasIntStepRes = true
	}
	separateIntegrate := mergedRoles["integrate"] != "" || hasIntStepRes
	tasks, roleWarnings, err := buildFlowTasks(meta, flowBuildArgs{
		Prefix:            prefix,
		Task:              strings.TrimSpace(r.Task),
		Slices:            r.Slices,
		Roles:             mergedRoles,
		AvailRoles:        availRoles,
		StepResources:     r.StepResources,
		Gate:              gate,
		SeparateIntegrate: separateIntegrate,
		From:              r.From,
		Ref:               r.Ref,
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
	for _, t := range tasks {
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

	warnings := append([]string{}, roleWarnings...)
	budgetKnown := target != nil || targetInfo.spec.Policy.MaxTasks > 0
	if budgetKnown && len(tasks) > remainingBudget {
		warnings = append(warnings, fmt.Sprintf("flow expands to %d tasks, exceeding remaining run budget (%d)", len(tasks), remainingBudget))
	}

	if r.Preview {
		previews := make([]FlowTaskPreview, len(tasks))
		for i, t := range tasks {
			previews[i] = FlowTaskPreview{
				ID:             t.ID,
				Title:          t.Title,
				Role:           t.Role,
				Stage:          t.Stage,
				Track:          t.Track,
				ReadOnly:       taskIsReadOnly(availRoles, t.ReadOnly, t.Role),
				SkipChecks:     t.SkipChecks,
				Hold:           t.Hold,
				Isolated:       t.Isolated,
				CPU:            t.CPU,
				MemoryMiB:      t.MemoryMiB,
				TimeoutSeconds: t.TimeoutSeconds,
				From:           slices.Clone(t.From),
				FromConflict:   t.FromConflict,
				Ref:            slices.Clone(t.Ref),
			}
		}
		return &SpawnFlowResult{
			Run:             targetRunID,
			Flow:            flowName,
			Prefix:          prefix,
			Preview:         true,
			TaskCount:       len(tasks),
			RemainingBudget: remainingBudget,
			Tasks:           previews,
			Warnings:        warnings,
		}, nil
	}

	batchRes, err := s.SpawnBatch(ctx, SpawnBatchRequest{
		Goal:      r.Goal,
		NewRun:    r.NewRun,
		Run:       r.Run,
		MaxTasks:  r.MaxTasks,
		Workspace: r.Workspace,
		Lease:     r.Lease,
		Key:       r.Key,
		Tasks:     tasks,
	})
	if err != nil {
		return nil, err
	}
	allWarnings := append(warnings, batchRes.Warnings...)
	rem := remainingBudget
	if nv := s.view(model.RunID(batchRes.Run)); nv != nil {
		rem = max(0, nv.Run.Spec.Policy.MaxTasks-nv.Run.AgentTasks())
	}
	return &SpawnFlowResult{
		Run:             batchRes.Run,
		Flow:            flowName,
		Prefix:          prefix,
		TaskCount:       len(batchRes.Agents),
		RemainingBudget: rem,
		Agents:          batchRes.Agents,
		Warnings:        allWarnings,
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
	Prefix            string
	Task              string
	Slices            []FlowSlice
	Roles             map[string]string
	AvailRoles        map[string]model.RoleSpec
	StepResources     map[string]FlowResources
	Gate              bool
	SeparateIntegrate bool
	From              []string
	Ref               []string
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
	case "plan-review":
		tasks, err = buildPlanReviewFlow(a, &warnings)
	case "implement-review":
		tasks, err = buildImplementReviewFlow(a, &warnings)
	case "implement-accept":
		tasks, err = buildImplementAcceptFlow(a, &warnings)
	case "implement-concurrent":
		tasks, err = buildImplementConcurrentFlow(a, &warnings)
	case "scout-build":
		tasks, err = buildScoutBuildFlow(a, &warnings)
	case "compare-judge":
		tasks, err = buildCompareJudgeFlow(a, &warnings)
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

func buildPlanReviewFlow(a flowBuildArgs, warn *[]string) ([]BatchTaskSpec, error) {
	planID, err := flowTaskID(a.Prefix, "plan")
	if err != nil {
		return nil, err
	}
	reviseID, err := flowTaskID(a.Prefix, "revise")
	if err != nil {
		return nil, err
	}
	planRole, planRO, err := resolveFlowRole("plan", "architect", true, a.Roles["plan"], a.AvailRoles, warn)
	if err != nil {
		return nil, err
	}
	reviseRole, reviseRO, err := resolveFlowRole("revise", "architect", true, a.Roles["revise"], a.AvailRoles, warn)
	if err != nil {
		return nil, err
	}

	tasks := []BatchTaskSpec{
		{
			ID:       planID,
			Title:    titleOf("Plan: " + a.Task),
			Role:     planRole,
			Stage:    "plan",
			Track:    a.Prefix,
			ReadOnly: planRO,
			From:     slices.Clone(a.From),
			Ref:      slices.Clone(a.Ref),
			Task: fmt.Sprintf(
				"Author a concrete, verifiable engineering plan for the task below.\n"+
					"Write the full plan to /publish/plan.md (architecture, affected files, edge cases, acceptance criteria, and verification steps), and end with a concise summary.\n\n"+
					"Task:\n%s",
				a.Task,
			),
		},
	}

	var reviewIDs []string
	if len(a.Slices) == 0 {
		revID, err := flowTaskID(a.Prefix, "review")
		if err != nil {
			return nil, err
		}
		revRole, revRO, err := resolveFlowRole("review", "reviewer", true, a.Roles["review"], a.AvailRoles, warn)
		if err != nil {
			return nil, err
		}
		reviewIDs = append(reviewIDs, revID)
		tasks = append(tasks, BatchTaskSpec{
			ID:       revID,
			Title:    titleOf("Review plan: " + a.Task),
			Role:     revRole,
			Stage:    "review",
			Track:    a.Prefix,
			ReadOnly: revRO,
			Ref:      append([]string{planID}, a.Ref...),
			Task: fmt.Sprintf(
				"Critically audit the plan produced by %s against the repository and task requirements.\n"+
					"Read /inputs/%s/plan.md (fallback: /inputs/%s/result.md). If the plan evidence is missing or empty, REFUSE approval and report exactly what is missing.\n"+
					"Write severity-ranked findings (P0/P1/P2 with concrete fixes) and an explicit final verdict line (VERDICT: APPROVE or VERDICT: REVISE) to /publish/review.md.\n\n"+
					"Task:\n%s",
				planID, planID, planID, a.Task,
			),
		})
	} else {
		for i, sl := range a.Slices {
			suf := sl.ID
			if suf == "" {
				suf = "review-" + strconv.Itoa(i+1)
			}
			revID, err := flowTaskID(a.Prefix, suf)
			if err != nil {
				return nil, err
			}
			expRole := sl.Role
			if expRole == "" {
				expRole = a.Roles["review"]
			}
			revRole, revRO, err := resolveFlowRole("review", "reviewer", true, expRole, a.AvailRoles, warn)
			if err != nil {
				return nil, err
			}
			reviewIDs = append(reviewIDs, revID)
			tasks = append(tasks, BatchTaskSpec{
				ID:             revID,
				Title:          titleOf("Review (" + suf + "): " + sl.Task),
				Role:           revRole,
				Stage:          "review",
				Track:          a.Prefix,
				Isolated:       true, // independent reviewers must not bias each other
				ReadOnly:       revRO,
				Harness:        sl.Harness,
				Model:          sl.Model,
				Effort:         sl.Effort,
				CPU:            sl.CPU,
				MemoryMiB:      sl.MemoryMiB,
				TimeoutSeconds: sl.TimeoutSeconds,
				Ref:            append([]string{planID}, a.Ref...),
				Task: fmt.Sprintf(
					"Critically audit the plan produced by %s with the specific review focus below.\n"+
						"Read /inputs/%s/plan.md (fallback: /inputs/%s/result.md). If the plan evidence is missing or empty, REFUSE approval and report what is missing.\n"+
						"Write severity-ranked findings and an explicit final verdict line (VERDICT: APPROVE or VERDICT: REVISE) to /publish/review.md.\n\n"+
						"Review focus:\n%s\n\nOverall task:\n%s",
					planID, planID, planID, sl.Task, a.Task,
				),
			})
		}
	}

	var reviewPaths []string
	for _, id := range reviewIDs {
		reviewPaths = append(reviewPaths, fmt.Sprintf("/inputs/%s/review.md (fallback: /inputs/%s/result.md)", id, id))
	}
	reviseRefs := append([]string{planID}, reviewIDs...)
	reviseRefs = append(reviseRefs, a.Ref...)
	tasks = append(tasks, BatchTaskSpec{
		ID:       reviseID,
		Title:    titleOf("Revise plan: " + a.Task),
		Role:     reviseRole,
		Stage:    "revise",
		Track:    a.Prefix,
		Hold:     a.Gate,
		ReadOnly: reviseRO,
		Ref:      reviseRefs,
		Task: fmt.Sprintf(
			"Revise the plan from /inputs/%s/plan.md (fallback: /inputs/%s/result.md) to address every valid finding from %s.\n"+
				"Write the updated standalone plan to /publish/plan.md and summarize every resolved finding or justified pushback.\n\n"+
				"Task:\n%s",
			planID, planID, strings.Join(reviewPaths, ", "), a.Task,
		),
	})
	return tasks, nil
}

func buildImplementReviewFlow(a flowBuildArgs, warn *[]string) ([]BatchTaskSpec, error) {
	return buildCodeDeliveryChain(a, "", false, warn)
}

func buildImplementAcceptFlow(a flowBuildArgs, warn *[]string) ([]BatchTaskSpec, error) {
	useSeparateIntegrate := len(a.Slices) > 0 && a.SeparateIntegrate
	downstreamLabel := "accept"
	if useSeparateIntegrate {
		downstreamLabel = "integrate"
	}
	tasks, outIDs, buildRefs, sliceSpecs, err := buildCodeBuilders(a, "", false, downstreamLabel, warn)
	if err != nil {
		return nil, err
	}

	var acceptFrom []string
	var acceptFromConflict string
	fused := len(a.Slices) > 0 && !useSeparateIntegrate
	if useSeparateIntegrate {
		intTask, err := buildIntegrateTask(a, outIDs, buildRefs, warn)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, intTask)
		acceptFrom = []string{intTask.ID}
	} else if fused {
		acceptFrom = outIDs
		acceptFromConflict = "ref"
	} else {
		acceptFrom = outIDs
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
				"1. Orient in one batch: inspect `/inputs/_index.json` (if present), slice handoff summaries, the requirements below, and the combined upstream diff (`git diff swarm-base..HEAD` when available, else `/inputs/<id>/diff.patch`). Read independent source definitions and searches in parallel batches rather than sequential single-file turns; skip individual merged `diff.patch` files unless checking attribution. If any slice conflicted and was demoted, inspect `/inputs/_conflicts/manifest.json` (when present) and reconcile ALL of its changes—including non-conflicting files—before auditing. If implementation evidence for any slice is missing or empty, write `VERDICT: NEEDS_WORK` and report exactly what is missing.\n"+
				"2. Prioritize audit depth by risk: (a) missing/empty requirements, (b) demoted conflicts and shared-interface consistency, (c) cross-slice wiring and structural concurrency, lifecycle/cleanup, resource-bound, and error-handling invariants, and (d) unsupported claims or thin tests.\n"+
				"3. Fix every P0/P1 defect and structural invariant violation directly in /workspace—you are explicitly authorized to refactor flawed implementations and edit supporting files outside the initial slice diff when needed to eliminate a root cause (avoid unrelated cosmetic churn). Use focused tests while iterating, inspect your final delta, and run required final verification not already covered by post-run auto-checks once on the final tree (run independent test suites in parallel when safe; repeat only on failure or concurrency risk).\n"+
				"4. Write a concise, evidence-based severity-ranked findings and incorporated-fixes report ending with `VERDICT: ACCEPTED` or `VERDICT: NEEDS_WORK` to /publish/acceptance_review.md.\n%s\nOverall task:\n%s",
			strings.Join(outIDs, ", "), sliceBlock, a.Task,
		)
	} else {
		buildOutID := acceptFrom[0]
		acceptPrompt = fmt.Sprintf(
			"Perform a focused, adversarial acceptance review and root-cause fix pass on the implementation from %s.\n"+
				"1. Orient in one batch: inspect `/inputs/_index.json` (if present), the handoff summary, the requirements below, and the upstream diff (`git diff swarm-base..HEAD` when available, else `/inputs/%s/diff.patch`). Read independent source definitions and searches in parallel batches rather than sequential single-file turns; consult `/inputs/%s/result.md` only as needed. If implementation evidence is missing or empty, write `VERDICT: NEEDS_WORK` and report exactly what is missing.\n"+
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
	ownerID, err := flowTaskID(a.Prefix, "owner")
	if err != nil {
		return nil, err
	}
	ownerRole, ownerRO, err := resolveFlowRole("accept", "architect", false, a.Roles["accept"], a.AvailRoles, warn)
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
	var sliceHint strings.Builder
	if len(a.Slices) > 0 {
		sliceHint.WriteString("\nSuggested independent work items (delegate or absorb directly as appropriate):\n")
		for i, sl := range a.Slices {
			id := sl.ID
			if id == "" {
				id = fmt.Sprintf("slice-%d", i+1)
			}
			fmt.Fprintf(&sliceHint, "- %s: %s\n", id, sl.Task)
		}
	}
	prompt := fmt.Sprintf(
		"## Delegation Target\n"+
			"- For genuinely independent subsystems, you may batch-delegate up to %d children via `swarm plan --file /tmp/children.json` with `{\"tasks\": [{\"id\": ..., %s\"skip_checks\": true%s, \"task\": ...}]}`.\n"+
			"- If requirements are small or tightly coupled in the same shared files, implement them directly in `/workspace` without spawning children.\n"+
			"- When delegating, include the relevant original requirements verbatim (never drop invariants) and keep final cross-boundary integration and requirement-by-requirement verification in `/workspace`.\n%s\n%s",
		maxChildren, roleField, childResHint, sliceHint.String(), a.Task,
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
		From:        slices.Clone(a.From),
		Ref:         slices.Clone(a.Ref),
		Task:        prompt,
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
			ownerID, ownerID, sliceHint.String(), a.Task,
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

func buildScoutBuildFlow(a flowBuildArgs, warn *[]string) ([]BatchTaskSpec, error) {
	scoutID, err := flowTaskID(a.Prefix, "scout")
	if err != nil {
		return nil, err
	}
	scoutRole, scoutRO, err := resolveFlowRole("scout", "scout", true, a.Roles["scout"], a.AvailRoles, warn)
	if err != nil {
		return nil, err
	}
	scout := BatchTaskSpec{
		ID:       scoutID,
		Title:    titleOf("Scout: " + a.Task),
		Role:     scoutRole,
		Stage:    "scout",
		Track:    a.Prefix,
		ReadOnly: scoutRO,
		From:     slices.Clone(a.From),
		Ref:      slices.Clone(a.Ref),
		Task: fmt.Sprintf(
			"Map the relevant code paths, contracts, tests, and pitfalls for the task below without modifying repository files.\n"+
				"Write a concise, evidence-grounded map (exact file paths, symbols, test commands, and recommended implementation boundaries) to /publish/map.md.\n\n"+
				"Task:\n%s",
			a.Task,
		),
	}
	rest, err := buildCodeDeliveryChain(a, scoutID, a.Gate, warn)
	if err != nil {
		return nil, err
	}
	return append([]BatchTaskSpec{scout}, rest...), nil
}

type builtSliceSpec struct {
	id   string
	task string
}

// buildCodeBuilders builds the single-impl or parallel-slices builder wave
// without appending an integrate task, so callers (such as fused
// implement-accept) can wire downstream consumers directly or append integrate.
func buildCodeBuilders(a flowBuildArgs, scoutID string, holdBuild bool, downstreamLabel string, warn *[]string) ([]BatchTaskSpec, []string, []string, []builtSliceSpec, error) {
	buildRefs := slices.Clone(a.Ref)
	scoutHint := ""
	if scoutID != "" {
		buildRefs = append([]string{scoutID}, buildRefs...)
		scoutHint = fmt.Sprintf("Read /inputs/%s/map.md (fallback: /inputs/%s/result.md) first for codebase context.\n", scoutID, scoutID)
	}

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
			Hold:     holdBuild,
			ReadOnly: implRO,
			From:     slices.Clone(a.From),
			Ref:      buildRefs,
			Task: fmt.Sprintf(
				"%sImplement the task below cleanly and run targeted tests for changed packages synchronously (do not background test commands or run full-repo race suites inside the sandbox; Swarm checks run automatically).\n\nTask:\n%s",
				scoutHint, a.Task,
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
			Hold:           holdBuild,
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
				"%sImplement your owned slice cleanly without editing unrelated files, leave concise persistent unit/regression tests covering your owned behavior (unless slice instructions restrict test file edits), run ONLY focused tests for your changed files/packages synchronously (skip unrelated subpackages and full-repo race suites; downstream %s owns full verification), coordinate shared interfaces with currently-running siblings via `swarm message peers` if needed (`peers` only reaches active siblings), and end with a terse 4-bullet handoff (to /publish/ or your final summary: requirements/symbols, tests added, focused verification results, caveats).\n\n"+
					"Your slice:\n%s\n\nOverall task:\n%s",
				scoutHint, downstreamLabel, sl.Task, a.Task,
			),
		})
	}
	return tasks, outIDs, buildRefs, sliceSpecs, nil
}

func buildIntegrateTask(a flowBuildArgs, workerIDs, buildRefs []string, warn *[]string) (BatchTaskSpec, error) {
	intID, err := flowTaskID(a.Prefix, "integrate")
	if err != nil {
		return BatchTaskSpec{}, err
	}
	intRole, intRO, err := resolveFlowRole("integrate", "worker", false, a.Roles["integrate"], a.AvailRoles, warn)
	if err != nil {
		return BatchTaskSpec{}, err
	}
	return BatchTaskSpec{
		ID:           intID,
		Title:        titleOf("Integrate: " + a.Task),
		Role:         intRole,
		Stage:        "integrate",
		Track:        a.Prefix,
		ReadOnly:     intRO,
		From:         workerIDs,
		FromConflict: "ref",
		Ref:          buildRefs,
		Task: fmt.Sprintf(
			"Integrate the parallel slices (%s) cleanly. If any slice was demoted to /inputs/<id>/diff.patch due to merge conflicts, reconcile all of its changes (including non-conflicting files) carefully.\n"+
				"Run end-to-end verification tests across all integrated changes and summarize the final diff and test results.\n\nOverall task:\n%s",
			strings.Join(workerIDs, ", "), a.Task,
		),
	}, nil
}

// buildCodeUnits builds the shared single-impl or parallel-slices + integrate
// prefix reused by implement-review and scout-build.
func buildCodeUnits(a flowBuildArgs, scoutID string, holdBuild bool, warn *[]string) ([]BatchTaskSpec, string, []string, []builtSliceSpec, error) {
	tasks, outIDs, buildRefs, sliceSpecs, err := buildCodeBuilders(a, scoutID, holdBuild, "integrate", warn)
	if err != nil {
		return nil, "", nil, nil, err
	}
	if len(a.Slices) == 0 {
		return tasks, outIDs[0], buildRefs, sliceSpecs, nil
	}
	intTask, err := buildIntegrateTask(a, outIDs, buildRefs, warn)
	if err != nil {
		return nil, "", nil, nil, err
	}
	tasks = append(tasks, intTask)
	return tasks, intTask.ID, buildRefs, sliceSpecs, nil
}

// buildCodeDeliveryChain builds the shared build -> [integrate] -> review ->
// gated-fix chain used by both implement-review and scout-build.
func buildCodeDeliveryChain(a flowBuildArgs, scoutID string, holdBuild bool, warn *[]string) ([]BatchTaskSpec, error) {
	reviewID, err := flowTaskID(a.Prefix, "review")
	if err != nil {
		return nil, err
	}
	fixID, err := flowTaskID(a.Prefix, "fix")
	if err != nil {
		return nil, err
	}

	tasks, buildOutID, buildRefs, _, err := buildCodeUnits(a, scoutID, holdBuild, warn)
	if err != nil {
		return nil, err
	}

	revRole, revRO, err := resolveFlowRole("review", "reviewer", true, a.Roles["review"], a.AvailRoles, warn)
	if err != nil {
		return nil, err
	}
	tasks = append(tasks, BatchTaskSpec{
		ID:       reviewID,
		Title:    titleOf("Review: " + a.Task),
		Role:     revRole,
		Stage:    "review",
		Track:    a.Prefix,
		ReadOnly: revRO,
		From:     []string{buildOutID},
		Ref:      buildRefs,
		Task: fmt.Sprintf(
			"Review the implementation from %s.\n"+
				"Inspect /workspace, /inputs/%s/diff.patch (when present), and /inputs/%s/result.md. If implementation evidence is missing or empty, REFUSE approval and state what is missing.\n"+
				"Run relevant checks/tests read-only if needed without modifying /workspace. Write severity-ranked findings and an explicit final verdict line (VERDICT: APPROVE or VERDICT: REVISE) to /publish/review.md.\n\n"+
				"Task:\n%s",
			buildOutID, buildOutID, buildOutID, a.Task,
		),
	})

	fixRole, fixRO, err := resolveFlowRole("fix", "worker", false, a.Roles["fix"], a.AvailRoles, warn)
	if err != nil {
		return nil, err
	}
	fixRefs := append([]string{reviewID}, buildRefs...)
	tasks = append(tasks, BatchTaskSpec{
		ID:       fixID,
		Title:    titleOf("Fix findings: " + a.Task),
		Role:     fixRole,
		Stage:    "fix",
		Track:    a.Prefix,
		Hold:     a.Gate,
		ReadOnly: fixRO,
		From:     []string{buildOutID},
		Ref:      fixRefs,
		Task: fmt.Sprintf(
			"Read /inputs/%s/review.md (fallback: /inputs/%s/result.md) and fix every valid finding cleanly.\n"+
				"Re-run relevant tests and verification, and summarize each finding addressed.\n\n"+
				"Task:\n%s",
			reviewID, reviewID, a.Task,
		),
	})

	return tasks, nil
}

func buildCompareJudgeFlow(a flowBuildArgs, warn *[]string) ([]BatchTaskSpec, error) {
	slicesIn := a.Slices
	if len(slicesIn) == 1 {
		return nil, errors.New("compare-judge requires at least 2 slices (or omit slices for 2 default options)")
	}
	if len(slicesIn) == 0 {
		slicesIn = []FlowSlice{
			{ID: "opt-1", Task: "Propose a pragmatic minimal-change approach optimizing for simplicity and low risk."},
			{ID: "opt-2", Task: "Propose a clean target-state approach optimizing for long-term architecture and extensibility."},
		}
	}

	var tasks []BatchTaskSpec
	optIDs := make([]string, 0, len(slicesIn))
	for i, sl := range slicesIn {
		suf := sl.ID
		if suf == "" {
			suf = "opt-" + strconv.Itoa(i+1)
		}
		oid, err := flowTaskID(a.Prefix, suf)
		if err != nil {
			return nil, err
		}
		expRole := sl.Role
		if expRole == "" {
			expRole = a.Roles["option"]
		}
		optRole, optRO, err := resolveFlowRole("option", "architect", true, expRole, a.AvailRoles, warn)
		if err != nil {
			return nil, err
		}
		optIDs = append(optIDs, oid)
		tasks = append(tasks, BatchTaskSpec{
			ID:             oid,
			Title:          titleOf("Option (" + suf + "): " + sl.Task),
			Role:           optRole,
			Stage:          "option",
			Track:          a.Prefix,
			Isolated:       true, // independent options must not cross-contaminate via peers
			ReadOnly:       optRO,
			Harness:        sl.Harness,
			Model:          sl.Model,
			Effort:         sl.Effort,
			CPU:            sl.CPU,
			MemoryMiB:      sl.MemoryMiB,
			TimeoutSeconds: sl.TimeoutSeconds,
			From:           slices.Clone(a.From),
			Ref:            slices.Clone(a.Ref),
			Task: fmt.Sprintf(
				"Independently develop your proposal for the task below using the specific angle given.\n"+
					"Write your complete proposal (design, tradeoffs, risks, and concrete steps) to /publish/proposal.md and summarize concisely.\n\n"+
					"Angle:\n%s\n\nTask:\n%s",
				sl.Task, a.Task,
			),
		})
	}

	judgeID, err := flowTaskID(a.Prefix, "judge")
	if err != nil {
		return nil, err
	}
	judgeRole, judgeRO, err := resolveFlowRole("judge", "architect", true, a.Roles["judge"], a.AvailRoles, warn)
	if err != nil {
		return nil, err
	}
	var propPaths []string
	for _, id := range optIDs {
		propPaths = append(propPaths, fmt.Sprintf("/inputs/%s/proposal.md (fallback: /inputs/%s/result.md)", id, id))
	}
	judgeRefs := append(slices.Clone(optIDs), a.Ref...)
	tasks = append(tasks, BatchTaskSpec{
		ID:       judgeID,
		Title:    titleOf("Judge options: " + a.Task),
		Role:     judgeRole,
		Stage:    "judge",
		Track:    a.Prefix,
		ReadOnly: judgeRO,
		Ref:      judgeRefs,
		Task: fmt.Sprintf(
			"Compare all proposals objectively: %s.\n"+
				"If any option's proposal evidence is missing or empty, refuse to declare a winner for missing evidence and report what is absent.\n"+
				"Write a decisive comparison matrix, explicit recommendation, and concrete acceptance criteria to /publish/verdict.md.\n\n"+
				"Task:\n%s",
			strings.Join(propPaths, ", "), a.Task,
		),
	})
	return tasks, nil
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
// overrides with precedence: slice > step_resources[step] > flow > role/defaults.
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
	}
}
