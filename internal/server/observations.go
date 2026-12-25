package server

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// PolicySnapshot is an immutable server-side operational policy snapshot
// swapped atomically on startup or validated hot-reload. Active runs keep
// their frozen RunSpec; this snapshot governs live model profiles, economics,
// and scheduler scoring only.
type PolicySnapshot struct {
	Models    map[string]api.ModelProfile
	Scheduler api.SchedulerPolicy
	Rev       uint64
	LoadedAt  time.Time
}

func normalizeSchedulerPolicy(p api.SchedulerPolicy) api.SchedulerPolicy {
	if p.Mode == "" {
		p.Mode = "shadow"
	}
	if p.MaxWaitSeconds == 0 {
		p.MaxWaitSeconds = 45
	}
	if p.ETAMargin < 1.0 {
		p.ETAMargin = 1.25
	}
	return p
}

// obsKey uniquely identifies one canonical attempt observation.
type obsKey struct {
	run     model.RunID
	attempt model.AttemptID
}

// attemptObs is one canonical, deduplicated execution observation for a
// finished agent attempt. All workload attributes are derived from
// pre-scheduling metadata so observations can be grouped without leakage.
type attemptObs struct {
	key        obsKey
	seq        uint64
	finishedAt time.Time
	startedAt  time.Time
	placedAt   time.Time

	repoKey       string
	repo          string
	node          model.NodeID
	harness       string
	model         string // canonical concrete selector when placed/resolved
	role          string
	stage         string
	effort        string
	readOnly      bool
	scratch       bool
	canary        bool
	isManager     bool // task had MaxChildren > 0 (waited on children)
	workloadClass string
	timeoutClass  string
	attemptN      int
	cause         string

	outcome     model.Outcome
	failureCode string
	infraError  bool

	wallS              float64
	agentS             float64
	hasAgentTiming     bool
	toolS              float64
	hasToolTiming      bool
	toolTimingComplete bool
	firstEventMS       *int64
	partial            bool
	usage              model.Usage
	normUsage          api.TokenUsage
	turns              int
	toolCalls          int
	toolErrors         int

	hasRequiredCheck    bool
	requiredCheckPassed bool

	hasBoardExposure        bool
	boardExposedIDs         []string
	boardExposedCount       int
	boardExposedBytes       int
	boardExposedOmitted     int
	boardRead               *bool
	boardHasDecisionOrWarn  bool
	boardStaleExposureCount int
	boardStaleSources       []model.AttemptID
	boardPosted             int
	boardWarnings           int
	boardSuperseded         int
	boardInvalidated        int

	explicitNodePin bool
	policyRev       uint64
}

// obsStore retains canonical observations for all loaded runs in deterministic
// (FinishedAt, RunID, Seq) order. Protected by Engine.mu.
type obsStore struct {
	byKey map[obsKey]*attemptObs
	byRun map[model.RunID][]obsKey
	order []*attemptObs
}

func newObsStore() *obsStore {
	return &obsStore{
		byKey: map[obsKey]*attemptObs{},
		byRun: map[model.RunID][]obsKey{},
	}
}

func classifyWorkload(spec model.TaskSpec, scratch bool) string {
	if scratch {
		return "scratch"
	}
	if spec.MaxChildren > 0 {
		return "manager"
	}
	if spec.ReadOnly {
		return "review_ro"
	}
	switch spec.Stage {
	case "accept", "finalize", "integrate":
		return "accept"
	case "fix":
		return "fix"
	default:
		return "code_leaf"
	}
}

func classifyTimeout(sec int) string {
	switch {
	case sec <= 0:
		return "unknown"
	case sec <= 120:
		return "short"
	case sec <= 600:
		return "medium"
	case sec <= 1500:
		return "long"
	default:
		return "extended"
	}
}

func isCanaryTask(run *model.Run, spec model.TaskSpec) bool {
	if run.Spec.Workspace.Scratch {
		return true
	}
	low := strings.ToLower(string(spec.ID) + " " + spec.Title + " " + run.Spec.Goal)
	return strings.Contains(low, "canary")
}

