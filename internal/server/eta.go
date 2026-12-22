package server

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// PlaceOptions configures pure, non-mutating ETA scoring and shadow evaluation
// in PlaceWithOptions.
type PlaceOptions struct {
	Policy    PolicySnapshot
	Telemetry *etaTelemetry
	Now       time.Time
	Since     time.Time // server start time, used to clamp voluntary wait age
}

type etaPerfKey struct {
	nodeKey       string
	harness       string
	model         string
	workloadClass string
}

type etaPerfStat struct {
	samples     int
	medianWallS float64
}

type etaTimeoutKey struct {
	node          model.NodeID
	harness       string
	model         string
	workloadClass string
	timeoutClass  string
}

type etaTimeoutStat struct {
	total               int
	timeouts            int
	distinctTimeoutRuns int
	lastTimeoutAt       time.Time
	recentSuccessAfter  bool
}

// etaTelemetry is an immutable pre-aggregated observation snapshot built from
// Engine.obs inside Engine.cluster so PlaceWithOptions stays 100% pure and
// lock-free.
type etaTelemetry struct {
	perfByWorkload map[etaPerfKey]etaPerfStat
	perfByModel    map[etaPerfKey]etaPerfStat
	timeoutByKey   map[etaTimeoutKey]etaTimeoutStat
}

const (
	etaMinCalibratedSamples = 3
	etaShrinkagePriorK      = 3.0
	etaTimeoutHalfLifeHours = 6.0
	etaProbeCooldownHours   = 2.0
)

func buildETATelemetry(obs *obsStore) *etaTelemetry {
	if obs == nil || len(obs.order) == 0 {
		return nil
	}
	t := &etaTelemetry{
		perfByWorkload: map[etaPerfKey]etaPerfStat{},
		perfByModel:    map[etaPerfKey]etaPerfStat{},
		timeoutByKey:   map[etaTimeoutKey]etaTimeoutStat{},
	}
	wallW := map[etaPerfKey][]float64{}
	wallM := map[etaPerfKey][]float64{}
	type toAccum struct {
		total      int
		timeouts   int
		runs       map[model.RunID]bool
		lastTO     time.Time
		lastDoneAt time.Time
	}
	toMap := map[etaTimeoutKey]*toAccum{}

	for _, o := range obs.order {
		if o.scratch || o.canary {
			continue
		}
		// Timeout reliability stats (excludes scratch/canary, groups strictly by
		// comparable (node, harness, model, workloadClass, timeoutClass)).
		tk := etaTimeoutKey{
			node:          o.node,
			harness:       o.harness,
			model:         o.model,
			workloadClass: o.workloadClass,
			timeoutClass:  o.timeoutClass,
		}
		acc := toMap[tk]
		if acc == nil {
			acc = &toAccum{runs: map[model.RunID]bool{}}
			toMap[tk] = acc
		}
		acc.total++
		if isTimeoutObs(o) {
			acc.timeouts++
			acc.runs[o.key.run] = true
			if o.finishedAt.After(acc.lastTO) {
				acc.lastTO = o.finishedAt
			}
		} else if o.outcome == model.OutcomeDone {
			if o.finishedAt.After(acc.lastDoneAt) {
				acc.lastDoneAt = o.finishedAt
			}
		}

		// Performance wall-time stats (non-manager completions only).
		if o.isManager || o.outcome != model.OutcomeDone || o.partial || o.wallS <= 0 {
			continue
		}
		nk := string(o.node)
		if o.harness != "pi" {
			nk = "cloud"
		}
		wk := etaPerfKey{nodeKey: nk, harness: o.harness, model: o.model, workloadClass: o.workloadClass}
		wallW[wk] = append(wallW[wk], o.wallS)
		mk := etaPerfKey{nodeKey: nk, harness: o.harness, model: o.model}
		wallM[mk] = append(wallM[mk], o.wallS)
	}

	for k, vals := range wallW {
		slices.Sort(vals)
		t.perfByWorkload[k] = etaPerfStat{samples: len(vals), medianWallS: percentileFloat(vals, 0.50)}
	}
	for k, vals := range wallM {
		slices.Sort(vals)
		t.perfByModel[k] = etaPerfStat{samples: len(vals), medianWallS: percentileFloat(vals, 0.50)}
	}
	for k, acc := range toMap {
		t.timeoutByKey[k] = etaTimeoutStat{
			total:               acc.total,
			timeouts:            acc.timeouts,
			distinctTimeoutRuns: len(acc.runs),
			lastTimeoutAt:       acc.lastTO,
			recentSuccessAfter:  !acc.lastTO.IsZero() && acc.lastDoneAt.After(acc.lastTO),
		}
	}
	return t
}

