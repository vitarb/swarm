package server

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Offer is a node as the scheduler sees it.
type Offer struct {
	ID            model.NodeID
	Info          api.NodeInfo
	Inference     []api.InferenceModel
	Live          bool
	Draining      bool
	Updating      bool
	UpdateStalled bool // Updating has been latched past updateGrace without completing
}

// Placement assigns one attempt to a node at the node's current epoch.
type Placement struct {
	Run      model.RunID
	Attempt  model.AttemptID
	Node     model.NodeID
	Epoch    uint64
	Model    string               // resolved concrete model selector when distinct from task spec
	Evidence *api.PlacementRecord // compact decision-time explanation recorded only when committed
}

// Miss says why an attempt was not placed.
type Miss struct {
	Reason string // short and human: the dashboard shows it
	// Starved: no node could ever take it, or every node that could is held
	// only by waiting attempts, so nothing executing will free room for it.
	Starved bool
}

type Plan struct {
	Placed []Placement
	Missed map[model.AttemptID]Miss
}

// Place is the scheduler: it places wants, oldest declaration first, on nodes
// given what holds them now. A want that does not fit is skipped and later
// ones may still be placed (backfill).
func Place(wants []Want, holds []Holding, nodes []Offer, maxConcurrent map[string]int) Plan {
	return PlaceWithLeases(wants, holds, nodes, maxConcurrent, nil)
}

// PlaceWithLeases runs Place while enforcing durable fleet reservations.
func PlaceWithLeases(wants []Want, holds []Holding, nodes []Offer, maxConcurrent map[string]int, leases []api.Lease) Plan {
	return PlaceWithOptions(wants, holds, nodes, maxConcurrent, leases, PlaceOptions{})
}