func buildAttemptObs(rs *runState, t *model.Task, a *model.Attempt, finishSeq uint64, policyRev uint64) *attemptObs {
	if t == nil || a == nil || t.Spec.Kind != model.KindAgent || a.Result == nil {
		return nil
	}
	// Never attribute unstarted / retired attempts to model execution performance.
	if a.Started.IsZero() && a.Result.Metrics.DurationMS <= 0 {
		return nil
	}
	spec := t.SpecAt(a.SpecRev)
	resolvedModel := a.Model
	if resolvedModel == "" {
		resolvedModel = a.ResolvedModel(spec)
	}
	wallS := attemptDurationSeconds(a)
	m := a.Result.Metrics
	var agentS, toolS float64
	hasAgent := m.AgentMS != nil && *m.AgentMS > 0
	if hasAgent {
		agentS = float64(*m.AgentMS) / 1000.0
	}
	hasTool := m.ToolMS != nil && *m.ToolMS >= 0
	if hasTool {
		toolS = float64(*m.ToolMS) / 1000.0
	}
	var firstEv *int64
	if m.FirstEventMS != nil {
		v := *m.FirstEventMS
		firstEv = &v
	}
	failCode := ""
	infraErr := false
	if a.Result.Error != nil {
		failCode = a.Result.Error.Code
		infraErr = a.Result.Error.Infra
	}
	explicitPin := spec.Placement.Node != "" && spec.Placement.Node != rs.run.Spec.Placement.Node
	if explicitPin && spec.Role != "" {
		if rspec, ok := rs.run.Spec.Roles[spec.Role]; ok && rspec.Placement.Node == spec.Placement.Node {
			explicitPin = false
		}
	}
	if explicitPin && rs.run.Spec.Workspace.Deps == model.DepsBind && rs.run.Spec.Workspace.Origin != nil &&
		rs.run.Spec.Workspace.Origin.Node == spec.Placement.Node {
		explicitPin = false
	}

	normUsage, normPartial, _ := api.NormalizeUsage(spec.Harness, a.Result.Usage)
	obs := &attemptObs{
		key:                obsKey{run: rs.id, attempt: a.ID},
		seq:                finishSeq,
		finishedAt:         a.Finished,
		startedAt:          a.Started,
		placedAt:           a.Placed,
		repoKey:            rs.run.Spec.RepoKey,
		repo:               rs.run.Spec.Repo,
		node:               a.Node,
		harness:            spec.Harness,
		model:              resolvedModel,
		role:               spec.Role,
		stage:              spec.Stage,
		effort:             spec.Effort,
		readOnly:           spec.ReadOnly,
		scratch:            rs.run.Spec.Workspace.Scratch,
		canary:             isCanaryTask(rs.run, spec),
		isManager:          spec.MaxChildren > 0,
		workloadClass:      classifyWorkload(spec, rs.run.Spec.Workspace.Scratch),
		timeoutClass:       classifyTimeout(spec.Resources.TimeoutSeconds),
		attemptN:           a.N,
		cause:              a.Cause,
		outcome:            a.Result.Outcome,
		failureCode:        failCode,
		infraError:         infraErr,
		wallS:              wallS,
		agentS:             agentS,
		hasAgentTiming:     hasAgent,
		toolS:              toolS,
		hasToolTiming:      hasTool,
		toolTimingComplete: m.ToolTimingComplete,
		firstEventMS:       firstEv,
		partial:            m.Partial || a.Result.Usage.Partial || normPartial,
		usage:              a.Result.Usage,
		normUsage:          normUsage,
		turns:              m.Turns,
		toolCalls:          m.ToolCalls,
		toolErrors:         m.ToolErrors,
		explicitNodePin:    explicitPin,
		policyRev:          policyRev,
	}
	if a.Board != nil {
		obs.hasBoardExposure = true
		obs.boardExposedIDs = slices.Clone(a.Board.IDs)
		obs.boardExposedCount = len(a.Board.IDs)
		obs.boardExposedBytes = a.Board.Bytes
		obs.boardExposedOmitted = a.Board.Omitted
	}
	if m.BoardRead != nil {
		v := *m.BoardRead
		obs.boardRead = &v
	}
	return obs
}