func (t *etaTelemetry) perfFor(node model.NodeID, harness, modelName, workloadClass string) (stat etaPerfStat, comparable bool) {
	if t == nil {
		return etaPerfStat{}, false
	}
	nk := string(node)
	if harness != "pi" {
		nk = "cloud"
	}
	if s, ok := t.perfByWorkload[etaPerfKey{nk, harness, modelName, workloadClass}]; ok && s.samples > 0 {
		return s, s.samples >= etaMinCalibratedSamples
	}
	if s, ok := t.perfByModel[etaPerfKey{nodeKey: nk, harness: harness, model: modelName}]; ok && s.samples > 0 {
		return s, false
	}
	return etaPerfStat{}, false
}

func (t *etaTelemetry) expectedBlockerDuration(h Holding) (float64, bool) {
	if t == nil || h.Harness == "" {
		return 0, false
	}
	nk := string(h.Node)
	if h.Harness != "pi" {
		nk = "cloud"
	}
	wc := h.WorkloadClass
	if wc == "" {
		wc = "code_leaf"
	}
	s, ok := t.perfByWorkload[etaPerfKey{nk, h.Harness, h.Model, wc}]
	if !ok || s.samples < etaMinCalibratedSamples || s.medianWallS <= 0 {
		return 0, false
	}
	return s.medianWallS, true
}

// coldDecomposedComponents returns fixed non-generation components (setup,
// tools, prefill) and reference generation time at speedPrior=1.0 for a
// workload class. Cold-start speedPrior applies ONLY to genRefS so total wall
// time is never falsely scaled by model speed ratios.
func coldDecomposedComponents(workloadClass string) (setupS, toolsS, prefillS, genRefS float64) {
	switch workloadClass {
	case "review_ro":
		return 12, 20, 10, 90
	case "accept", "fix":
		return 15, 35, 10, 120
	case "scratch":
		return 5, 5, 5, 30
	default: // code_leaf or unknown
		return 15, 45, 10, 120
	}
}

func wakeLatencyS(n Offer, harness, concrete string) float64 {
	m, ok := n.inferenceFor(harness, concrete)
	if !ok {
		return 0
	}
	switch m.State {
	case api.ModelSleeping:
		return 45.0
	case api.ModelLoading:
		return 15.0
	default:
		return 0
	}
}

func effectiveCandidateSpeedTier(c candidate, harness string, policy PolicySnapshot) string {
	sel := c.concrete
	if sel == "" {
		sel = c.reqModel
	}
	if sel != "" {
		if t := c.node.Info.ModelSpeedTiers[sel]; t != "" {
			return t
		}
		if prof, ok := policy.Models[harness+":"+sel]; ok && prof.SpeedTier != "" {
			return prof.SpeedTier
		}
	}
	return ""
}

type scoredCandidate struct {
	cand       candidate
	etaS       float64
	execS      float64
	wakeS      float64
	penaltyS   float64
	calibrated bool
	probed     bool
}

