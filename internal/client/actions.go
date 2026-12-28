package client

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
)

// Status returns the unified compact status view: focused run, open runs on the
// session/checkout, cross-worktree repo runs, cluster occupancy, joined members,
// unacknowledged peer updates, scope overlaps, unread messages, agents, roles,
// flows, default worker, and fleet capacity (or peers & budget in attempt mode).
func (s *Session) Status(ctx context.Context, r StatusRequest) (*StatusResult, error) {
	progressOnly, err := parseProjectionView(r.View)
	if err != nil {
		return nil, err
	}
	cfg, err := s.effectiveConfig()
	if err != nil {
		return nil, err
	}
	cur := s.loadSessionCursors()

	var views []*api.RunView
	var focused *api.RunView
	var activeID model.RunID

	// Fast path for explicit named run in progress view: avoid fetching all
	// session runs when only one run's compact progress is requested.
	if progressOnly && r.Run != "" && s.attempt == nil {
		focused, err = s.findRunReadOnly(ctx, nil, model.RunID(r.Run))
		if err != nil {
			return nil, err
		}
	} else {
		views, err = s.refreshAllowEmpty(ctx)
		if err != nil {
			return nil, s.serverErr(err)
		}
		// Determine active run id and focused run. An explicitly joined run takes
		// precedence over any local ActiveRun.
		if s.attempt == nil {
			if cur.JoinedRun != "" {
				for _, v := range views {
					if v.Run.ID == cur.JoinedRun {
						activeID = cur.JoinedRun
						break
					}
				}
			}
			if activeID == "" && cur.ActiveRun != "" {
				for _, v := range views {
					if v.Run.ID == cur.ActiveRun && v.Run.Status == model.StatusOpen {
						activeID = cur.ActiveRun
						break
					}
				}
			}
			if activeID == "" {
				for _, v := range slices.Backward(views) {
					if v.Run.Status == model.StatusOpen {
						activeID = v.Run.ID
						break
					}
				}
			}
		}

		switch {
		case r.Run != "":
			focused, err = s.findRunReadOnly(ctx, views, model.RunID(r.Run))
			if err != nil {
				return nil, err
			}
		case s.attempt != nil && len(views) > 0:
			focused = views[0]
		case activeID != "":
			for _, v := range views {
				if v.Run.ID == activeID {
					focused = v
					break
				}
			}
		case len(views) > 0:
			focused = views[len(views)-1]
		}
	}

	res := &StatusResult{
		Session: s.id,
		RepoKey: s.repoKey,
		Agents:  []Agent{},
	}

	if !progressOnly {
		// OpenRuns summarizes all open runs on this session (plus joined run).
		for _, v := range views {
			if v.Run.Status != model.StatusOpen {
				continue
			}
			summary := openRunSummaryOf(v, v.Run.ID == activeID, v.Run.ID == cur.JoinedRun)
			res.OpenRuns = append(res.OpenRuns, summary)
		}
	}

	now := s.now()
	if focused != nil {
		op := s.readOpContext(focused, cfg)
		info := runInfoOf(focused)
		res.Run = &info
		if !progressOnly || len(focused.Run.ActiveMembers()) > 1 {
			res.Members = memberInfos(focused, op.memberID, now)
		}
		for _, ag := range project(focused, nil, op.actor, s.checkoutID, now, s.hints) {
			if s.visible(focused, model.TaskID(ag.ID)) {
				if progressOnly {
					ag = compactAgent(focused.Run, ag, false)
				}
				res.Agents = append(res.Agents, ag)
			}
		}
		if s.attempt == nil {
			res.BoardCount, res.BoardSeq = focused.Run.ActiveBoardSummary()
			allActive := boardEntriesOf(focused.Run, true, 0)
			if len(allActive) > 16 {
				res.BoardOmitted = len(allActive) - 16
				allActive = allActive[len(allActive)-16:]
			}
			res.Board = allActive
			for _, item := range focused.Run.LeadAttention() {
				ai := AttentionItem{
					Kind:  item.Kind,
					Agent: string(item.Agent),
					Check: item.Check,
				}
				if item.Question != nil {
					ai.QuestionID = item.Question.ID
				}
				res.Attention = append(res.Attention, ai)
			}
		}
		if s.attempt == nil && op.memberID != "" {
			res.PeerUpdates, _ = peerUpdatesFor(focused.Run, op.memberID, cur.seenPeerSeq(focused.Run.ID, op.memberID))
			if sm := focused.Run.Members[op.memberID]; sm != nil && sm.Left == nil && len(sm.Scope) > 0 {
				res.Overlaps, res.OverlapsTruncated = focused.Run.ScopeOverlaps(op.memberID, sm.Scope)
			}
			seenMsg := cur.seenMsg(focused.Run.ID, op.memberID)
			for _, m := range focused.Run.Messages {
				if _, ok := unreadMessage(focused.Run, &m, op.actor, seenMsg); ok {
					res.UnreadMessages = append(res.UnreadMessages, toMessage(focused.Run, m))
				}
			}
		}
	}

	if progressOnly {
		if w := s.clientDriftWarning(); w != "" {
			res.Warnings = append(res.Warnings, w)
		}
		return res, nil
	}

	// Roles, flows, peers, fleet, and cross-worktree/cluster discovery.
	if s.attempt != nil && focused != nil {
		res.Roles = roleInfos(focused.Run.Spec.Roles)
		res.Budget = s.budgetInfo(focused.Run)
		peers := focused.Run.EligiblePeers(s.attempt.task, true)
		if len(peers) > 16 {
			peers = peers[:16]
		}
		for _, p := range peers {
			res.Peers = append(res.Peers, api.PeerRef{
				ID:       p.Spec.ID,
				Title:    p.Spec.Title,
				Role:     p.Spec.Role,
				Stage:    p.Spec.Stage,
				ReadOnly: p.Spec.ReadOnly,
			})
		}
	} else {
		var effectiveRoles map[string]model.RoleSpec
		var focusedRunID model.RunID
		if focused != nil && focused.Run.Status == model.StatusOpen {
			focusedRunID = focused.Run.ID
			effectiveRoles = focused.Run.Spec.Roles
			if cfg != nil {
				if drifted := roleDiffNames(effectiveRoles, cfg.RunSpec().Roles); len(drifted) > 0 {
					res.Warnings = append(res.Warnings, fmt.Sprintf("open run %s uses frozen roles from creation; current config differs for: %s",
						focused.Run.ID, strings.Join(drifted, ", ")))
				}
			}
		} else if cfg != nil {
			effectiveRoles = cfg.RunSpec().Roles
		}
		res.Roles = roleInfos(effectiveRoles)
		res.Flows = flowInfos(cfg)

		// Lightweight server-cached discovery for same-repo runs and cluster occupancy.
		if allOpen, err := s.api.RunsFiltered(ctx, api.RunsFilter{Status: model.StatusOpen}); err == nil {
			for _, rs := range allOpen {
				states := stringStateCounts(rs.AgentStates)
				if s.repoKey != "" && rs.RepoKey == s.repoKey {
					res.RepoRuns = append(res.RepoRuns, RepoRunSummary{
						ID:         string(rs.ID),
						Session:    rs.Session,
						Goal:       rs.Goal,
						Repo:       rs.Repo,
						Primary:    rs.Primary,
						Joined:     rs.ID == cur.JoinedRun,
						Members:    rs.Members,
						Stages:     rs.Stages,
						Agents:     states,
						ReadyGates: rs.ReadyGates,
						BoardCount: rs.BoardCount,
						BoardSeq:   rs.BoardSeq,
					})
				} else if rs.Session != s.id {
					res.Cluster = append(res.Cluster, ClusterRunSummary{
						ID:      string(rs.ID),
						Repo:    rs.Repo,
						Goal:    rs.Goal,
						Primary: rs.Primary,
						Agents:  states,
					})
				}
			}
		}

		// Follow the run's frozen default even when it belongs to another
		// worktree. A worker lookup must not join that run or import its views.
		if focusedRunID == "" && len(res.RepoRuns) == 1 {
			focusedRunID = model.RunID(res.RepoRuns[0].ID)
		}
		res.Worker, err = s.statusWorker(ctx, cfg, focusedRunID)
		if err != nil {
			res.Warnings = append(res.Warnings, "default worker unavailable: "+s.serverErr(err).Error())
		}
		var econ *api.EconomicsResponse
		if ec, eerr := s.api.Economics(ctx, focusedRunID, s.repoKey); eerr == nil && ec != nil {
			econ = ec
			res.PolicyRev = ec.PolicyRev
			if ec.ReplayCoverage.SkippedRuns > 0 {
				cov := ec.ReplayCoverage
				res.ReplayCoverage = &cov
			}
		}
		nodes, err := s.api.Nodes(ctx)
		if err != nil {
			res.FleetError = s.serverErr(err).Error()
		} else {
			res.Fleet = fleetInfosWithEconomics(nodes, econ)
		}
		if econ != nil && len(res.Roles) > 0 {
			enrichRolesWithEconomics(res.Roles, nodes, econ, res.Worker)
		}
		if ls, lerr := s.api.Leases(ctx); lerr == nil && len(ls) > 0 {
			res.Leases = ls
		}
		if ins, ierr := s.api.Insights(ctx, 7); ierr == nil && ins != nil && len(ins.Alerts) > 0 {
			res.Alerts = filterAlertsForRun(ins.Alerts, res.Agents)
		}
		if w := s.clientDriftWarning(); w != "" {
			res.Warnings = append(res.Warnings, w)
		}
	}
	return res, nil
}