func (s *obsStore) applyRunBoardStats(rs *runState) {
	if rs == nil || rs.run == nil {
		return
	}
	type counts struct{ posted, warnings, superseded, invalidated int }
	byAttempt := map[model.AttemptID]counts{}
	entries := rs.run.BoardEntries()
	byID := make(map[string]model.BoardEntry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
		if e.Attempt == "" {
			continue
		}
		c := byAttempt[e.Attempt]
		c.posted++
		if e.Kind == model.MsgWarning {
			c.warnings++
		}
		if e.Validity == model.BoardSuperseded || e.Validity == model.BoardRetracted {
			c.superseded++
		}
		if e.Validity == model.BoardInvalidated {
			c.invalidated++
		}
		byAttempt[e.Attempt] = c
	}
	for _, k := range s.byRun[rs.id] {
		obs := s.byKey[k]
		c := byAttempt[k.attempt]
		obs.boardPosted = c.posted
		obs.boardWarnings = c.warnings
		obs.boardSuperseded = c.superseded
		obs.boardInvalidated = c.invalidated
		obs.boardHasDecisionOrWarn = false
		obs.boardStaleExposureCount = 0
		obs.boardStaleSources = nil
		for _, id := range obs.boardExposedIDs {
			be, ok := byID[id]
			if !ok {
				continue
			}
			if be.Kind == model.MsgDecision || be.Kind == model.MsgWarning {
				obs.boardHasDecisionOrWarn = true
			}
			if (be.Validity == model.BoardInvalidated || be.Validity == model.BoardRetracted) &&
				be.ChangeSeq > 0 && int(be.ChangeSeq) <= len(rs.events) {
				changeTime := rs.events[be.ChangeSeq-1].Time
				if !obs.startedAt.IsZero() && !changeTime.Before(obs.startedAt) &&
					(obs.finishedAt.IsZero() || !changeTime.After(obs.finishedAt)) {
					obs.boardStaleExposureCount++
					if be.Attempt != "" && !slices.Contains(obs.boardStaleSources, be.Attempt) {
						obs.boardStaleSources = append(obs.boardStaleSources, be.Attempt)
					}
				}
			}
		}
	}
}

// rebuild hydrates the observation store deterministically across all loaded
// runs in stable (FinishedAt, RunID, Seq) order so overlapping runs never
// depend on run-creation order.
func (s *obsStore) rebuild(runs []*runState) {
	clear(s.byKey)
	clear(s.byRun)
	s.order = nil

	for _, rs := range runs {
		// Find finish sequence per attempt from stored events.
		finSeq := map[model.AttemptID]uint64{}
		for _, ev := range rs.events {
			if af, ok := ev.Body.(*model.AttemptFinished); ok {
				finSeq[af.Attempt] = ev.Seq
			}
		}
		for _, tid := range rs.run.Order {
			t := rs.run.Tasks[tid]
			if t.Spec.Kind != model.KindAgent {
				continue
			}
			for _, a := range t.Attempts {
				obs := buildAttemptObs(rs, t, a, finSeq[a.ID], 0)
				if obs == nil {
					continue
				}
				s.upsert(obs)
			}
		}
		// Attach required-check evidence and attempt-indexed board stats in the same run.
		s.applyRunChecks(rs)
		s.applyRunBoardStats(rs)
	}
	s.sortOrder()
}

