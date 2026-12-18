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

type builtInFlowMeta struct {
	Name        string
	ShortPrefix string
	Description string
	Steps       []string
	ScratchOK   bool
}

var builtInFlowList = []builtInFlowMeta{
	{
		Name:        "plan-review",
		ShortPrefix: "plan",
		Description: "Author plan -> independent review -> gated revise (read-only; works in repo or scratch)",
		Steps:       []string{"plan", "review", "revise"},
		ScratchOK:   true,
	},
	{
		Name:        "implement-review",
		ShortPrefix: "impl",
		Description: "Implement (or parallel slices + integrate) -> read-only review -> gated fix",
		Steps:       []string{"impl", "integrate", "review", "fix"},
		ScratchOK:   false,
	},
	{
		Name:        "scout-build",
		ShortPrefix: "scout",
		Description: "Read-only scout -> gated build (single or parallel slices + integrate) -> review -> gated fix",
		Steps:       []string{"scout", "impl", "integrate", "review", "fix"},
		ScratchOK:   false,
	},
	{
		Name:        "compare-judge",
		ShortPrefix: "cmp",
		Description: "Parallel isolated options -> judge verdict (read-only; works in repo or scratch)",
		Steps:       []string{"option", "judge"},
		ScratchOK:   true,
	},
}

func builtInFlowByName(name string) (builtInFlowMeta, bool) {
	for _, f := range builtInFlowList {
		if f.Name == name {
			return f, true
		}
	}
	return builtInFlowMeta{}, false
}