func (s *Session) statusWorker(ctx context.Context, cfg *config.Config, run model.RunID) (*api.WorkerChoice, error) {
	req := api.WorkerRequest{Run: run, LeadHarness: s.LeadHarness()}
	if run == "" {
		opts := runSelectOpts{NewRun: true}
		if s.root == "" {
			opts.Workspace = "none"
		}
		target, err := s.resolveRunTarget(ctx, nil, opts, cfg)
		if err != nil {
			return nil, err
		}
		req.Spec = target.spec
	}
	return s.resolveWorkerWait(ctx, req, s.waitEmbeddedNode())
}

func parseProjectionView(view string) (progressOnly bool, err error) {
	switch strings.ToLower(strings.TrimSpace(view)) {
	case "", "full":
		return false, nil
	case "progress":
		return true, nil
	default:
		return false, fmt.Errorf("unknown view %q (want \"full\" or \"progress\")", view)
	}
}

// compactAgent strips high-volume non-actionable fields for view:"progress"
// while keeping state, timing, activity, patch SHA, checks, gates, and errors.
// When omitEditPaths is true (used in Wait), raw EditedFiles paths are omitted
// while EditCount remains visible.
func compactAgent(run *model.Run, ag Agent, omitEditPaths bool) Agent {
	ag.Title = ""
	ag.Role = ""
	ag.By = ""
	ag.LastAuthor = ""
	ag.EffectiveBase = ""
	ag.Harness = ""
	ag.Model = ""
	ag.Models = nil
	ag.ResolvedModel = ""
	ag.Effort = ""
	ag.From = nil
	ag.Ref = nil
	ag.OptionalRef = nil
	ag.Published = nil
	ag.AppliedIn = nil
	if !ag.ReadyGate {
		ag.ProposedBy = ""
		ag.SpecRev = 0
	}
	if ag.State != string(model.StatePending) && ag.State != string(model.StateBlocked) {
		ag.PlacementReason = ""
	}
	if ag.Patch != nil {
		cp := *ag.Patch
		cp.Paths = nil
		ag.Patch = &cp
	}
	if ag.Activity != nil && omitEditPaths && len(ag.Activity.EditedFiles) > 0 {
		cp := *ag.Activity
		cp.EditedFiles = nil
		ag.Activity = &cp
	}
	if ag.Settled && ag.Summary == "" && run != nil {
		if t := run.Tasks[model.TaskID(ag.ID)]; t != nil {
			if a := run.Deciding(t); a != nil && a.Result != nil && a.Result.Result != "" {
				ag.ResultReady = true
			}
		}
	}
	return ag
}

// filterAlertsForRun scopes status alert banners to models active in the
// viewed run while keeping alerts without model specificity visible.
func filterAlertsForRun(alerts []api.InsightFinding, agents []Agent) []api.InsightFinding {
	if len(agents) == 0 {
		return alerts
	}
	activeModels := map[string]bool{}
	for _, ag := range agents {
		if ag.Model != "" {
			activeModels[ag.Model] = true
		}
		if ag.ResolvedModel != "" {
			activeModels[ag.ResolvedModel] = true
		}
		for _, m := range ag.Models {
			if m != "" {
				activeModels[m] = true
			}
		}
	}
	if len(activeModels) == 0 {
		return alerts
	}
	var out []api.InsightFinding
	for _, al := range alerts {
		var models []string
		for _, ev := range al.Evidence {
			if ev.Model != "" {
				models = append(models, ev.Model)
			}
		}
		if len(models) == 0 {
			out = append(out, al)
			continue
		}
		for _, m := range models {
			if activeModels[m] {
				out = append(out, al)
				break
			}
		}
	}
	return out
}