// PlaceWithOptions runs the scheduler with leases, GPU mutual exclusion, and
// optional decomposed ETA scoring (mode = "" | "shadow" | "rank_fit" | "wait").
func PlaceWithOptions(wants []Want, holds []Holding, nodes []Offer, maxConcurrent map[string]int, leases []api.Lease, opts PlaceOptions) Plan {
	plan := Plan{Missed: map[model.AttemptID]Miss{}}
	activeHolds := slices.Clone(holds)
	claimedBlockers := map[int]bool{}
	probedThisPass := map[nodeModel]bool{}
	schedMode := opts.Policy.Scheduler.Mode
	ld := newLoadWithLeases(activeHolds, leases)
	// Busy slots may already include our own agents. Take the larger
	// number once, then account for every new placement in this pass.
	for _, n := range nodes {
		for _, m := range n.Inference {
			key := nodeModel{n.ID, m.Model}
			ld.models[key] = max(ld.models[key], m.Busy)
		}
	}
	queue := slices.Clone(wants)
	slices.SortStableFunc(queue, older)
	for _, w := range queue {
		feasible, why := filter(w, nodes)
		if len(feasible) == 0 {
			plan.Missed[w.Attempt] = Miss{Reason: why, Starved: true}
			continue
		}
		if why := ld.capped(w, maxConcurrent); why != "" {
			// Caps are held by executing attempts, which will finish.
			plan.Missed[w.Attempt] = Miss{Reason: why}
			continue
		}
		// Filter confirmed offline candidates BEFORE retry avoidance so an
		// untried node with an offline model never traps a retry when a
		// previously tried node is online and usable.
		allOnline, offlineWhy := assessOnlineCandidates(w, feasible)
		if len(allOnline) == 0 {
			plan.Missed[w.Attempt] = Miss{
				Reason:  offlineWhy,
				Starved: true,
			}
			continue
		}
		onlineCands := slices.DeleteFunc(slices.Clone(allOnline), func(c candidate) bool {
			return w.Avoid[c.node.ID]
		})
		if len(onlineCands) == 0 {
			onlineCands = allOnline
		}
		fitCands := slices.DeleteFunc(slices.Clone(onlineCands), func(c candidate) bool {
			return c.node.Updating || !ld.fitsConcrete(c.node, w, c.concrete)
		})
		if len(fitCands) == 0 {
			onlineNodes := uniqueCandidateNodes(onlineCands)
			updating := slices.ContainsFunc(onlineNodes, func(n Offer) bool { return n.Updating })
			anyCanDrain := false
			var gpuReasons []string
			seenGPU := map[string]bool{}
			for _, c := range onlineCands {
				if c.node.Updating {
					if (!c.node.UpdateStalled && ld.tasks[c.node.ID] == 0 && ld.waiting[c.node.ID] == 0) || ld.tasks[c.node.ID] > 0 {
						anyCanDrain = true
					}
					continue
				}
				if _, locked := ld.exclusiveNodes[c.node.ID]; locked {
					anyCanDrain = true
					continue
				}
				if gb := assessGPUConflict(c.node, ld, c.concrete); gb.blocked {
					if gb.canDrain {
						anyCanDrain = true
					}
					if gb.reason != "" && !seenGPU[gb.reason] {
						seenGPU[gb.reason] = true
						gpuReasons = append(gpuReasons, gb.reason)
					}
					continue
				}
				if !ld.fitsCapacity(c.node, w) {
					if ld.tasks[c.node.ID] > 0 {
						anyCanDrain = true
					}
					continue
				}
				if c.concrete != "" {
					nm := nodeModel{c.node.ID, c.concrete}
					limit := c.node.Info.ModelLimits[c.concrete]
					if limit == 0 && len(ld.modelLeases[nm]) > 0 {
						limit = c.node.Info.MaxTasks
					}
					if limit > 0 {
						if len(ld.modelLeases[nm]) > 0 && ld.projectedCommittedModelSlots(c.node.ID, c.concrete, w.Run) > limit {
							anyCanDrain = true
							continue
						}
						if ld.nodeModel[nm] >= limit && ld.nodeModel[nm] > 0 {
							anyCanDrain = true
							continue
						}
					}
				}
			}
			reason := ld.capacityReason(onlineNodes, onlineCands, w)
			if updating && !slices.ContainsFunc(onlineNodes, func(n Offer) bool { return !n.Updating }) {
				reason = "waiting for " + nodeNames(onlineNodes) + " to finish updating"
			} else if lReason := ld.leaseBlockReason(onlineCands, w); lReason != "" {
				reason = lReason
			} else if len(gpuReasons) > 0 {
				slices.Sort(gpuReasons)
				reason = "waiting: " + strings.Join(gpuReasons, "; ")
			} else if mReason := ld.modelCapReason(onlineCands, w); mReason != "" {
				reason = mReason
			}
			onlineSet := map[model.NodeID]bool{}
			for _, n := range onlineNodes {
				onlineSet[n.ID] = true
			}
			var off []Offer
			for _, n := range feasible {
				if !onlineSet[n.ID] && !w.Avoid[n.ID] {
					off = append(off, n)
				}
			}
			if len(off) > 0 {
				reason += fmt.Sprintf(" (model offline on %s)", nodeNames(off))
			}
			plan.Missed[w.Attempt] = Miss{
				Reason:  reason,
				Starved: !anyCanDrain,
			}
			continue
		}
		legacyPicked := bestCandidate(w, fitCands, ld)
		picked := legacyPicked
		var etaEv *etaEvaluation
		if schedMode == "shadow" || schedMode == "rank_fit" || schedMode == "wait" {
			ev := evaluateETA(w, onlineCands, fitCands, legacyPicked, activeHolds, claimedBlockers, leases, nodes, maxConcurrent, ld, opts, probedThisPass)
			etaEv = &ev
			if schedMode == "wait" && ev.shouldWait {
				// Reserve the soon-to-release blocker(s) so later wants in this
				// pass cannot double-count the same releasing slot.
				for _, idx := range ev.waitReleased {
					claimedBlockers[idx] = true
				}
				plan.Missed[w.Attempt] = Miss{
					Reason:  ev.waitReason,
					Starved: false, // genuine voluntary deferral with online fallback
				}
				continue
			}
			if schedMode == "rank_fit" || schedMode == "wait" {
				picked = ev.bestFit.cand
				if ev.bestFit.probed {
					pm := picked.concrete
					if pm == "" {
						pm = w.Model
					}
					probedThisPass[nodeModel{picked.node.ID, pm}] = true
				}
			}
		}
		placedModel := ""
		if picked.concrete != "" && picked.concrete != w.Model {
			placedModel = picked.concrete
		}
		ev := buildPlacementEvidence(w, nodes, feasible, len(fitCands), picked, ld)
		if etaEv != nil && ev != nil {
			ev.ShadowFitNode = etaEv.bestFit.cand.node.ID
			ev.ShadowFitModel = etaEv.bestFit.cand.concrete
			ev.ShadowFitS = etaEv.bestFit.etaS
			if schedMode == "shadow" {
				ev.ChosenPredictedS = etaEv.chosenScore.etaS
				if etaEv.shouldWait {
					ev.ShadowAction = "wait"
					ev.ShadowNode = etaEv.waitTarget.node.ID
					ev.ShadowModel = etaEv.waitTarget.concrete
					ev.ShadowPredictedS = etaEv.waitTotalETAS
				} else {
					ev.ShadowAction = "place"
					ev.ShadowNode = etaEv.bestFit.cand.node.ID
					ev.ShadowModel = etaEv.bestFit.cand.concrete
					ev.ShadowPredictedS = etaEv.bestFit.etaS
				}
			} else {
				ev.ChosenPredictedS = etaEv.bestFit.etaS
				ev.ShadowAction = "place"
				ev.ShadowNode = etaEv.bestFit.cand.node.ID
				ev.ShadowModel = etaEv.bestFit.cand.concrete
				ev.ShadowPredictedS = etaEv.bestFit.etaS
				if picked.node.ID != legacyPicked.node.ID || picked.concrete != legacyPicked.concrete {
					ev.Reason = "eta_rank"
					ev.Summary = fmt.Sprintf("eta_rank on %s (%.0fs vs %.0fs on %s)",
						picked.node.ID, etaEv.bestFit.etaS, etaEv.chosenScore.etaS, legacyPicked.node.ID)
				}
			}
		}
		newHold := Holding{
			Run: w.Run, Attempt: w.Attempt, Node: picked.node.ID, Harness: w.Harness,
			Model: picked.concrete, Res: w.Res, Placed: opts.Now, WorkloadClass: w.WorkloadClass,
		}
		ld.add(newHold)
		activeHolds = append(activeHolds, newHold)
		plan.Placed = append(plan.Placed, Placement{
			Run: w.Run, Attempt: w.Attempt, Node: picked.node.ID, Epoch: picked.node.Info.Epoch, Model: placedModel,
			Evidence: ev,
		})
	}
	return plan
}