// scoreCandidateETA evaluates the decomposed ETA for one candidate without
// queue wait (queue wait is added separately for busy candidates).
func scoreCandidateETA(w Want, c candidate, ld *load, opts PlaceOptions, probedThisPass map[nodeModel]bool) scoredCandidate {
	wc := w.WorkloadClass
	if wc == "" {
		wc = "code_leaf"
	}
	setupS, toolsS, prefillS, genRefS := coldDecomposedComponents(wc)
	tier := effectiveCandidateSpeedTier(c, w.Harness, opts.Policy)
	speedPrior := api.SpeedTierPrior(tier)
	coldExecS := setupS + toolsS + prefillS + genRefS/speedPrior

	modelName := c.concrete
	if modelName == "" {
		modelName = w.Model
	}

	execS := coldExecS
	calibrated := false
	if opts.Telemetry != nil {
		if stat, cal := opts.Telemetry.perfFor(c.node.ID, w.Harness, modelName, wc); stat.samples > 0 && stat.medianWallS > 0 {
			// Shrinkage blend toward empirical medianWallS WITHOUT ever
			// double-scaling empirical wall times by speedPrior.
			alpha := float64(stat.samples) / (float64(stat.samples) + etaShrinkagePriorK)
			execS = alpha*stat.medianWallS + (1.0-alpha)*coldExecS
			calibrated = cal
		}
	}

	wakeS := wakeLatencyS(c.node, w.Harness, modelName)

	// Decaying timeout penalty with deterministic non-speculative recovery probe.
	var penaltyS float64
	probed := false
	if opts.Telemetry != nil && !opts.Now.IsZero() {
		tc := w.TimeoutClass
		if tc == "" {
			tc = classifyTimeout(w.Res.TimeoutSeconds)
		}
		tk := etaTimeoutKey{
			node:          c.node.ID,
			harness:       w.Harness,
			model:         modelName,
			workloadClass: wc,
			timeoutClass:  tc,
		}
		to, ok := opts.Telemetry.timeoutByKey[tk]
		if ok && to.distinctTimeoutRuns >= 2 && to.timeouts >= 2 && to.total >= 3 && !to.recentSuccessAfter && !to.lastTimeoutAt.IsZero() {
			ageH := math.Max(0, opts.Now.Sub(to.lastTimeoutAt).Hours())
			// Deterministic non-speculative recovery probe after cooldown when idle.
			if ageH >= etaProbeCooldownHours && canProbeIdle(w, c, modelName, ld, probedThisPass) {
				probed = true
			} else {
				decay := math.Pow(0.5, ageH/etaTimeoutHalfLifeHours)
				rate := float64(to.timeouts) / float64(to.total)
				toSec := float64(w.Res.TimeoutSeconds)
				if toSec <= 0 {
					toSec = 600
				}
				penaltyS = decay * rate * toSec
			}
		}
	}

	total := math.Round((wakeS+execS+penaltyS)*10) / 10
	return scoredCandidate{
		cand:       c,
		etaS:       total,
		execS:      execS,
		wakeS:      wakeS,
		penaltyS:   penaltyS,
		calibrated: calibrated,
		probed:     probed,
	}
}

// canProbeIdle verifies that a timed-out candidate is eligible for a single
// non-speculative recovery probe. For local Pi models, it requires a matching
// ready inference report with verified idle occupancy (Busy == 0 && Queued == 0),
// preserving unknown-occupancy (Busy == -1) semantics.
func canProbeIdle(w Want, c candidate, modelName string, ld *load, probedThisPass map[nodeModel]bool) bool {
	nm := nodeModel{c.node.ID, modelName}
	if ld.nodeModel[nm] != 0 || probedThisPass[nm] {
		return false
	}
	if w.Harness == "pi" {
		m, ok := c.node.inferenceFor(w.Harness, modelName)
		if !ok || m.State != api.ModelReady || m.Busy != 0 || m.Queued != 0 {
			return false
		}
	}
	return true
}

// pickBestETAFit selects the winning fitting candidate in two transitive steps:
//  1. Within each models[] rank, select the best candidate inside the
//     minRankETA * etaMargin band using the shared legacy comparator
//     (residency tier -> rank -> priority -> locality -> load -> node ID).
//  2. Across ranks, never let an uncalibrated cold speed prior cause a
//     lower-preference models[] entry to eject a higher-preference entry from
//     eligibility; cross-rank ejection requires either comparable calibrated
//     evidence or an active timeout penalty on the higher-preference entry.
func pickBestETAFit(w Want, scored []scoredCandidate, ld *load, etaMargin float64) scoredCandidate {
	if etaMargin < 1.0 {
		etaMargin = 1.25
	}
	byRank := map[int][]scoredCandidate{}
	var ranks []int
	for _, s := range scored {
		if _, ok := byRank[s.cand.rank]; !ok {
			ranks = append(ranks, s.cand.rank)
		}
		byRank[s.cand.rank] = append(byRank[s.cand.rank], s)
	}
	slices.Sort(ranks)

	reps := make([]scoredCandidate, 0, len(ranks))
	for _, r := range ranks {
		group := byRank[r]
		minETA := group[0].etaS
		for _, s := range group[1:] {
			if s.etaS < minETA {
				minETA = s.etaS
			}
		}
		cutoff := minETA * etaMargin
		var band []scoredCandidate
		for _, s := range group {
			if s.etaS <= cutoff {
				band = append(band, s)
			}
		}
		winner := slices.MinFunc(band, func(a, b scoredCandidate) int {
			return compareCandidates(w, ld, a.cand, b.cand)
		})
		reps = append(reps, winner)
	}
	if len(reps) == 1 {
		return reps[0]
	}

	var eligible []scoredCandidate
	for i, a := range reps {
		ejected := false
		for j, b := range reps {
			if i == j || b.etaS*etaMargin >= a.etaS {
				continue
			}
			// A higher-preference model that is also strictly faster always
			// wins; a lower-preference model may eject a higher-preference
			// model only on comparable calibrated evidence or an active
			// empirical timeout penalty on the higher-preference model.
			canCross := b.cand.rank < a.cand.rank ||
				(a.calibrated && b.calibrated) ||
				(a.penaltyS > 0 && b.penaltyS == 0 && (b.wakeS+b.penaltyS) < (a.wakeS+a.penaltyS))
			if canCross {
				ejected = true
				break
			}
		}
		if !ejected {
			eligible = append(eligible, a)
		}
	}
	if len(eligible) == 0 {
		eligible = reps
	}
	return slices.MinFunc(eligible, func(a, b scoredCandidate) int {
		return compareCandidates(w, ld, a.cand, b.cand)
	})
}