func (s *obsStore) applyRunChecks(rs *runState) {
	// Map target agent attempt -> required check outcomes. All configured
	// required checks must finish and pass before requiredCheckPassed is true.
	reqChecks := map[string]bool{}
	for _, c := range rs.run.Spec.Checks {
		if c.Required {
			reqChecks[c.Name] = true
		}
	}
	if len(reqChecks) == 0 {
		return
	}
	passed := map[obsKey]bool{}
	seenCount := map[obsKey]int{}
	for _, tid := range rs.run.Order {
		ct := rs.run.Tasks[tid]
		if ct.Spec.Kind != model.KindCheck || !reqChecks[ct.Spec.Check] {
			continue
		}
		dec := ct.Current()
		if dec == nil || dec.Result == nil || len(dec.From) != 1 {
			continue
		}
		k := obsKey{run: rs.id, attempt: dec.From[0].Attempt}
		if _, ok := s.byKey[k]; !ok {
			continue
		}
		if seenCount[k] == 0 {
			passed[k] = dec.Result.Outcome == model.OutcomeDone
		} else if dec.Result.Outcome != model.OutcomeDone {
			passed[k] = false
		}
		seenCount[k]++
	}
	for k, n := range seenCount {
		obs := s.byKey[k]
		if !passed[k] {
			obs.hasRequiredCheck = true
			obs.requiredCheckPassed = false
		} else if n >= len(reqChecks) {
			obs.hasRequiredCheck = true
			obs.requiredCheckPassed = true
		}
	}
}

func (s *obsStore) upsert(obs *attemptObs) {
	if prev, exists := s.byKey[obs.key]; exists {
		*prev = *obs
		return
	}
	s.byKey[obs.key] = obs
	s.byRun[obs.key.run] = append(s.byRun[obs.key.run], obs.key)
	s.order = append(s.order, obs)
}

func (s *obsStore) sortOrder() {
	slices.SortFunc(s.order, func(a, b *attemptObs) int {
		return cmp.Or(
			a.finishedAt.Compare(b.finishedAt),
			cmp.Compare(a.key.run, b.key.run),
			cmp.Compare(a.seq, b.seq),
		)
	})
}

func (s *obsStore) recordFinished(rs *runState, ev model.Event, af *model.AttemptFinished, policyRev uint64) {
	a := rs.run.Attempt(af.Attempt)
	if a == nil {
		return
	}
	t := rs.run.Tasks[a.Task]
	if t == nil {
		return
	}
	if t.Spec.Kind == model.KindCheck {
		s.applyRunChecks(rs)
		return
	}
	obs := buildAttemptObs(rs, t, a, ev.Seq, policyRev)
	if obs == nil {
		return
	}
	existed := s.byKey[obs.key] != nil
	s.upsert(obs)
	s.applyRunBoardStats(rs)
	if !existed {
		s.sortOrder()
	}
}

func (s *obsStore) evictRun(run model.RunID) {
	keys := s.byRun[run]
	if len(keys) == 0 {
		return
	}
	for _, k := range keys {
		delete(s.byKey, k)
	}
	delete(s.byRun, run)
	s.order = slices.DeleteFunc(s.order, func(o *attemptObs) bool {
		return o.key.run == run
	})
}

// effectiveOutputTokS returns (rate, ok) for strict calibration eligibility:
// requires complete timing, non-partial usage/metrics, positive output volume,
// and positive setup+tool-excluded duration (no artificial 1s floor).
func (o *attemptObs) effectiveOutputTokS() (float64, bool) {
	if o.outcome != model.OutcomeDone || o.partial || o.scratch || o.canary || o.isManager {
		return 0, false
	}
	if !o.hasAgentTiming || !o.hasToolTiming || !o.toolTimingComplete {
		return 0, false
	}
	if o.usage.InputTokens == nil || o.usage.OutputTokens == nil || o.normUsage.OutputTokens < 50 {
		return 0, false
	}
	residual := o.agentS - o.toolS
	if residual <= 0 {
		return 0, false
	}
	return float64(o.normUsage.OutputTokens) / residual, true
}

func (o *attemptObs) rawOutputTokS() (float64, bool) {
	if o.outcome != model.OutcomeDone || o.partial || o.wallS < 1.0 || o.normUsage.OutputTokens <= 0 {
		return 0, false
	}
	return float64(o.normUsage.OutputTokens) / o.wallS, true
}