// buildPlacementEvidence constructs a compact, deterministic decision-time
// explanation of why picked was chosen and what alternatives were available.
func buildPlacementEvidence(w Want, allNodes, feasible []Offer, fitCount int, picked candidate, ld *load) *api.PlacementRecord {
	chosenModel := picked.concrete
	if chosenModel == "" {
		chosenModel = w.Model
	}
	rec := &api.PlacementRecord{
		Attempt:     w.Attempt,
		Run:         w.Run,
		Task:        w.Task,
		Node:        picked.node.ID,
		Model:       chosenModel,
		ExplicitPin: w.Placement.Node != "" && w.Pin == "",
		FitCount:    fitCount,
	}
	altNodes := feasible
	altWant := w
	if rec.ExplicitPin {
		// When the task was explicitly pinned to one node, also evaluate what
		// other nodes in the fleet could have accepted it without the pin.
		altWant.Placement.Node = ""
		if unpinnedFeasible, _ := filter(altWant, allNodes); len(unpinnedFeasible) > 0 {
			altNodes = unpinnedFeasible
		}
	}
	allExpanded := expandCandidates(altNodes, altWant)
	// Evaluate top alternatives across feasible nodes (excluding the chosen pair).
	type altEntry struct {
		cand candidate
		alt  api.PlacementAlternative
	}
	var alts []altEntry
	var blockedHigher []model.NodeID
	seenHigher := map[model.NodeID]bool{}
	for _, c := range allExpanded {
		if c.node.ID == picked.node.ID && c.concrete == picked.concrete {
			continue
		}
		avail, why := classifyCandidateAvailability(c, w, ld)
		alts = append(alts, altEntry{
			cand: c,
			alt: api.PlacementAlternative{
				Node:         c.node.ID,
				Model:        c.concrete,
				Availability: avail,
				Reason:       why,
			},
		})
		// Track higher-preference/higher-priority online alternatives that did not fit.
		if avail == "busy" || avail == "gpu_parked" || avail == "leased" || avail == "updating" {
			better := c.rank < picked.rank ||
				(c.rank == picked.rank && c.node.Info.Priority > picked.node.Info.Priority)
			if better && !seenHigher[c.node.ID] {
				seenHigher[c.node.ID] = true
				blockedHigher = append(blockedHigher, c.node.ID)
			}
		}
	}
	slices.SortFunc(alts, func(a, b altEntry) int {
		return cmp.Or(
			cmp.Compare(a.cand.rank, b.cand.rank),
			-cmp.Compare(a.cand.node.Info.Priority, b.cand.node.Info.Priority),
			cmp.Compare(a.cand.node.ID, b.cand.node.ID),
			cmp.Compare(a.cand.concrete, b.cand.concrete),
		)
	})
	if len(alts) > 4 {
		alts = alts[:4]
	}
	for _, ae := range alts {
		rec.Alternatives = append(rec.Alternatives, ae.alt)
	}

	avoidedFeasible := false
	if len(w.Avoid) > 0 && !w.Avoid[picked.node.ID] {
		for _, n := range feasible {
			if w.Avoid[n.ID] {
				avoidedFeasible = true
				break
			}
		}
	}
	slices.Sort(blockedHigher)

	switch {
	case w.Pin != "":
		rec.Reason = "deps_bind"
		rec.Summary = fmt.Sprintf("deps=bind on %s", picked.node.ID)
	case w.Placement.Node != "":
		rec.Reason = "explicit_pin"
		rec.Summary = fmt.Sprintf("explicit pin to %s", picked.node.ID)
	case avoidedFeasible:
		rec.Reason = "retry_avoid"
		rec.Summary = fmt.Sprintf("retry on %s (avoided prior node)", picked.node.ID)
	case len(blockedHigher) > 0:
		rec.Reason = "spillover_busy"
		names := make([]string, len(blockedHigher))
		for i, id := range blockedHigher {
			names[i] = string(id)
		}
		rec.Summary = fmt.Sprintf("spillover to %s (%s busy/blocked)", picked.node.ID, strings.Join(names, ","))
	case picked.node.residencyTierConcrete(w.Harness, picked.concrete, ld) >= 2:
		rec.Reason = "ready_primary"
		rec.Summary = fmt.Sprintf("ready primary %s", picked.node.ID)
	default:
		rec.Reason = "fallback"
		rec.Summary = fmt.Sprintf("placed on %s", picked.node.ID)
	}
	return rec
}