// flowInfos returns the compact sorted list of available built-in flows and
// configured [flows.<name>] presets for StatusResult.
func flowInfos(cfg *config.Config) []FlowInfo {
	byName := make(map[string]FlowInfo, len(builtInFlowList))
	for _, f := range builtInFlowList {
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
				if meta, ok := builtInFlowByName(base); ok {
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

	// Resolve preset or built-in flow.
	baseName := flowName
	gate := true
	mergedRoles := map[string]string{}
	if cfg != nil {
		if preset, ok := cfg.Flows[flowName]; ok {
			if preset.Flow != "" {
				baseName = preset.Flow
			}
			if preset.Gate != nil {
				gate = *preset.Gate
			}
			maps.Copy(mergedRoles, preset.Roles)
		}
	}
	meta, ok := builtInFlowByName(baseName)
	if !ok {
		avail := flowNames(cfg)
		return nil, fmt.Errorf("unknown flow %q; available flows: %s", flowName, strings.Join(avail, ", "))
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

	// Build expanded DAG tasks.
	tasks, err := buildFlowTasks(meta, flowBuildArgs{
		Prefix:     prefix,
		Task:       strings.TrimSpace(r.Task),
		Slices:     r.Slices,
		Roles:      mergedRoles,
		AvailRoles: availRoles,
		Gate:       gate,
		From:       r.From,
		Ref:        r.Ref,
	})
	if err != nil {
		return nil, err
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

	var warnings []string
	if remainingBudget > 0 && len(tasks) > remainingBudget {
		warnings = append(warnings, fmt.Sprintf("flow expands to %d tasks, exceeding remaining run budget (%d)", len(tasks), remainingBudget))
	}

	if r.Preview {
		previews := make([]FlowTaskPreview, len(tasks))
		for i, t := range tasks {
			previews[i] = FlowTaskPreview{
				ID:         t.ID,
				Title:      t.Title,
				Role:       t.Role,
				Stage:      t.Stage,
				Track:      t.Track,
				ReadOnly:   taskIsReadOnly(availRoles, t.ReadOnly, t.Role),
				SkipChecks: t.SkipChecks,
				Hold:       t.Hold,
				Isolated:   t.Isolated,
				From:       slices.Clone(t.From),
				Ref:        slices.Clone(t.Ref),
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
	Prefix     string
	Task       string
	Slices     []FlowSlice
	Roles      map[string]string
	AvailRoles map[string]model.RoleSpec
	Gate       bool
	From       []string
	Ref        []string
}

func resolveFlowRole(step, defaultRole string, defaultRO bool, explicit string, avail map[string]model.RoleSpec) (role string, ro *bool, err error) {
	if explicit != "" {
		rs, ok := avail[explicit]
		if !ok {
			known := slices.Sorted(maps.Keys(avail))
			if len(known) == 0 {
				return "", nil, fmt.Errorf("step %q requested role %q, but no roles are configured in the target run", step, explicit)
			}
			return "", nil, fmt.Errorf("step %q requested unknown role %q (available: %s)", step, explicit, strings.Join(known, ", "))
		}
		if defaultRO {
			ro = new(true)
		} else if rs.ReadOnly != nil {
			ro = new(*rs.ReadOnly)
		} else {
			ro = new(false)
		}
		return explicit, ro, nil
	}
	if _, ok := avail[defaultRole]; ok {
		return defaultRole, new(defaultRO), nil
	}
	return "", new(defaultRO), nil
}

func buildFlowTasks(meta builtInFlowMeta, a flowBuildArgs) ([]BatchTaskSpec, error) {
	switch meta.Name {
	case "plan-review":
		return buildPlanReviewFlow(a)
	case "implement-review":
		return buildImplementReviewFlow(a)
	case "scout-build":
		return buildScoutBuildFlow(a)
	case "compare-judge":
		return buildCompareJudgeFlow(a)
	default:
		return nil, fmt.Errorf("unsupported built-in flow %q", meta.Name)
	}
}

func flowTaskID(prefix, suffix string) (string, error) {
	id := prefix + "-" + suffix
	if !model.ValidName(id) {
		return "", fmt.Errorf("generated flow task id %q exceeds valid name rules; pass a shorter prefix", id)
	}
	return id, nil
}

func buildPlanReviewFlow(a flowBuildArgs) ([]BatchTaskSpec, error) {
	planID, err := flowTaskID(a.Prefix, "plan")
	if err != nil {
		return nil, err
	}
	reviseID, err := flowTaskID(a.Prefix, "revise")
	if err != nil {
		return nil, err
	}
	planRole, planRO, err := resolveFlowRole("plan", "architect", true, a.Roles["plan"], a.AvailRoles)
	if err != nil {
		return nil, err
	}
	reviseRole, reviseRO, err := resolveFlowRole("revise", "architect", true, a.Roles["revise"], a.AvailRoles)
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
		revRole, revRO, err := resolveFlowRole("review", "reviewer", true, a.Roles["review"], a.AvailRoles)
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
			revRole, revRO, err := resolveFlowRole("review", "reviewer", true, expRole, a.AvailRoles)
			if err != nil {
				return nil, err
			}
			reviewIDs = append(reviewIDs, revID)
			tasks = append(tasks, BatchTaskSpec{
				ID:       revID,
				Title:    titleOf("Review (" + suf + "): " + sl.Task),
				Role:     revRole,
				Stage:    "review",
				Track:    a.Prefix,
				Isolated: true, // independent reviewers must not bias each other
				ReadOnly: revRO,
				Harness:  sl.Harness,
				Model:    sl.Model,
				Effort:   sl.Effort,
				Ref:      append([]string{planID}, a.Ref...),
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

func buildImplementReviewFlow(a flowBuildArgs) ([]BatchTaskSpec, error) {
	return buildCodeDeliveryChain(a, "", false)
}

func buildScoutBuildFlow(a flowBuildArgs) ([]BatchTaskSpec, error) {
	scoutID, err := flowTaskID(a.Prefix, "scout")
	if err != nil {
		return nil, err
	}
	scoutRole, scoutRO, err := resolveFlowRole("scout", "scout", true, a.Roles["scout"], a.AvailRoles)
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
	rest, err := buildCodeDeliveryChain(a, scoutID, a.Gate)
	if err != nil {
		return nil, err
	}
	return append([]BatchTaskSpec{scout}, rest...), nil
}

// buildCodeDeliveryChain builds the shared build -> [integrate] -> review ->
// gated-fix chain used by both implement-review and scout-build.
func buildCodeDeliveryChain(a flowBuildArgs, scoutID string, holdBuild bool) ([]BatchTaskSpec, error) {
	reviewID, err := flowTaskID(a.Prefix, "review")
	if err != nil {
		return nil, err
	}
	fixID, err := flowTaskID(a.Prefix, "fix")
	if err != nil {
		return nil, err
	}

	buildRefs := slices.Clone(a.Ref)
	scoutHint := ""
	if scoutID != "" {
		buildRefs = append([]string{scoutID}, buildRefs...)
		scoutHint = fmt.Sprintf("Read /inputs/%s/map.md (fallback: /inputs/%s/result.md) first for codebase context.\n", scoutID, scoutID)
	}

	var tasks []BatchTaskSpec
	var buildOutID string

	if len(a.Slices) == 0 {
		implID, err := flowTaskID(a.Prefix, "impl")
		if err != nil {
			return nil, err
		}
		implRole, implRO, err := resolveFlowRole("impl", "worker", false, a.Roles["impl"], a.AvailRoles)
		if err != nil {
			return nil, err
		}
		buildOutID = implID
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
	} else {
		workerIDs := make([]string, 0, len(a.Slices))
		for i, sl := range a.Slices {
			suf := sl.ID
			if suf == "" {
				suf = "w" + strconv.Itoa(i+1)
			}
			wid, err := flowTaskID(a.Prefix, suf)
			if err != nil {
				return nil, err
			}
			expRole := sl.Role
			if expRole == "" {
				expRole = a.Roles["impl"]
			}
			wRole, wRO, err := resolveFlowRole("impl", "worker", false, expRole, a.AvailRoles)
			if err != nil {
				return nil, err
			}
			workerIDs = append(workerIDs, wid)
			tasks = append(tasks, BatchTaskSpec{
				ID:         wid,
				Title:      titleOf("Build (" + suf + "): " + sl.Task),
				Role:       wRole,
				Stage:      "build",
				Track:      a.Prefix,
				Hold:       holdBuild,
				ReadOnly:   wRO,
				SkipChecks: true, // checked downstream on the integrate task
				Harness:    sl.Harness,
				Model:      sl.Model,
				Effort:     sl.Effort,
				From:       slices.Clone(a.From), // propagate top-level from to every builder
				Ref:        buildRefs,
				Task: fmt.Sprintf(
					"%sImplement your owned slice cleanly without editing unrelated files, run targeted tests for your changed packages synchronously (do not background test commands or run full-repo race suites; Swarm checks run on integrate), and coordinate shared interfaces with peers via `swarm message peers` if needed.\n\n"+
						"Your slice:\n%s\n\nOverall task:\n%s",
					scoutHint, sl.Task, a.Task,
				),
			})
		}

		intID, err := flowTaskID(a.Prefix, "integrate")
		if err != nil {
			return nil, err
		}
		intRole, intRO, err := resolveFlowRole("integrate", "worker", false, a.Roles["integrate"], a.AvailRoles)
		if err != nil {
			return nil, err
		}
		buildOutID = intID
		tasks = append(tasks, BatchTaskSpec{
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
				"Integrate the parallel slices (%s) cleanly. If any slice was demoted to /inputs/<id>/diff.patch due to merge conflicts, reconcile it carefully.\n"+
					"Run end-to-end verification tests across all integrated changes and summarize the final diff and test results.\n\nOverall task:\n%s",
				strings.Join(workerIDs, ", "), a.Task,
			),
		})
	}

	revRole, revRO, err := resolveFlowRole("review", "reviewer", true, a.Roles["review"], a.AvailRoles)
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

	fixRole, fixRO, err := resolveFlowRole("fix", "worker", false, a.Roles["fix"], a.AvailRoles)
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

func buildCompareJudgeFlow(a flowBuildArgs) ([]BatchTaskSpec, error) {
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
		optRole, optRO, err := resolveFlowRole("option", "architect", true, expRole, a.AvailRoles)
		if err != nil {
			return nil, err
		}
		optIDs = append(optIDs, oid)
		tasks = append(tasks, BatchTaskSpec{
			ID:       oid,
			Title:    titleOf("Option (" + suf + "): " + sl.Task),
			Role:     optRole,
			Stage:    "option",
			Track:    a.Prefix,
			Isolated: true, // independent options must not cross-contaminate via peers
			ReadOnly: optRO,
			Harness:  sl.Harness,
			Model:    sl.Model,
			Effort:   sl.Effort,
			From:     slices.Clone(a.From),
			Ref:      slices.Clone(a.Ref),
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
	judgeRole, judgeRO, err := resolveFlowRole("judge", "architect", true, a.Roles["judge"], a.AvailRoles)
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