// ReloadPolicy reloads machine-only server model profiles and scheduler policy
// via Config.ReloadPolicy without restarting the server or mutating frozen
// active runs. On validation/load error, last-known-good policy stays active.
func (e *Engine) ReloadPolicy() (api.ConfigReloadResponse, error) {
	e.mu.Lock()
	loader := e.cfg.ReloadPolicy
	e.mu.Unlock()
	if loader == nil {
		return api.ConfigReloadResponse{}, invalid("config reload is not configured on this server")
	}
	next, err := loader()
	if err != nil {
		return api.ConfigReloadResponse{}, invalid("config reload failed (previous policy retained): %v", err)
	}
	next.Scheduler = normalizeSchedulerPolicy(next.Scheduler)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.policy.Rev++
	next.Rev = e.policy.Rev
	next.LoadedAt = e.now()
	next.Models = maps.Clone(next.Models)
	e.policy = next
	return api.ConfigReloadResponse{
		PolicyRev:   e.policy.Rev,
		LoadedAt:    e.policy.LoadedAt,
		ModelsCount: len(e.policy.Models),
		Scheduler:   e.policy.Scheduler,
		Note:        "Server [server.models] and [server.scheduler] reloaded; [node.model] overrides apply when nodes refresh/re-register.",
	}, nil
}

// Economics returns the authoritative server-computed 4-axis candidate view,
// run-aware effective capacity, observed performance/reliability, and replay
// coverage.
func (e *Engine) Economics(targetRun model.RunID, repoKey string) api.EconomicsResponse {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	cl := e.cluster(now)
	ld := newLoadWithLeases(cl.Holdings, cl.Leases)
	policy := e.policy

	resp := api.EconomicsResponse{
		PolicyRev:      policy.Rev,
		PolicyLoadedAt: policy.LoadedAt,
		Scheduler:      policy.Scheduler,
		ReplayCoverage: api.ReplayCoverage{
			StoredRuns:  len(e.runs) + len(e.skipped),
			LoadedRuns:  len(e.runs),
			SkippedRuns: len(e.skipped),
		},
		BasketSpec: api.StandardBasketV1Spec,
		Profiles:   maps.Clone(policy.Models),
	}

	// Build candidate key index from live fleet + configured server profiles.
	type candKey struct {
		node    string
		harness string
		model   string
	}
	candSet := map[candKey]struct{}{}
	liveNodes := sortedNodes(e.nodes)
	for _, n := range liveNodes {
		if !n.Live(now, e.cfg.Lease) {
			continue
		}
		for h, hs := range n.Info.Harnesses {
			if !hs.Installed {
				continue
			}
			for _, m := range hs.Models {
				if !strings.HasSuffix(m, "/*") {
					candSet[candKey{string(n.ID), h, m}] = struct{}{}
				}
			}
			// A wildcard or unrestricted inventory may still have a concrete default.
			if h == "pi" {
				if m, _, ok := hs.ResolveModel(""); ok {
					candSet[candKey{string(n.ID), h, m}] = struct{}{}
				}
			}
		}
	}
	// Also include configured cloud server profiles against ready cloud nodes (aggregated as "cloud").
	for key := range policy.Models {
		h, sel, ok := strings.Cut(key, ":")
		if !ok || h == "" || sel == "" {
			continue
		}
		if h != "pi" {
			candSet[candKey{"cloud", h, sel}] = struct{}{}
		}
	}

	// Pre-index observations by candidate key.
	obsByKey := map[candKey][]*attemptObs{}
	for _, o := range e.obs.order {
		if o.scratch || o.canary {
			continue
		}
		nodeKey := string(o.node)
		if o.harness != "pi" {
			nodeKey = "cloud"
		}
		k := candKey{nodeKey, o.harness, o.model}
		obsByKey[k] = append(obsByKey[k], o)
	}

	keys := slices.Collect(maps.Keys(candSet))
	slices.SortFunc(keys, func(a, b candKey) int {
		return cmp.Or(cmp.Compare(a.harness, b.harness), cmp.Compare(a.model, b.model), cmp.Compare(a.node, b.node))
	})

	for _, k := range keys {
		profKey := k.harness + ":" + k.model
		prof := policy.Models[profKey]
		ce := api.CandidateEconomics{
			Node:        k.node,
			Harness:     k.harness,
			Model:       k.model,
			QualityTier: prof.QualityTier,
			SpeedTier:   prof.SpeedTier,
			Billing:     prof.Billing,
			CostTier:    prof.CostTier,
			AsOf:        prof.AsOf,
			Source:      prof.Source,
			Calibration: "uncalibrated",
		}
		if prof.SpeedTier != "" {
			ce.SpeedTierSource = "server"
		}
		if b, ok := api.StandardBasketQuote(prof); ok {
			ce.BasketUSD = b
		}
		if k.node == "cloud" {
			ce.Locality = api.LocalityCloud
			if ce.Billing == "" {
				ce.Billing = "subscription"
			}
			ce.Capacity = e.cloudCandidateCapacity(liveNodes, now, ld, k.harness)
		} else {
			ns := e.nodes[model.NodeID(k.node)]
			ce.Locality = api.ModelLocality(k.harness, k.model, ns.Inference)
			if ce.Billing == "" && ce.Locality == api.LocalityLocal {
				ce.Billing = "local"
			}
			if ns != nil {
				if nt, ok := ns.Info.ModelSpeedTiers[k.model]; ok && nt != "" {
					ce.SpeedTier = nt
					ce.SpeedTierSource = "node"
				}
				ce.Capacity = e.nodeCandidateCapacity(ns, cl, ld, targetRun, k.harness, k.model)
			}
		}

		// Aggregate canonical observations for this candidate.
		allObs := obsByKey[k]
		if len(allObs) > 0 {
			populateCandidateStats(&ce, allObs, repoKey, prof)
		}
		resp.Candidates = append(resp.Candidates, ce)
	}
	return resp
}