func classifyCandidateAvailability(c candidate, w Want, ld *load) (avail, why string) {
	if w.Avoid[c.node.ID] {
		return "avoid", "prior attempt failed/lost"
	}
	if c.concrete != "" && w.Harness != "" {
		if m, ok := c.node.inferenceFor(w.Harness, c.concrete); ok && m.State == api.ModelOffline {
			return "offline", "model offline"
		}
	}
	if c.node.Updating {
		return "updating", "node updating"
	}
	if ld.fitsConcrete(c.node, w, c.concrete) {
		if c.concrete != "" && w.Harness != "" {
			if m, ok := c.node.inferenceFor(w.Harness, c.concrete); ok && m.State == api.ModelSleeping {
				return "sleeping", "model sleeping (on-demand wake)"
			}
		}
		return "fits_now", ""
	}
	if gb := assessGPUConflict(c.node, ld, c.concrete); gb.blocked {
		return "gpu_parked", gb.reason
	}
	if lr := ld.leaseBlockReason([]candidate{c}, w); lr != "" {
		return "leased", lr
	}
	return "busy", "capacity full"
}

// older orders wants by task declaration (the fairness rule across runs),
// prioritizing critical-path tasks with more downstream dependents ahead of
// leaf tasks within the same declaration timestamp, then declaration order.
func older(a, b Want) int {
	return cmp.Or(
		a.Declared.Compare(b.Declared),
		cmp.Compare(b.Dependents, a.Dependents),
		cmp.Compare(a.Run, b.Run),
		cmp.Compare(a.Order, b.Order),
	)
}

// untried returns the feasible nodes where no earlier attempt of the task was
// lost or failed for the node's own reasons: the nodes "another node could
// take it" refers to.
func untried(w Want, feasible []Offer) []Offer {
	return slices.DeleteFunc(slices.Clone(feasible), func(n Offer) bool { return w.Avoid[n.ID] })
}

// candidate pairs one feasible node with one resolved model preference.
type candidate struct {
	node     Offer
	rank     int    // index into w.candidateModels() (0 = highest preference)
	reqModel string // requested model/alias, or "" for harness default
	concrete string // node-resolved concrete model selector
}

func expandCandidates(nodes []Offer, w Want) []candidate {
	ms := w.candidateModels()
	if len(ms) == 0 {
		ms = []string{""} // Resolve the harness default independently on each node.
	}
	out := make([]candidate, 0, len(nodes))
	for _, n := range nodes {
		for rank, m := range ms {
			if concrete, ok := resolveNodeModel(n, w.Harness, m); ok {
				out = append(out, candidate{node: n, rank: rank, reqModel: m, concrete: concrete})
			}
		}
	}
	return out
}

func uniqueCandidateNodes(cands []candidate) []Offer {
	seen := make(map[model.NodeID]bool, len(cands))
	var out []Offer
	for _, c := range cands {
		if !seen[c.node.ID] {
			seen[c.node.ID] = true
			out = append(out, c.node)
		}
	}
	return out
}