// clientDriftWarning reports when a long-lived client/MCP process is running a
// replaced binary or differs from a same-platform server binary SHA.
func (s *Session) clientDriftWarning() string {
	if s.checkStale != nil {
		if w := s.checkStale(); w != "" {
			return w
		}
	}
	h := s.serverHealth
	if h != nil && s.selfSHA != "" && h.BinarySHA != "" &&
		h.OS == runtime.GOOS && h.Arch == runtime.GOARCH &&
		!strings.EqualFold(s.selfSHA, h.BinarySHA) {
		shortSelf := s.selfSHA
		if len(shortSelf) > 12 {
			shortSelf = shortSelf[:12]
		}
		shortSrv := h.BinarySHA
		if len(shortSrv) > 12 {
			shortSrv = shortSrv[:12]
		}
		return fmt.Sprintf("this swarm client/MCP process (sha %s) differs from the running server (sha %s); restart/reconnect your MCP host session to pick up current tools and fixes", shortSelf, shortSrv)
	}
	return ""
}

func runInfoOf(v *api.RunView) RunInfo {
	run := v.Run
	agents := run.AgentTasks()
	info := RunInfo{
		ID:              string(run.ID),
		Goal:            run.Spec.Goal,
		Repo:            run.Spec.Repo,
		RepoKey:         run.Spec.RepoKey,
		Primary:         run.Primary,
		Status:          string(run.Status),
		Scratch:         run.Spec.Workspace.Scratch,
		Created:         run.Created,
		BaseHead:        shortCommit(run.Base.Head),
		BaseDirty:       run.Base.Dirty,
		MaxTasks:        run.Spec.Policy.MaxTasks,
		MaxParallel:     run.Spec.Policy.MaxParallel,
		Agents:          agents,
		BudgetRemaining: max(0, run.Spec.Policy.MaxTasks-agents),
		Stages:          runStages(run),
	}
	return info
}

func openRunSummaryOf(v *api.RunView, active, joined bool) OpenRunSummary {
	run := v.Run
	counts := map[string]int{}
	var readyGates []string
	for _, id := range run.Order {
		t := run.Tasks[id]
		if t.Spec.Kind != model.KindAgent {
			continue
		}
		counts[string(t.State)]++
		if run.ReadyGate(t) {
			readyGates = append(readyGates, string(id))
		}
	}
	if len(counts) == 0 {
		counts = nil
	}
	boardCount, boardSeq := run.ActiveBoardSummary()
	return OpenRunSummary{
		ID:         string(run.ID),
		Goal:       run.Spec.Goal,
		Repo:       run.Spec.Repo,
		Active:     active,
		Joined:     joined,
		Primary:    run.Primary,
		Scratch:    run.Spec.Workspace.Scratch,
		Stages:     runStages(run),
		Agents:     counts,
		ReadyGates: readyGates,
		BoardCount: boardCount,
		BoardSeq:   boardSeq,
	}
}

func runStages(run *model.Run) []string {
	var stages []string
	seen := map[string]bool{}
	for _, id := range run.Order {
		t := run.Tasks[id]
		if t.Spec.Kind != model.KindAgent || t.Spec.Stage == "" || seen[t.Spec.Stage] {
			continue
		}
		seen[t.Spec.Stage] = true
		stages = append(stages, t.Spec.Stage)
	}
	return stages
}

func roleInfos(roles map[string]model.RoleSpec) []RoleInfo {
	if len(roles) == 0 {
		return nil
	}
	out := make([]RoleInfo, 0, len(roles))
	for _, name := range slices.Sorted(maps.Keys(roles)) {
		r := roles[name]
		var ro *bool
		if r.ReadOnly != nil {
			v := *r.ReadOnly
			ro = &v
		}
		var mc *int
		if r.MaxChildren != nil {
			v := *r.MaxChildren
			mc = &v
		}
		out = append(out, RoleInfo{
			Name:        name,
			Description: r.Description,
			Harness:     r.Harness,
			Model:       r.Model,
			Models:      slices.Clone(r.Models),
			Effort:      r.Effort,
			ReadOnly:    ro,
			MaxChildren: mc,
			Node:        string(r.Placement.Node),
			Labels:      maps.Clone(r.Placement.Labels),
		})
	}
	return out
}

func fleetInfos(nodes []api.NodeView) []FleetNode {
	return fleetInfosWithEconomics(nodes, nil)
}

func fleetInfosWithEconomics(nodes []api.NodeView, econ *api.EconomicsResponse) []FleetNode {
	if len(nodes) == 0 {
		return nil
	}
	type candKey struct{ node, model string }
	econByNodeModel := map[candKey]api.CandidateEconomics{}
	if econ != nil {
		for _, c := range econ.Candidates {
			econByNodeModel[candKey{c.Node, c.Model}] = c
		}
	}
	sorted := slices.Clone(nodes)
	slices.SortFunc(sorted, func(a, b api.NodeView) int {
		return strings.Compare(string(a.ID), string(b.ID))
	})
	out := make([]FleetNode, 0, len(sorted))
	for _, n := range sorted {
		freeTasks := 0
		if n.State == api.NodeReady && len(n.Info.Problems) == 0 && !n.Updating && n.Info.MaxTasks > 0 {
			busy := max(0, n.Attempts-n.Waiting)
			freeTasks = max(0, n.Info.MaxTasks-busy)
		}
		fn := FleetNode{
			ID:           string(n.ID),
			State:        n.State,
			Priority:     n.Info.Priority,
			Labels:       maps.Clone(n.Info.Labels),
			CPU:          n.Info.CPU,
			MemoryMiB:    n.Info.MemoryMiB,
			MaxTasks:     n.Info.MaxTasks,
			FreeTasks:    freeTasks,
			Attempts:     n.Attempts,
			Waiting:      n.Waiting,
			Updating:     n.Updating,
			Outdated:     n.Outdated,
			Problems:     slices.Clone(n.Info.Problems),
			ModelLimits:  maps.Clone(n.Info.ModelLimits),
			ActiveModels: slices.Clone(n.ActiveModels),
		}
		for _, inf := range n.Inference {
			if inf.Model == "" {
				continue
			}
			fm := FleetModel{
				Model:         inf.Model,
				State:         inf.State,
				Slots:         inf.Slots,
				Busy:          inf.Busy,
				BusyUnknown:   inf.Busy == -1,
				Queued:        inf.Queued,
				ContextWindow: inf.ContextWindow,
			}
			if topo, ok := n.Info.ModelTopology[inf.Model]; ok {
				fm.GPUSlots = slices.Clone(topo.Slots)
				fm.GPUWildcard = topo.Wildcard
				fm.GPUUnknown = topo.Unknown
			}
			if ce, ok := econByNodeModel[candKey{string(n.ID), inf.Model}]; ok {
				fm.ParkedBlockers = slices.Clone(ce.Capacity.ParkedBlockers)
			}
			fn.Inference = append(fn.Inference, fm)
		}
		if len(n.Info.Harnesses) > 0 {
			fn.Harnesses = make(map[string]FleetHarness, len(n.Info.Harnesses))
			for name, hs := range n.Info.Harnesses {
				if !hs.Installed && !hs.Ready && hs.Detail == "" {
					continue
				}
				fn.Harnesses[name] = FleetHarness{
					Ready:         hs.Ready,
					Models:        slices.Clone(hs.Models),
					DefaultModel:  hs.DefaultModel,
					Aliases:       maps.Clone(hs.Aliases),
					MaxConcurrent: hs.MaxConcurrent,
					Detail:        hs.Detail,
				}
			}
		}
		out = append(out, fn)
	}
	return out
}