// estimateUnclampedWait simulates releasing predictable active Swarm blockers
// one by one in earliest-remaining-time order and checks fitsConcrete after
// each release. It NEVER clamps long blockers to max_wait_seconds and abstains
// whenever blocking release time is uncertain (uncalibrated, overrunning,
// waiting-only, external traffic, or foreign lease).
func estimateUnclampedWait(
	w Want,
	busyCand candidate,
	allHolds []Holding,
	claimedBlockers map[int]bool,
	leases []api.Lease,
	nodes []Offer,
	maxConcurrent map[string]int,
	ld *load,
	opts PlaceOptions,
) (estWaitS float64, releasedIdx []int, ok bool) {
	if opts.Now.IsZero() || opts.Telemetry == nil || busyCand.node.Updating {
		return 0, nil, false
	}
	if _, locked := ld.exclusiveNodes[busyCand.node.ID]; locked {
		return 0, nil, false
	}
	// External unknown/untracked traffic on target model or conflicting GPU model
	// makes release timing unpredictable -> abstain cleanly.
	if w.Harness == "pi" && busyCand.concrete != "" {
		if m, has := busyCand.node.inferenceFor(w.Harness, busyCand.concrete); has {
			if m.Busy == -1 || m.Queued > 0 {
				return 0, nil, false
			}
			if m.Busy > ld.nodeModel[nodeModel{busyCand.node.ID, busyCand.concrete}] {
				return 0, nil, false
			}
		}
		for _, om := range busyCand.node.Inference {
			if om.Model == "" || om.Model == busyCand.concrete {
				continue
			}
			if !api.ModelsConflictGPU(busyCand.node.Info.ModelTopology, busyCand.concrete, om.Model) {
				continue
			}
			if om.Busy == -1 || om.Queued > 0 {
				return 0, nil, false
			}
			if om.Busy > ld.nodeModel[nodeModel{busyCand.node.ID, om.Model}] {
				return 0, nil, false
			}
		}
	}

	// Identify predictable active Swarm blockers (never waiting, never already
	// claimed by an earlier deferrer, never uncalibrated or overrunning).
	type blocker struct {
		idx  int
		remS float64
		hold Holding
	}
	var predictable []blocker
	for i, h := range allHolds {
		if claimedBlockers[i] || h.Waiting {
			continue
		}
		if h.Node != busyCand.node.ID && h.Run != w.Run && (w.Harness == "" || h.Harness != w.Harness) {
			continue
		}
		expDur, cal := opts.Telemetry.expectedBlockerDuration(h)
		if !cal || expDur <= 0 {
			continue
		}
		ref := h.Started
		if ref.IsZero() {
			ref = h.Placed
		}
		if ref.IsZero() {
			continue
		}
		el := opts.Now.Sub(ref).Seconds()
		if el < 0 {
			el = 0
		}
		// Already overrunning blocker has unpredictable tail duration -> leave held!
		if el >= expDur {
			continue
		}
		predictable = append(predictable, blocker{idx: i, remS: expDur - el, hold: h})
	}
	if len(predictable) == 0 {
		return 0, nil, false
	}
	slices.SortFunc(predictable, func(a, b blocker) int {
		return cmp.Or(cmp.Compare(a.remS, b.remS), cmp.Compare(a.idx, b.idx))
	})

	released := map[int]bool{}
	var releasedList []int
	for _, b := range predictable {
		released[b.idx] = true
		releasedList = append(releasedList, b.idx)

		var remHolds []Holding
		releasedModelCount := map[nodeModel]int{}
		for i, h := range allHolds {
			if released[i] {
				if h.Harness == "pi" && h.Model != "" {
					releasedModelCount[nodeModel{h.Node, h.Model}]++
				}
				continue
			}
			remHolds = append(remHolds, h)
		}
		sim := newLoadWithLeases(remHolds, leases)
		// Carry over external Busy floor reduced only by released Swarm holdings.
		for _, n := range nodes {
			for _, m := range n.Inference {
				nm := nodeModel{n.ID, m.Model}
				adjBusy := max(0, m.Busy-releasedModelCount[nm])
				sim.models[nm] = max(sim.models[nm], adjBusy)
			}
		}
		if sim.capped(w, maxConcurrent) == "" && sim.fitsConcrete(busyCand.node, w, busyCand.concrete) {
			return math.Round(b.remS*10) / 10, releasedList, true
		}
	}
	return 0, nil, false
}