// compareCandidates defines the canonical deterministic tie-break ordering
// among fitting candidates: residency tier (ready with free slot >
// resident/loading/unprobed > sleeping), then candidate model preference order,
// then node priority, then predecessor data locality, then lower load, node ID,
// and concrete model. Shared by legacy bestCandidate and pickBestETAFit.
func compareCandidates(w Want, ld *load, a, b candidate) int {
	return cmp.Or(
		-cmp.Compare(a.node.residencyTierConcrete(w.Harness, a.concrete, ld), b.node.residencyTierConcrete(w.Harness, b.concrete, ld)),
		cmp.Compare(a.rank, b.rank),
		-cmp.Compare(a.node.Info.Priority, b.node.Info.Priority),
		-cmp.Compare(boolInt(a.node.ID == w.Near), boolInt(b.node.ID == w.Near)),
		cmp.Compare(ld.level(a.node), ld.level(b.node)),
		cmp.Compare(a.node.ID, b.node.ID),
		cmp.Compare(a.concrete, b.concrete),
	)
}

// Among candidates that fit, prefer model residency tier (ready with free slot >
// resident/loading/unprobed > sleeping), then candidate model order, then node
// priority, then predecessor data locality, then lower load and node ID.
func bestCandidate(w Want, fit []candidate, ld *load) candidate {
	return slices.MinFunc(fit, func(a, b candidate) int {
		return compareCandidates(w, ld, a, b)
	})
}

func (n Offer) resolvedModel(w Want) string {
	if m, ok := resolveNodeModel(n, w.Harness, w.Model); ok {
		return m
	}
	return w.Model
}

// inferenceFor returns the node's probed local Pi inference entry matching an
// explicit concrete selector ("provider/id"), if reported.
func (n Offer) inferenceFor(harness, concrete string) (api.InferenceModel, bool) {
	if harness != "pi" || len(n.Inference) == 0 {
		return api.InferenceModel{}, false
	}
	provider, id, ok := strings.Cut(concrete, "/")
	if !ok || provider == "" || id == "" || id == "*" {
		return api.InferenceModel{}, false
	}
	for _, m := range n.Inference {
		if m.Model == concrete {
			return m, true
		}
	}
	return api.InferenceModel{}, false
}

func (n Offer) concreteModelOffline(harness, concrete string) bool {
	m, ok := n.inferenceFor(harness, concrete)
	return ok && m.State == api.ModelOffline
}

// residencyTierConcrete grades local inference residency for Pi models:
//   - 3: ModelReady with a verified free slot (Queued == 0, Busy >= 0, below Slots)
//   - 2: ModelReady (unpolled Busy == -1, saturated, or unknown slots),
//     ModelLoading, ModelUnknown, or non-probed/cloud harnesses
//   - 1: ModelSleeping (listening, auto-wakes on request, avoid waking if a
//     resident/unprobed candidate is available)
func (n Offer) residencyTierConcrete(harness, concrete string, ld *load) int {
	m, ok := n.inferenceFor(harness, concrete)
	if !ok {
		return 2
	}
	switch m.State {
	case api.ModelReady:
		if m.Queued == 0 && m.Busy >= 0 && ld.models[nodeModel{n.ID, m.Model}] < m.Slots {
			return 3
		}
		return 2
	case api.ModelSleeping:
		return 1
	default:
		return 2
	}
}