func (e *Engine) cloudCandidateCapacity(nodes []*NodeState, now time.Time, ld *load, harness string) api.CandidateCapacity {
	cap := api.CandidateCapacity{Availability: "unready"}
	readyNodes := 0
	totalFree := 0
	unlimited := false
	for _, n := range nodes {
		if !n.Live(now, e.cfg.Lease) || n.Draining || n.Updating || len(n.Info.Problems) > 0 {
			continue
		}
		if _, locked := ld.exclusiveNodes[n.ID]; locked {
			continue
		}
		hs := n.Info.Harnesses[harness]
		if !hs.Ready {
			continue
		}
		readyNodes++
		nodeCap := n.Info.MaxTasks
		nodeFree := max(0, nodeCap-ld.tasks[n.ID])
		hCap := hs.MaxConcurrent
		if hCap > 0 {
			hFree := max(0, hCap-ld.nodeHarness[nodeHarnessKey{n.ID, harness}])
			if nodeCap == 0 || hFree < nodeFree {
				nodeFree = hFree
			}
			totalFree += nodeFree
		} else if nodeCap > 0 {
			totalFree += nodeFree
		} else {
			unlimited = true
		}
	}
	if readyNodes == 0 {
		return cap
	}
	globalCap := e.cfg.MaxConcurrent[harness]
	if globalCap > 0 {
		gFree := max(0, globalCap-ld.harness[harness])
		cap.HarnessFreeSlots = &gFree
		cap.TotalSlots = &globalCap
		if unlimited || gFree < totalFree {
			totalFree = gFree
			unlimited = false
		}
	}
	cap.ActiveSwarmAttempts = ld.harness[harness]
	if !unlimited {
		cap.EffectiveFreeSlots = &totalFree
		if totalFree > 0 {
			cap.Availability = "fits_now"
		} else {
			cap.Availability = "waiting"
		}
	} else {
		cap.Availability = "fits_now"
	}
	return cap
}