func roleDiffNames(frozen, current map[string]model.RoleSpec) []string {
	var diff []string
	seen := map[string]bool{}
	for name, cur := range current {
		fr, ok := frozen[name]
		if !ok || fr.Harness != cur.Harness || fr.Model != cur.Model || !slices.Equal(fr.Models, cur.Models) || fr.Effort != cur.Effort {
			seen[name] = true
			diff = append(diff, name)
		}
	}
	for name := range frozen {
		if _, ok := current[name]; !ok && !seen[name] {
			diff = append(diff, name)
		}
	}
	slices.Sort(diff)
	return diff
}

func enrichRolesWithEconomics(roles []RoleInfo, nodes []api.NodeView, econ *api.EconomicsResponse, worker *api.WorkerChoice) {
	if econ == nil {
		return
	}
	type ck struct{ node, harness, model string }
	byKey := make(map[ck]api.CandidateEconomics, len(econ.Candidates))
	for _, c := range econ.Candidates {
		byKey[ck{c.Node, c.Harness, c.Model}] = c
	}
	for i := range roles {
		r := &roles[i]
		h := r.Harness
		if h == "" && worker != nil {
			h = worker.Harness
		}
		if h == "" {
			continue
		}
		reqModels := r.Models
		if len(reqModels) == 0 && (r.Model != "" || h == "pi") {
			reqModels = []string{r.Model}
		}
		added := map[ck]bool{}
		addCand := func(c api.CandidateEconomics) {
			k := ck{c.Node, c.Harness, c.Model}
			if added[k] {
				return
			}
			added[k] = true
			r.Candidates = append(r.Candidates, RoleCandidateInfo{
				Node:                  c.Node,
				Harness:               c.Harness,
				Model:                 c.Model,
				Locality:              c.Locality,
				QualityTier:           c.QualityTier,
				SpeedTier:             c.SpeedTier,
				SpeedTierSource:       c.SpeedTierSource,
				Billing:               c.Billing,
				CostTier:              c.CostTier,
				BasketUSD:             c.BasketUSD,
				Availability:          c.Capacity.Availability,
				EffectiveFreeSlots:    c.Capacity.EffectiveFreeSlots,
				TotalSlots:            c.Capacity.TotalSlots,
				InferenceState:        c.Capacity.InferenceState,
				InferenceBusy:         c.Capacity.InferenceBusy,
				ParkedBlockers:        slices.Clone(c.Capacity.ParkedBlockers),
				Samples:               c.Samples,
				Calibration:           c.Calibration,
				MedianWallS:           c.MedianWallS,
				EffectiveOutTokS:      c.EffectiveOutTokS,
				TimeoutRate:           c.TimeoutRate,
				RequiredCheckPassRate: c.RequiredCheckPassRate,
				RequiredCheckCoverage: c.RequiredCheckCoverage,
			})
		}
		if h != "pi" {
			for _, m := range reqModels {
				if c, ok := byKey[ck{"cloud", h, m}]; ok {
					addCand(c)
				}
			}
			continue
		}
		// Resolve Pi defaults, aliases, and selectors per live node.
		for _, n := range nodes {
			if r.Node != "" && string(n.ID) != r.Node {
				continue
			}
			hs := n.Info.Harnesses[h]
			if !hs.Installed {
				continue
			}
			for _, want := range reqModels {
				concrete, _, ok := hs.ResolveModel(want)
				if !ok {
					continue
				}
				if c, ok := byKey[ck{string(n.ID), h, concrete}]; ok {
					addCand(c)
				}
			}
		}
	}
}

func (s *Session) budgetInfo(run *model.Run) *BudgetInfo {
	if s.attempt == nil {
		return nil
	}
	self := run.Tasks[s.attempt.task]
	if self == nil {
		return nil
	}
	used := run.ActiveChildCount(self.Spec.ID)
	depth := run.TaskDepth(self.Spec.ID)
	return &BudgetInfo{
		MaxChildren:             self.Spec.MaxChildren,
		UsedChildren:            used,
		RemainingChildren:       max(0, self.Spec.MaxChildren-used),
		EffectiveChildAllowance: run.EffectiveChildAllowance(self.Spec.ID),
		RemainingRunBudget:      run.RemainingRunBudget(),
		Depth:                   depth,
		MaxDepth:                run.Spec.Policy.MaxDepth,
	}
}