func offlineModelReason(cand []Offer, w Want) string {
	if len(w.Models) > 0 {
		return fmt.Sprintf("models [%s] are offline on %s (start a local model or pick a ready model)", strings.Join(w.Models, ", "), nodeNames(cand))
	}
	label := w.Model
	if label == "" {
		label = "Pi default"
		if len(cand) == 1 {
			label = cand[0].resolvedModel(w)
		}
	} else if len(cand) == 1 {
		if resolved := cand[0].resolvedModel(w); resolved != "" && resolved != w.Model {
			label = fmt.Sprintf("%s (%s)", w.Model, resolved)
		}
	}
	return fmt.Sprintf("model %s is offline on %s (start the local model or pick a ready model)", label, nodeNames(cand))
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// load is what the attempts on each node reserve. A waiting attempt reserves
// memory only: no CPU, node slot, run slot, harness slot or model slot.
type load struct {
	cpu            map[model.NodeID]float64
	mem            map[model.NodeID]int
	tasks          map[model.NodeID]int
	waiting        map[model.NodeID]int
	runs           map[model.RunID]int
	harness        map[string]int
	nodeHarness    map[nodeHarnessKey]int
	models         map[nodeModel]int    // warm inference slot accounting (Pi + external busy)
	nodeModel      map[nodeModel]int    // Swarm executing attempts per exact selector (node.model.<sel>.max_concurrent)
	waitingModels  map[nodeModel]int    // waiting parents retaining anti-conflict GPU model affinity
	runNodeModel   map[runNodeModel]int // executing attempts per (run, node, concrete_model)
	exclusiveNodes map[model.NodeID]api.Lease
	extReserved    map[nodeModel]int
	runReserved    map[runNodeModel]int
	modelLeases    map[nodeModel][]api.Lease
}

type runNodeModel struct {
	run   model.RunID
	node  model.NodeID
	model string
}

// nodeHarnessKey counts the executing attempts of one harness on one node,
// for the node's own node.harness.<name>.max_concurrent.
type nodeHarnessKey struct {
	node    model.NodeID
	harness string
}

type nodeModel struct {
	node  model.NodeID
	model string
}

func newLoad(holds []Holding) *load {
	return newLoadWithLeases(holds, nil)
}

func newLoadWithLeases(holds []Holding, leases []api.Lease) *load {
	ld := &load{
		cpu: map[model.NodeID]float64{}, mem: map[model.NodeID]int{}, tasks: map[model.NodeID]int{},
		waiting: map[model.NodeID]int{}, runs: map[model.RunID]int{}, harness: map[string]int{},
		nodeHarness: map[nodeHarnessKey]int{}, models: map[nodeModel]int{}, nodeModel: map[nodeModel]int{},
		waitingModels: map[nodeModel]int{},
		runNodeModel:  map[runNodeModel]int{}, exclusiveNodes: map[model.NodeID]api.Lease{},
		extReserved: map[nodeModel]int{}, runReserved: map[runNodeModel]int{}, modelLeases: map[nodeModel][]api.Lease{},
	}
	for _, h := range holds {
		ld.add(h)
	}
	for _, l := range leases {
		if l.ExclusiveNode {
			ld.exclusiveNodes[l.Node] = l
			continue
		}
		if l.Model == "" || l.Slots <= 0 {
			continue
		}
		nm := nodeModel{l.Node, l.Model}
		ld.modelLeases[nm] = append(ld.modelLeases[nm], l)
		if l.Run == "" {
			ld.extReserved[nm] += l.Slots
		} else {
			ld.runReserved[runNodeModel{l.Run, l.Node, l.Model}] += l.Slots
		}
	}
	return ld
}

func (ld *load) add(h Holding) {
	ld.mem[h.Node] += h.Res.MemoryMiB
	if h.Waiting {
		ld.waiting[h.Node]++
		// Waiting parents release execution/same-model slots so their children
		// can run, but retain GPU affinity so a conflicting local model cannot
		// displace the model they will resume calling without readmission.
		if h.Harness == "pi" && h.Model != "" {
			ld.waitingModels[nodeModel{h.Node, h.Model}]++
		}
		return
	}
	ld.cpu[h.Node] += h.Res.CPU
	ld.tasks[h.Node]++
	ld.runs[h.Run]++
	if h.Harness == "pi" && h.Model != "" {
		ld.models[nodeModel{h.Node, h.Model}]++
	}
	if h.Harness != "" {
		ld.harness[h.Harness]++
		ld.nodeHarness[nodeHarnessKey{h.Node, h.Harness}]++
	}
	if h.Model != "" {
		ld.nodeModel[nodeModel{h.Node, h.Model}]++
		ld.runNodeModel[runNodeModel{h.Run, h.Node, h.Model}]++
	}
}

// committedModelSlots computes E + sum_r max(A_r, R_r) on (node, concrete).
func (ld *load) committedModelSlots(node model.NodeID, concrete string) int {
	nm := nodeModel{node, concrete}
	total := ld.extReserved[nm]
	runs := map[model.RunID]struct{}{}
	for k := range ld.runNodeModel {
		if k.node == node && k.model == concrete {
			runs[k.run] = struct{}{}
		}
	}
	for k := range ld.runReserved {
		if k.node == node && k.model == concrete {
			runs[k.run] = struct{}{}
		}
	}
	for r := range runs {
		k := runNodeModel{r, node, concrete}
		total += max(ld.runNodeModel[k], ld.runReserved[k])
	}
	return total
}

// projectedCommittedModelSlots computes E + sum_r max(A'_r, R_r) if addRun
// adds one executing attempt on (node, concrete).
func (ld *load) projectedCommittedModelSlots(node model.NodeID, concrete string, addRun model.RunID) int {
	nm := nodeModel{node, concrete}
	total := ld.extReserved[nm]
	runs := map[model.RunID]struct{}{addRun: {}}
	for k := range ld.runNodeModel {
		if k.node == node && k.model == concrete {
			runs[k.run] = struct{}{}
		}
	}
	for k := range ld.runReserved {
		if k.node == node && k.model == concrete {
			runs[k.run] = struct{}{}
		}
	}
	for r := range runs {
		k := runNodeModel{r, node, concrete}
		a := ld.runNodeModel[k]
		if r == addRun {
			a++
		}
		total += max(a, ld.runReserved[k])
	}
	return total
}

func (ld *load) capped(w Want, maxConcurrent map[string]int) string {
	if ld.runs[w.Run] >= w.MaxParallel {
		return fmt.Sprintf("run is at policy.max_parallel = %d", w.MaxParallel)
	}
	if limit := maxConcurrent[w.Harness]; w.Harness != "" && limit > 0 && ld.harness[w.Harness] >= limit {
		return fmt.Sprintf("%s is at max_concurrent = %d", w.Harness, limit)
	}
	return ""
}

// fitsConcrete reports whether the node has room now for concrete model. Memory
// is never overcommitted; CPU may be, up to the node's factor; max_tasks 0
// means no slot limit, and so does a harness or model max_concurrent of 0.
func (ld *load) fitsConcrete(n Offer, w Want, concrete string) bool {
	if _, locked := ld.exclusiveNodes[n.ID]; locked {
		return false
	}
	if assessGPUConflict(n, ld, concrete).blocked {
		return false
	}
	if !ld.fitsCapacity(n, w) {
		return false
	}
	if concrete != "" {
		limit := n.Info.ModelLimits[concrete]
		if limit == 0 && len(ld.modelLeases[nodeModel{n.ID, concrete}]) > 0 {
			limit = n.Info.MaxTasks
		}
		if limit > 0 {
			if len(ld.modelLeases[nodeModel{n.ID, concrete}]) > 0 {
				if ld.projectedCommittedModelSlots(n.ID, concrete, w.Run) > limit {
					return false
				}
			} else if ld.nodeModel[nodeModel{n.ID, concrete}] >= limit {
				return false
			}
		}
	}
	return true
}

func (ld *load) leaseBlockReason(cands []candidate, w Want) string {
	var parts []string
	seen := map[string]bool{}
	for _, c := range cands {
		if c.node.Updating {
			continue
		}
		if l, locked := ld.exclusiveNodes[c.node.ID]; locked {
			msg := fmt.Sprintf("node %s locked by lease %s", c.node.ID, l.ID)
			if l.Holder != "" {
				msg += fmt.Sprintf(" (%s)", l.Holder)
			}
			if !seen[msg] {
				seen[msg] = true
				parts = append(parts, msg)
			}
			continue
		}
		if !ld.fitsCapacity(c.node, w) || c.concrete == "" {
			continue
		}
		nm := nodeModel{c.node.ID, c.concrete}
		ls := ld.modelLeases[nm]
		if len(ls) == 0 {
			continue
		}
		limit := c.node.Info.ModelLimits[c.concrete]
		if limit == 0 {
			limit = c.node.Info.MaxTasks
		}
		if limit > 0 && ld.projectedCommittedModelSlots(c.node.ID, c.concrete, w.Run) > limit && ld.nodeModel[nm] < limit {
			l := ls[0]
			msg := fmt.Sprintf("model %s on %s reserved by lease %s", c.concrete, c.node.ID, l.ID)
			if l.Holder != "" {
				msg += fmt.Sprintf(" (%s)", l.Holder)
			}
			if !seen[msg] {
				seen[msg] = true
				parts = append(parts, msg)
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "waiting: " + strings.Join(parts, "; ")
}

func (ld *load) fitsCapacity(n Offer, w Want) bool {
	limit := n.Info.Harnesses[w.Harness].MaxConcurrent
	switch {
	case ld.mem[n.ID]+w.Res.MemoryMiB > n.Info.MemoryMiB:
		return false
	case ld.cpu[n.ID]+w.Res.CPU > cpuCap(n.Info):
		return false
	case n.Info.MaxTasks > 0 && ld.tasks[n.ID] >= n.Info.MaxTasks:
		return false
	case w.Harness != "" && limit > 0 && ld.nodeHarness[nodeHarnessKey{n.ID, w.Harness}] >= limit:
		return false
	}
	return true
}

func (ld *load) capacityReason(nodes []Offer, cands []candidate, w Want) string {
	base := "waiting for capacity on " + nodeNames(nodes)
	// Keep the explanation concise when multiple nodes are involved or a single
	// node hits a specific load ceiling.
	var details []string
	for _, n := range nodes {
		if n.Updating {
			continue
		}
		if d := ld.nodeBlockDetail(n, w); d != "" {
			if len(nodes) > 1 {
				details = append(details, fmt.Sprintf("%s: %s", n.ID, d))
			} else {
				details = append(details, d)
			}
		}
	}
	if len(details) == 0 {
		return base
	}
	return fmt.Sprintf("%s (%s)", base, strings.Join(details, "; "))
}

func (ld *load) nodeBlockDetail(n Offer, w Want) string {
	limit := n.Info.Harnesses[w.Harness].MaxConcurrent
	switch {
	case n.Info.MaxTasks > 0 && ld.tasks[n.ID] >= n.Info.MaxTasks:
		msg := fmt.Sprintf("max_tasks %d/%d", ld.tasks[n.ID], n.Info.MaxTasks)
		if breakdown := ld.nodeHarnessSummary(n.ID); breakdown != "" {
			msg += ": " + breakdown
		}
		return msg
	case w.Harness != "" && limit > 0 && ld.nodeHarness[nodeHarnessKey{n.ID, w.Harness}] >= limit:
		return fmt.Sprintf("%s max_concurrent %d/%d", w.Harness, ld.nodeHarness[nodeHarnessKey{n.ID, w.Harness}], limit)
	case ld.mem[n.ID]+w.Res.MemoryMiB > n.Info.MemoryMiB:
		return fmt.Sprintf("memory %d+%d/%d MiB", ld.mem[n.ID], w.Res.MemoryMiB, n.Info.MemoryMiB)
	case ld.cpu[n.ID]+w.Res.CPU > cpuCap(n.Info):
		return fmt.Sprintf("cpu %g+%g/%g", ld.cpu[n.ID], w.Res.CPU, cpuCap(n.Info))
	}
	return ""
}

func (ld *load) nodeHarnessSummary(id model.NodeID) string {
	var parts []string
	checks := ld.tasks[id]
	for key, count := range ld.nodeHarness {
		if key.node == id && count > 0 {
			parts = append(parts, fmt.Sprintf("%s×%d", key.harness, count))
			checks -= count
		}
	}
	// Preserve the existing descending name order, with checks last.
	slices.Sort(parts)
	slices.Reverse(parts)
	if checks > 0 {
		parts = append(parts, fmt.Sprintf("checks×%d", checks))
	}
	return strings.Join(parts, ", ")
}

func (ld *load) modelCapReason(cands []candidate, w Want) string {
	seen := map[model.NodeID]bool{}
	var blocked []Offer
	limit := 0
	label := w.Model
	for _, c := range cands {
		ml := c.node.Info.ModelLimits[c.concrete]
		if ml > 0 && ld.fitsCapacity(c.node, w) && ld.nodeModel[nodeModel{c.node.ID, c.concrete}] >= ml {
			if !seen[c.node.ID] {
				seen[c.node.ID] = true
				blocked = append(blocked, c.node)
			}
			if limit == 0 || ml < limit {
				limit = ml
			}
			if label == "" {
				label = cmp.Or(c.reqModel, c.concrete)
			}
		}
	}
	if len(blocked) == 0 {
		return ""
	}
	return fmt.Sprintf("waiting for model slot on %s (%s max_concurrent = %d)", nodeNames(blocked), label, limit)
}

// busy reports whether an executing attempt holds any of the nodes: when it
// finishes, room may appear.
func (ld *load) busy(nodes []Offer) bool {
	return slices.ContainsFunc(nodes, func(n Offer) bool { return ld.tasks[n.ID] > 0 })
}

// level is the node's fuller resource as a fraction of its capacity.
func (ld *load) level(n Offer) float64 {
	return max(ld.cpu[n.ID]/cpuCap(n.Info), float64(ld.mem[n.ID])/float64(max(n.Info.MemoryMiB, 1)))
}

func cpuCap(info api.NodeInfo) float64 {
	factor := info.CPUOvercommit
	if factor <= 0 {
		factor = 1
	}
	return info.CPU * factor
}

func nodeNames(nodes []Offer) string {
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = string(n.ID)
	}
	return strings.Join(names, ", ")
}