func (e *Engine) nodeCandidateCapacity(n *NodeState, cl *Cluster, ld *load, targetRun model.RunID, harness, concrete string) api.CandidateCapacity {
	cap := api.CandidateCapacity{Availability: "unknown"}
	if topo, ok := n.Info.ModelTopology[concrete]; ok {
		cap.GPUSlots = slices.Clone(topo.Slots)
		cap.GPUWildcard = topo.Wildcard
		cap.GPUUnknown = topo.Unknown
	}
	hs := n.Info.Harnesses[harness]
	if !hs.Ready || n.Draining || n.Updating || len(n.Info.Problems) > 0 {
		cap.Availability = "unready"
		return cap
	}
	// Populate raw inference probe state without losing Busy == -1 vs 0 distinction.
	var infEntry *api.InferenceModel
	for i := range n.Inference {
		if n.Inference[i].Model == concrete {
			infEntry = &n.Inference[i]
			break
		}
	}
	if infEntry != nil {
		cap.InferenceState = infEntry.State
		cap.InferenceSlots = infEntry.Slots
		cap.InferenceQueued = infEntry.Queued
		b := infEntry.Busy
		cap.InferenceBusy = &b
	}

	nm := nodeModel{n.ID, concrete}
	cap.ActiveSwarmAttempts = ld.nodeModel[nm]
	cap.ExternalReservedSlots = ld.extReserved[nm]
	if targetRun != "" {
		cap.RunReservedSlots = ld.runReserved[runNodeModel{targetRun, n.ID, concrete}]
	}

	// Compute run-aware effective free slots across model cap, leases, node harness cap, global harness cap, and node max_tasks.
	limit := n.Info.ModelLimits[concrete]
	if limit == 0 && len(ld.modelLeases[nm]) > 0 {
		limit = n.Info.MaxTasks
	}
	effFree := -1 // -1 means unbounded so far
	tighten := func(v int) {
		v = max(0, v)
		if effFree < 0 || v < effFree {
			effFree = v
		}
	}
	if limit > 0 {
		cap.TotalSlots = &limit
		if len(ld.modelLeases[nm]) > 0 {
			// Run-aware availability: how many additional attempts targetRun can add before exceeding limit.
			addable := 0
			// Use the exact committed-slot formula E + sum_r max(A_r, R_r).
			baseCommitted := ld.committedModelSlots(n.ID, concrete)
			if targetRun != "" {
				k := runNodeModel{targetRun, n.ID, concrete}
				ownUnused := max(0, ld.runReserved[k]-ld.runNodeModel[k])
				unreserved := max(0, limit-baseCommitted)
				addable = ownUnused + unreserved
			} else {
				addable = max(0, limit-baseCommitted)
			}
			tighten(addable)
		} else {
			tighten(limit - ld.nodeModel[nm])
		}
	}
	if n.Info.MaxTasks > 0 {
		tighten(n.Info.MaxTasks - ld.tasks[n.ID])
	}
	if hs.MaxConcurrent > 0 {
		hFree := max(0, hs.MaxConcurrent-ld.nodeHarness[nodeHarnessKey{n.ID, harness}])
		tighten(hFree)
	}
	if gCap := e.cfg.MaxConcurrent[harness]; gCap > 0 {
		gFree := max(0, gCap-ld.harness[harness])
		cap.HarnessFreeSlots = &gFree
		tighten(gFree)
	}
	if _, locked := ld.exclusiveNodes[n.ID]; locked {
		tighten(0)
	}
	if effFree >= 0 {
		cap.EffectiveFreeSlots = &effFree
	}

	// Deterministic GPU parked/conflict annotations (kept alongside raw InferenceState!).
	offer := Offer{ID: n.ID, Info: n.Info, Inference: n.Inference, Live: true}
	cap.ParkedBlockers = nodeGPUParkedBlockers(n.Info, n.Inference, cl.Holdings, cl.Leases, n.ID, concrete)
	gb := assessGPUConflict(offer, ld, concrete)
	if gb.blocked {
		zero := 0
		cap.EffectiveFreeSlots = &zero
	}

	switch {
	case infEntry != nil && infEntry.State == api.ModelOffline:
		if len(cap.ParkedBlockers) > 0 {
			cap.Availability = "parked"
		} else {
			cap.Availability = "offline"
		}
	case gb.blocked:
		cap.Availability = "parked"
	case cap.EffectiveFreeSlots != nil && *cap.EffectiveFreeSlots == 0:
		cap.Availability = "waiting"
	case infEntry != nil && infEntry.State == api.ModelSleeping:
		cap.Availability = "sleeping"
	case infEntry != nil && infEntry.State == api.ModelLoading:
		cap.Availability = "waiting"
	default:
		cap.Availability = "fits_now"
	}
	return cap
}