// Message sends a note to an agent or peer lead(s) ("leads", "lead",
// "lead:<id>"), or with ReplyTo answers a worker question. An agent may also
// address "parent", "lead", "lead:<id>", "peers", or "children".
func (s *Session) Message(ctx context.Context, r MessageRequest) (*Message, error) {
	isBoard := r.To == model.AddrBoard || model.MessageKind(r.Kind).IsBoard()
	kind := model.MessageKind(r.Kind)
	if isBoard {
		if r.To == "" {
			r.To = model.AddrBoard
		}
		if kind == "" || kind == model.MsgNote {
			if r.Supersedes != "" && strings.TrimSpace(r.Text) == "" {
				kind = model.MsgRetraction
			} else {
				kind = model.MsgFinding
			}
		}
		if kind != model.MsgRetraction && strings.TrimSpace(r.Text) == "" {
			return nil, errors.New("the message is empty")
		}
	} else {
		if strings.TrimSpace(r.Text) == "" {
			return nil, errors.New("the message is empty")
		}
		kind = model.MsgNote
		if r.ReplyTo != "" {
			kind = model.MsgAnswer
		}
	}
	var (
		run model.RunID
		to  = r.To
		op  = opContext{actor: s.me, api: s.api}
	)
	switch {
	case s.attempt != nil:
		run = s.attempt.run
	case r.To == "":
		return nil, errors.New("say which agent, peer lead, or \"board\" the message is for")
	case r.To == model.AddrBoard:
		if r.ReplyTo != "" {
			return nil, errors.New("board posts do not use reply_to; use supersedes")
		}
		views, err := s.refreshAllowEmpty(ctx)
		if err != nil {
			return nil, s.serverErr(err)
		}
		target, err := s.resolveLeadMessageRun(ctx, views, r.Run)
		if err != nil {
			return nil, err
		}
		op, err = s.memberOpContext(ctx, target, nil, true)
		if err != nil {
			return nil, err
		}
		run = target.Run.ID
	case r.To == model.AddrLeads || r.To == model.AddrLead || isMemberAddress(r.To):
		if r.ReplyTo != "" {
			return nil, errors.New("lead-to-lead messages are async notes; omit reply_to")
		}
		views, err := s.refreshAllowEmpty(ctx)
		if err != nil {
			return nil, s.serverErr(err)
		}
		target, err := s.resolveLeadMessageRun(ctx, views, r.Run)
		if err != nil {
			return nil, err
		}
		op, err = s.memberOpContext(ctx, target, nil, true)
		if err != nil {
			return nil, err
		}
		run = target.Run.ID
	default:
		// Reject a qualified id that names a different run than --run BEFORE
		// any lookup, so a mutation can never land on the wrong run; the
		// mutation lookup itself keeps the session restrictions.
		targetID, err := TargetID(r.To, r.Run)
		if err != nil {
			return nil, err
		}
		f, _, err := s.lookup(ctx, targetID)
		if err != nil {
			return nil, err
		}
		op, err = s.memberOpContext(ctx, f.view, nil, true)
		if err != nil {
			return nil, err
		}
		run = f.view.Run.ID
		to = string(f.task.Spec.ID)
		if r.ReplyTo != "" && !hasMessage(f.view, r.ReplyTo) {
			return nil, s.badReply(f, r, op.actor)
		}
		if st := f.task.State; st == model.StateDone {
			return nil, fmt.Errorf("%s has finished (done) and will not read it; to continue its work, spawn an agent from it: %s",
				r.To, s.hints.spawnFrom(r.To))
		} else if st.Terminal() {
			return nil, fmt.Errorf("%s has finished (%s) and will not read it; %s", r.To, st, s.redo(f.view.Run, f.task, false))
		}
		if r.ReplyTo != "" && f.view.Run.Answered(r.ReplyTo) {
			return nil, fmt.Errorf("%s was already answered; to tell %s more, send a note without %s", r.ReplyTo, r.To, s.hints.replyTo())
		}
	}
	resp, err := op.api.PostMessage(ctx, run, api.MessageRequest{
		To:           to,
		Kind:         kind,
		ReplyTo:      r.ReplyTo,
		Body:         r.Text,
		Track:        r.Track,
		Supersedes:   r.Supersedes,
		NotifyActive: r.NotifyActive,
	})
	if err != nil {
		return nil, explain(err, r.To)
	}
	from := resp.From
	if from == "" {
		from = op.actor
		if s.attempt != nil {
			from = string(s.attempt.task)
		}
	}
	respTo := resp.To
	if respTo == "" {
		respTo = to
	}
	respKind := string(resp.Kind)
	if respKind == "" {
		respKind = string(kind)
	}
	respBody := resp.Body
	if respBody == "" && respKind != string(model.MsgRetraction) {
		respBody = r.Text
	}
	respTime := resp.Time
	if respTime.IsZero() {
		respTime = s.now()
	}
	return &Message{
		ID:         resp.ID,
		Run:        string(run),
		From:       from,
		To:         respTo,
		Kind:       respKind,
		ReplyTo:    resp.ReplyTo,
		Attempt:    string(resp.Attempt),
		Track:      resp.Track,
		Supersedes: resp.Supersedes,
		Notified:   resp.Notified,
		Body:       respBody,
		Time:       respTime,
	}, nil
}

func (s *Session) resolveLeadMessageRun(ctx context.Context, views []*api.RunView, explicitRun string) (*api.RunView, error) {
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
		return nil, errors.New("no open run to message leads on; join or start a run first")
	case 1:
		return open[0], nil
	default:
		ids := make([]string, len(open))
		for i, v := range open {
			ids[i] = string(v.Run.ID)
		}
		return nil, fmt.Errorf("multiple open runs (%s); pass run to choose which run to message", strings.Join(ids, ", "))
	}
}

func hasMessage(v *api.RunView, id string) bool {
	for _, m := range v.Run.Messages {
		if m.ID == id {
			return true
		}
	}
	return false
}

// badReply explains a reply_to that is not a message of the agent's run,
// naming the questions the agent is waiting on.
func (s *Session) badReply(f found, r MessageRequest, actor string) error {
	var open []string
	for _, q := range openQuestions(f.view.Run, f.task.Spec.ID, actor) {
		open = append(open, q.ID)
	}
	if len(open) == 0 {
		return fmt.Errorf("%s has no message %s to reply to, and no open question; send it without %s", r.To, r.ReplyTo, s.hints.replyTo())
	}
	return fmt.Errorf("%s has no message %s to reply to; its open questions are %s", r.To, r.ReplyTo, strings.Join(open, ", "))
}

// explain turns the server's refusal of a message into advice.
func explain(err error, to string) error {
	var ae *api.Error
	if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
		return unknownf("no agent %q to message: %s", to, ae.Message)
	}
	return err
}