type etaEvaluation struct {
	bestFit       scoredCandidate
	chosenScore   scoredCandidate
	shouldWait    bool
	waitTarget    candidate
	waitEstS      float64
	waitTotalETAS float64
	waitReason    string
	waitReleased  []int
}

func evaluateETA(
	w Want,
	onlineCands []candidate,
	fitCands []candidate,
	legacyPicked candidate,
	allHolds []Holding,
	claimedBlockers map[int]bool,
	leases []api.Lease,
	nodes []Offer,
	maxConcurrent map[string]int,
	ld *load,
	opts PlaceOptions,
	probedThisPass map[nodeModel]bool,
) etaEvaluation {
	policy := normalizeSchedulerPolicy(opts.Policy.Scheduler)
	scoredFits := make([]scoredCandidate, len(fitCands))
	var chosenScore scoredCandidate
	for i, c := range fitCands {
		sc := scoreCandidateETA(w, c, ld, opts, probedThisPass)
		scoredFits[i] = sc
		if c.node.ID == legacyPicked.node.ID && c.concrete == legacyPicked.concrete {
			chosenScore = sc
		}
	}
	bestFit := pickBestETAFit(w, scoredFits, ld, policy.ETAMargin)
	ev := etaEvaluation{
		bestFit:     bestFit,
		chosenScore: chosenScore,
	}
	if policy.Mode == "rank_fit" {
		return ev
	}

	// Evaluate whether waiting for a busy online candidate beats placing now on
	// bestFit. Guardrails:
	//  1. Never trigger voluntary wait solely from coarse speed_tier difference
	//     (both busy target and bestFit must have calibrated comparable stats).
	//  2. Voluntary wait age clamped by later(w.Created, opts.Since) < maxWait.
	//  3. Unclamped est_wait_full <= maxWait AND simulated release passes fitsConcrete.
	//  4. Total wait+ETA beats bestFit by eta_margin (waitTotalETA * etaMargin < bestFit.etaS).
	maxWaitS := float64(policy.MaxWaitSeconds)
	if maxWaitS <= 0 || opts.Now.IsZero() || !bestFit.calibrated {
		return ev
	}
	refCreated := w.Created
	if refCreated.IsZero() {
		refCreated = w.Declared
	}
	wantAge := opts.Now.Sub(later(refCreated, opts.Since))
	if wantAge < 0 {
		wantAge = 0
	}
	if wantAge >= time.Duration(policy.MaxWaitSeconds)*time.Second {
		return ev
	}

	fitSet := map[nodeModel]bool{}
	for _, c := range fitCands {
		fitSet[nodeModel{c.node.ID, c.concrete}] = true
	}

	var bestWaitCand candidate
	bestWaitTotal := math.MaxFloat64
	var bestWaitEst float64
	var bestWaitRel []int

	for _, c := range onlineCands {
		if fitSet[nodeModel{c.node.ID, c.concrete}] || c.node.Updating {
			continue
		}
		sc := scoreCandidateETA(w, c, ld, opts, probedThisPass)
		if !sc.calibrated {
			continue
		}
		estWait, relIdx, ok := estimateUnclampedWait(w, c, allHolds, claimedBlockers, leases, nodes, maxConcurrent, ld, opts)
		if !ok || estWait <= 0 || estWait > maxWaitS {
			continue
		}
		totalETA := math.Round((estWait+sc.etaS)*10) / 10
		if totalETA*policy.ETAMargin < bestFit.etaS && totalETA < bestWaitTotal {
			bestWaitTotal = totalETA
			bestWaitCand = c
			bestWaitEst = estWait
			bestWaitRel = relIdx
		}
	}

	if bestWaitCand.node.ID != "" {
		ev.shouldWait = true
		ev.waitTarget = bestWaitCand
		ev.waitEstS = bestWaitEst
		ev.waitTotalETAS = bestWaitTotal
		ev.waitReleased = bestWaitRel
		ev.waitReason = fmt.Sprintf("waiting %.0fs for faster %s (ETA %.0fs vs %.0fs on %s; cap %ds)",
			bestWaitEst, bestWaitCand.node.ID, bestWaitTotal, bestFit.etaS, bestFit.cand.node.ID, policy.MaxWaitSeconds)
	}
	return ev
}