func populateCandidateStats(ce *api.CandidateEconomics, all []*attemptObs, repoKey string, prof api.ModelProfile) {
	ce.Samples = len(all)
	switch {
	case len(all) >= 5:
		ce.Calibration = "calibrated"
	case len(all) >= 1:
		ce.Calibration = "low_n"
	}

	var walls, agents, effToks, rawToks []float64
	firstAttempts, firstDone := 0, 0
	timeouts, infraErrs, retries := 0, 0, 0
	reqCheckCov, reqCheckPass := 0, 0

	var repoSpend, allSpend []float64

	for _, o := range all {
		if o.attemptN == 1 {
			firstAttempts++
			if o.outcome == model.OutcomeDone {
				firstDone++
			}
		} else {
			retries++
		}
		if o.outcome == model.OutcomeTimedOut || o.failureCode == model.FailTimeout {
			timeouts++
		}
		if o.infraError {
			infraErrs++
		}
		if o.hasRequiredCheck {
			reqCheckCov++
			if o.requiredCheckPassed {
				reqCheckPass++
			}
		}
		if o.outcome == model.OutcomeDone && !o.partial && !o.isManager {
			if o.wallS > 0 {
				walls = append(walls, o.wallS)
			}
			if o.hasAgentTiming && o.agentS > 0 {
				agents = append(agents, o.agentS)
			}
			if r, ok := o.effectiveOutputTokS(); ok {
				effToks = append(effToks, r)
			}
			if r, ok := o.rawOutputTokS(); ok {
				rawToks = append(rawToks, r)
			}
		}
		if usd, complete := api.ComputeUsageUSD(o.harness, o.usage, prof); usd != nil && complete {
			allSpend = append(allSpend, *usd)
			if repoKey != "" && o.repoKey == repoKey {
				repoSpend = append(repoSpend, *usd)
			}
		}
	}

	if len(walls) > 0 {
		slices.Sort(walls)
		ce.MedianWallS = round2(percentileFloat(walls, 0.50))
		ce.P90WallS = round2(percentileFloat(walls, 0.90))
	}
	if len(agents) > 0 {
		slices.Sort(agents)
		ce.MedianAgentS = round2(percentileFloat(agents, 0.50))
	}
	ce.TimingSamples = len(effToks)
	if len(effToks) > 0 {
		slices.Sort(effToks)
		ce.EffectiveOutTokS = round2(percentileFloat(effToks, 0.50))
	}
	if len(rawToks) > 0 {
		slices.Sort(rawToks)
		ce.RawOutTokS = round2(percentileFloat(rawToks, 0.50))
	}
	if firstAttempts > 0 {
		ce.FirstAttemptCompleteRate = round2(float64(firstDone) / float64(firstAttempts))
	}
	ce.TimeoutRate = round2(float64(timeouts) / float64(len(all)))
	ce.InfraErrorRate = round2(float64(infraErrs) / float64(len(all)))
	ce.RetryRate = round2(float64(retries) / float64(len(all)))
	ce.RequiredCheckCoverage = reqCheckCov
	if reqCheckCov > 0 {
		v := round2(float64(reqCheckPass) / float64(reqCheckCov))
		ce.RequiredCheckPassRate = &v
	}

	switch {
	case len(repoSpend) >= 3:
		slices.Sort(repoSpend)
		v := math.Round(percentileFloat(repoSpend, 0.50)*10000) / 10000
		ce.ComparableUSD = &v
		ce.ComparableSpendScope = "repo_stage"
		ce.SpendSamples = len(repoSpend)
	case len(allSpend) >= 3:
		slices.Sort(allSpend)
		v := math.Round(percentileFloat(allSpend, 0.50)*10000) / 10000
		ce.ComparableUSD = &v
		ce.ComparableSpendScope = "stage"
		ce.SpendSamples = len(allSpend)
	default:
		ce.ComparableSpendScope = "none"
	}
}