// Update edits or releases an unstarted (blocked/held) agent in place.
func (s *Session) Update(ctx context.Context, r UpdateRequest) (*Agent, error) {
	if r.ID == "" {
		return nil, errors.New("id is required")
	}
	targetID, err := TargetID(r.ID, r.Run)
	if err != nil {
		return nil, err
	}
	r.ID = targetID
	if r.Harness != nil && *r.Harness != "" && !knownHarness(*r.Harness) {
		return nil, fmt.Errorf("harness %q is not one of claude, codex, agy, pi", *r.Harness)
	}
	if r.Task != nil && strings.TrimSpace(*r.Task) == "" {
		return nil, errors.New("task cannot be empty")
	}
	if r.Task != nil && r.PromptAppend != "" {
		return nil, errors.New("cannot set both task and prompt_append")
	}

	f, _, err := s.lookup(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	if f.task.HasStartedAttempt() {
		next := s.hints.wait(r.ID)
		if f.task.State.Terminal() {
			next = s.redo(f.view.Run, f.task, false)
		} else if cur := f.task.Current(); f.task.State == model.StatePending && cur != nil && cur.Phase == model.PhaseCreated {
			next = "use " + s.hints.retryOverride(r.ID) + " to re-target its pending attempt, or " + s.hints.wait(r.ID)
		}
		return nil, fmt.Errorf("%s has already started (attempt count %d); %s", r.ID, len(f.task.Attempts), next)
	}
	if f.task.State.Terminal() {
		return nil, fmt.Errorf("%s is %s and cannot be updated", r.ID, f.task.State)
	}
	op, err := s.memberOpContext(ctx, f.view, nil, true)
	if err != nil {
		return nil, err
	}
	// Cross-member gate release requires explicit expected_rev so a peer
	// never releases a held gate whose prompt was created or edited by another
	// member since they last inspected it.
	if lastAuthor := f.task.LastAuthor(); s.attempt == nil && r.Hold != nil && !*r.Hold && lastAuthor != "" && lastAuthor != op.actor && r.ExpectedRev == 0 {
		id := string(f.view.Run.ID) + "/" + string(f.task.Spec.ID)
		return nil, fmt.Errorf("gate %s was created or last modified by %s (spec_rev %d). %s",
			r.ID, lastAuthor, f.task.SpecRev, s.hints.release(id, f.task.SpecRev))
	}

	expRev := f.task.SpecRev
	if r.ExpectedRev > 0 {
		expRev = r.ExpectedRev
	}
	req := api.UpdateTaskRequest{
		LeadHarness:  s.LeadHarness(),
		ExpectedRev:  expRev,
		Title:        r.Title,
		Role:         r.Role,
		Stage:        r.Stage,
		Harness:      r.Harness,
		Model:        r.Model,
		Effort:       r.Effort,
		Prompt:       r.Task,
		PromptAppend: r.PromptAppend,
		FromConflict: r.FromConflict,
		MaxChildren:  r.MaxChildren,
		Hold:         r.Hold,
	}
	if r.CPU != nil || r.MemoryMiB != nil || r.TimeoutSeconds != nil {
		req.Resources = &api.ResourcePatch{
			CPU:            r.CPU,
			MemoryMiB:      r.MemoryMiB,
			TimeoutSeconds: r.TimeoutSeconds,
		}
	}
	if r.Node != nil || r.Labels != nil {
		pp := &api.PlacementPatch{Labels: r.Labels}
		if r.Node != nil {
			nid := model.NodeID(*r.Node)
			pp.Node = &nid
		}
		req.Placement = pp
	}

	run := f.view.Run
	resolveRunDep := func(raw string, isFrom bool) (model.TaskID, error) {
		id := raw
		if runPart, taskPart, ok := strings.Cut(raw, "/"); ok {
			if model.RunID(runPart) != run.ID {
				return "", fmt.Errorf("dependency %s is in run %s, not %s", raw, runPart, run.ID)
			}
			id = taskPart
		}
		tid := model.TaskID(id)
		dt := run.Tasks[tid]
		if dt == nil || dt.Spec.Kind != model.KindAgent || !s.visible(f.view, tid) {
			return "", unknownf("no agent %q in run %s", raw, run.ID)
		}
		if err := s.checkDependency(run, f.task, dt, isFrom); err != nil {
			return "", err
		}
		return tid, nil
	}

	var st *repo.Store
	if r.From != nil {
		fromIDs := make([]model.TaskID, 0, len(*r.From))
		for _, raw := range *r.From {
			tid, err := resolveRunDep(raw, true)
			if err != nil {
				return nil, err
			}
			fromIDs = append(fromIDs, tid)
		}
		req.From = &fromIDs
		if len(f.task.Spec.From) > 0 && len(fromIDs) == 0 {
			if s.attempt != nil {
				return nil, errors.New("an agent cannot clear the last from dependency")
			}
			if run.Spec.Workspace.Scratch {
				b := run.Base
				req.Base = &b
			} else {
				var snapBase model.Base
				st, snapBase, err = s.snapshot(ctx)
				if err != nil {
					return nil, err
				}
				if snapBase.Commit != run.Base.Commit {
					if err := st.Push(ctx, s.api, snapBase.Commit); err != nil {
						return nil, fmt.Errorf("uploading the snapshot: %w", s.serverErr(err))
					}
				}
				req.Base = &snapBase
			}
		}
	}
	if r.Ref != nil {
		refIDs := make([]model.TaskID, 0, len(*r.Ref))
		for _, raw := range *r.Ref {
			tid, err := resolveRunDep(raw, false)
			if err != nil {
				return nil, err
			}
			refIDs = append(refIDs, tid)
		}
		req.Ref = &refIDs
	}
	if r.OptionalRef != nil {
		optIDs := make([]model.TaskID, 0, len(*r.OptionalRef))
		for _, raw := range *r.OptionalRef {
			id := raw
			if runPart, taskPart, ok := strings.Cut(raw, "/"); ok {
				if model.RunID(runPart) != run.ID {
					return nil, fmt.Errorf("dependency %s is in run %s, not %s", raw, runPart, run.ID)
				}
				id = taskPart
			}
			tid := model.TaskID(id)
			dt := run.Tasks[tid]
			if dt == nil || dt.Spec.Kind != model.KindAgent || !s.visible(f.view, tid) {
				return nil, unknownf("no agent %q in run %s", raw, run.ID)
			}
			optIDs = append(optIDs, tid)
		}
		req.OptionalRef = &optIDs
	}

	if r.DiffBase != nil {
		hasFrom := len(f.task.Spec.From) > 0
		if req.From != nil {
			hasFrom = len(*req.From) > 0
		}
		if *r.DiffBase == "" {
			empty := ""
			emptyFiles := []model.File{}
			req.DiffBase = &empty
			req.DiffInputs = &emptyFiles
		} else {
			if hasFrom {
				return nil, errors.New("diff_base cannot be combined with from")
			}
			effBase := run.EffectiveBase(f.task)
			if req.Base != nil {
				effBase = *req.Base
			}
			diffInputs, err := s.prepareDiffInputs(ctx, st, f.view, effBase, *r.DiffBase)
			if err != nil {
				return nil, err
			}
			req.DiffBase = r.DiffBase
			req.DiffInputs = &diffInputs
		}
	}

	if _, err := op.api.UpdateTask(ctx, run.ID, f.task.Spec.ID, req); err != nil {
		return nil, s.serverErr(err)
	}
	ag, _, err := s.reload(ctx, run.ID, f.task.Spec.ID)
	return ag, err
}

// Cancel stops an agent and everything it started; the server cascades to
// its descendants and to agents that build on it.
func (s *Session) Cancel(ctx context.Context, r CancelRequest) (*Agent, error) {
	targetID, err := TargetID(r.ID, r.Run)
	if err != nil {
		return nil, err
	}
	r.ID = targetID
	f, _, err := s.lookup(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	if f.task.State.Terminal() {
		return nil, fmt.Errorf("%s has already ended (%s); there is nothing to cancel", r.ID, f.task.State)
	}
	op, err := s.memberOpContext(ctx, f.view, nil, true)
	if err != nil {
		return nil, err
	}
	reason := r.Reason
	if reason == "" {
		reason = "cancelled by " + op.actor
	}
	if _, err := op.api.CancelTask(ctx, f.view.Run.ID, f.task.Spec.ID, api.CancelRequest{Reason: reason}); err != nil {
		return nil, s.serverErr(err)
	}
	ag, v, err := s.reload(ctx, f.view.Run.ID, f.task.Spec.ID)
	if err != nil {
		return nil, err
	}
	if t := v.Run.Tasks[f.task.Spec.ID]; t.State.Terminal() {
		_ = s.updateSessionCursors(func(c *cursors) {
			c.markReported(v.Run.ID, t)
		})
	}
	return ag, nil
}

// Retry starts a new attempt of an agent that ended without being done, with
// optional atomic spec overrides. Wait reports it again once the new attempt
// settles.
func (s *Session) Retry(ctx context.Context, r RetryRequest) (*Agent, error) {
	if r.ID == "" {
		return nil, errors.New("id is required")
	}
	targetID, err := TargetID(r.ID, r.Run)
	if err != nil {
		return nil, err
	}
	r.ID = targetID
	if r.Harness != nil && *r.Harness != "" && !knownHarness(*r.Harness) {
		return nil, fmt.Errorf("harness %q is not one of claude, codex, agy, pi", *r.Harness)
	}
	if r.Task != nil && strings.TrimSpace(*r.Task) == "" {
		return nil, errors.New("task cannot be empty")
	}
	if r.Task != nil && r.PromptAppend != "" {
		return nil, errors.New("cannot set both task and prompt_append")
	}
	f, _, err := s.lookup(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	op, err := s.memberOpContext(ctx, f.view, nil, true)
	if err != nil {
		return nil, err
	}
	req := api.RetryRequest{
		LeadHarness:  s.LeadHarness(),
		ExpectedRev:  f.task.SpecRev,
		Title:        r.Title,
		Role:         r.Role,
		Harness:      r.Harness,
		Model:        r.Model,
		Effort:       r.Effort,
		Prompt:       r.Task,
		PromptAppend: r.PromptAppend,
		FromConflict: r.FromConflict,
	}
	if r.CPU != nil || r.MemoryMiB != nil || r.TimeoutSeconds != nil {
		req.Resources = &api.ResourcePatch{
			CPU:            r.CPU,
			MemoryMiB:      r.MemoryMiB,
			TimeoutSeconds: r.TimeoutSeconds,
		}
	}
	if r.Node != nil || r.Labels != nil {
		pp := &api.PlacementPatch{Labels: r.Labels}
		if r.Node != nil {
			nid := model.NodeID(*r.Node)
			pp.Node = &nid
		}
		req.Placement = pp
	}
	switch {
	case f.task.State == model.StateDone:
		return nil, fmt.Errorf("%s is done; to change its work, spawn an agent from it: %s", r.ID, s.hints.spawnFrom(r.ID))
	case f.task.State == model.StateCancelled:
		return nil, fmt.Errorf("%s was cancelled and cannot be retried; spawn a new agent with the same task", r.ID)
	case f.task.Accepted != nil:
		return nil, fmt.Errorf("%s was accepted and cannot be retried; spawn a follow-up agent instead", r.ID)
	case f.task.Applied || len(f.task.AppliedIn) > 0:
		return nil, fmt.Errorf("%s is already applied and cannot be retried", r.ID)
	case f.task.State == model.StatePending:
		if cur := f.task.Current(); cur == nil || cur.Phase != model.PhaseCreated || !req.HasExecutionOverrides() {
			return nil, fmt.Errorf("%s is still pending; pass execution/placement overrides (%s) to re-target it, use update if it has not started yet, or wait for a matching node", r.ID, s.hints.retryOverride(r.ID))
		}
	case f.task.State == model.StateBlocked:
		return nil, fmt.Errorf("%s is blocked; edit or release it before it starts", r.ID)
	case !f.task.State.Terminal():
		return nil, fmt.Errorf("%s is still %s; wait for it to finish, or %s and spawn a replacement", r.ID, f.task.State, s.hints.cancel(r.ID))
	}

	if _, err := op.api.RetryTask(ctx, f.view.Run.ID, f.task.Spec.ID, req); err != nil {
		return nil, s.serverErr(err)
	}
	ag, _, err := s.reload(ctx, f.view.Run.ID, f.task.Spec.ID)
	return ag, err
}

// Accept permanently promotes a terminal non-done agent's partial output so
// downstream from/ref agents can consume it while preserving the true state.
func (s *Session) Accept(ctx context.Context, r AcceptRequest) (*Agent, error) {
	if r.ID == "" {
		return nil, errors.New("id is required")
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
	op, err := s.memberOpContext(ctx, f.view, nil, true)
	if err != nil {
		return nil, err
	}
	switch {
	case f.task.State == model.StateDone:
		return nil, fmt.Errorf("%s already ended done; no need to accept", r.ID)
	case f.task.State == model.StateCancelled:
		return nil, fmt.Errorf("%s was cancelled and cannot be accepted", r.ID)
	case !f.task.State.Terminal():
		return nil, fmt.Errorf("%s is still %s; wait for it to finish before accepting", r.ID, f.task.State)
	case f.task.Accepted != nil:
		return nil, fmt.Errorf("%s is already accepted", r.ID)
	}
	attemptID := model.AttemptID(r.Attempt)
	if attemptID == "" {
		dec := f.view.Run.Deciding(f.task)
		if dec == nil {
			return nil, fmt.Errorf("%s has no finished attempt to accept", r.ID)
		}
		attemptID = dec.ID
	}
	if _, err := op.api.AcceptTask(ctx, f.view.Run.ID, f.task.Spec.ID, api.AcceptTaskRequest{
		Attempt: attemptID,
		Reason:  r.Reason,
	}); err != nil {
		return nil, s.serverErr(err)
	}
	ag, _, err := s.reload(ctx, f.view.Run.ID, f.task.Spec.ID)
	return ag, err
}

// Interrupt delivers SIGINT to active child tool subprocesses of a running
// agent without killing the worker harness session itself.
func (s *Session) Interrupt(ctx context.Context, r InterruptRequest) (*Agent, error) {
	if r.ID == "" {
		return nil, errors.New("id is required")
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
	op, err := s.memberOpContext(ctx, f.view, nil, true)
	if err != nil {
		return nil, err
	}
	if _, err := op.api.InterruptTask(ctx, f.view.Run.ID, f.task.Spec.ID); err != nil {
		return nil, s.serverErr(err)
	}
	ag, _, err := s.reload(ctx, f.view.Run.ID, f.task.Spec.ID)
	return ag, err
}

// CloseRun closes an open run once settled (or forcefully on CLI). While
// explicitly joined to a run, omitting r.Run strictly targets that joined run
// and never falls back to closing another local run.
func (s *Session) CloseRun(ctx context.Context, r CloseRunRequest) (*RunInfo, error) {
	if s.attempt != nil {
		return nil, errors.New("an agent cannot close a run")
	}
	views, err := s.refreshAllowEmpty(ctx)
	if err != nil {
		return nil, s.serverErr(err)
	}
	var target *api.RunView
	if r.Run != "" {
		target, err = s.findRun(ctx, views, model.RunID(r.Run))
		if err != nil {
			return nil, err
		}
	} else {
		cur := s.loadSessionCursors()
		if cur.JoinedRun != "" {
			for _, v := range views {
				if v.Run.ID == cur.JoinedRun {
					target = v
					break
				}
			}
			if target == nil {
				v, err := s.api.Run(ctx, cur.JoinedRun, 0, 0)
				if err != nil {
					var ae *api.Error
					if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
						return nil, fmt.Errorf("joined run %s no longer exists; call %s to leave it", cur.JoinedRun, s.hints.leave())
					}
					return nil, s.serverErr(err)
				}
				target = v
			}
			if target.Run.Status == model.StatusClosed {
				return nil, fmt.Errorf("joined run %s is already closed; call %s to leave it", cur.JoinedRun, s.hints.leave())
			}
		} else {
			if cur.ActiveRun != "" {
				for _, v := range views {
					if v.Run.ID == cur.ActiveRun && v.Run.Status == model.StatusOpen {
						target = v
						break
					}
				}
			}
			if target == nil {
				var open []*api.RunView
				for _, v := range views {
					if v.Run.Status == model.StatusOpen {
						open = append(open, v)
					}
				}
				switch len(open) {
				case 0:
					return nil, errors.New("no open run in this session")
				case 1:
					target = open[0]
				default:
					ids := make([]string, len(open))
					for i, v := range open {
						ids[i] = string(v.Run.ID)
					}
					return nil, fmt.Errorf("multiple open runs in this session (%s); specify which run to close", strings.Join(ids, ", "))
				}
			}
		}
	}
	if target.Run.Status == model.StatusClosed {
		return nil, fmt.Errorf("run %s is already closed", target.Run.ID)
	}
	op, err := s.memberOpContext(ctx, target, nil, true)
	if err != nil {
		return nil, err
	}
	if _, err := op.api.CloseRun(ctx, target.Run.ID, api.CloseRunRequest{
		Reason: r.Reason,
		Force:  r.Force,
	}); err != nil {
		return nil, s.serverErr(err)
	}
	_ = s.updateSessionCursors(func(c *cursors) {
		c.clearMember(target.Run.ID)
	})
	nv, err := s.api.Run(ctx, target.Run.ID, 0, 0)
	if err != nil {
		return nil, s.serverErr(err)
	}
	s.setView(nv)
	info := runInfoOf(nv)
	return &info, nil
}

// Messages returns the chronological message log (peer notes, lead notes,
// questions, and answers) recorded on an open or closed run.
func (s *Session) Messages(ctx context.Context, r MessagesRequest) (*MessagesResult, error) {
	if r.Limit < 0 {
		return nil, fmt.Errorf("limit must be >= 0 (got %d)", r.Limit)
	}
	views, err := s.refreshAllowEmpty(ctx)
	if err != nil {
		return nil, s.serverErr(err)
	}
	cur := s.loadSessionCursors()
	var focused *api.RunView
	switch {
	case r.Run != "":
		focused, err = s.findRunReadOnly(ctx, views, model.RunID(r.Run))
		if err != nil {
			return nil, err
		}
	case s.attempt != nil && len(views) > 0:
		focused = views[0]
	default:
		if cur.JoinedRun != "" {
			for _, v := range views {
				if v.Run.ID == cur.JoinedRun {
					focused = v
					break
				}
			}
		}
		if focused == nil && cur.ActiveRun != "" {
			for _, v := range views {
				if v.Run.ID == cur.ActiveRun && v.Run.Status == model.StatusOpen {
					focused = v
					break
				}
			}
		}
		if focused == nil {
			for _, v := range slices.Backward(views) {
				if v.Run.Status == model.StatusOpen {
					focused = v
					break
				}
			}
		}
		if focused == nil && len(views) > 0 {
			focused = views[len(views)-1]
		}
	}
	if focused == nil {
		return nil, errors.New("no run found; pass --run ID to inspect a specific run")
	}
	validityByID := map[string]model.BoardValidity{}
	for _, be := range focused.Run.BoardEntries() {
		validityByID[be.ID] = be.Validity
	}
	out := make([]Message, 0, len(focused.Run.Messages))
	for _, m := range focused.Run.Messages {
		if r.Board && m.To != model.AddrBoard {
			continue
		}
		if r.Task != "" && m.From != r.Task && m.To != r.Task && !slices.Contains(m.Recipients, r.Task) {
			continue
		}
		msg := toMessage(focused.Run, m)
		if v, ok := validityByID[m.ID]; ok {
			msg.Validity = string(v)
		}
		out = append(out, msg)
	}
	if r.Limit > 0 && len(out) > r.Limit {
		out = out[len(out)-r.Limit:]
	}
	return &MessagesResult{
		Run:      string(focused.Run.ID),
		Messages: out,
	}, nil
}

// reload fetches the run again and projects one agent.
func (s *Session) reload(ctx context.Context, run model.RunID, id model.TaskID) (*Agent, *api.RunView, error) {
	v, err := s.api.Run(ctx, run, 0, 0)
	if err != nil {
		return nil, nil, s.serverErr(err)
	}
	s.setView(v)
	ag := s.agentOf(ctx, found{view: v, task: v.Run.Tasks[id]})
	return &ag, v, nil
}

func isMemberAddress(addr string) bool {
	_, ok := model.MemberFromAddr(addr)
	return ok
}

func stringStateCounts(in map[model.TaskState]int) map[string]int {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[string(k)] = v
	}
	return out
}

// CreateUITicket mints a short-lived, single-use dashboard sign-in ticket so
// `swarm ui` never exposes the permanent cluster master token in URLs or argv.
func (s *Session) CreateUITicket(ctx context.Context) (*api.UITicketResponse, error) {
	t, err := s.api.CreateUITicket(ctx)
	if err != nil {
		return nil, s.serverErr(err)
	}
	return t, nil
}
