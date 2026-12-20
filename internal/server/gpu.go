package server

import (
	"fmt"
	"maps"
	"slices"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// modelsConflictGPU reports whether two distinct concrete selectors on the same
// node share mutually exclusive GPU hardware according to info.ModelTopology.
//
// Rules match local-model/backend.py:
//   - Same model (m1 == m2) never conflicts with itself (bounded by ModelLimits).
//   - Models absent from ModelTopology (cloud models, checks, unconfigured nodes)
//     or marked Unconstrained never trigger GPU conflicts.
//   - Wildcard ("all" / missing gpu_slots in local-model) conflicts with every
//     other GPU-backed model on the node.
//   - Unknown local topology is treated conservatively and conflicts with other
//     GPU-backed models on the node.
//   - Explicit slot sets conflict iff their intersection is non-empty.
func modelsConflictGPU(info api.NodeInfo, m1, m2 string) bool {
	return api.ModelsConflictGPU(info.ModelTopology, m1, m2)
}

func sharedGPULabel(info api.NodeInfo, m1, m2 string) string {
	return api.SharedGPULabel(info.ModelTopology, m1, m2)
}

// gpuBlocker describes why concrete cannot currently share GPU hardware on n.
// canDrain is true ONLY when a Swarm-tracked executing attempt or active lease
// will eventually release the GPU on its own; external traffic, unknown
// occupancy, or waiting-only parent affinity set canDrain=false so starvation
// timers remain bounded by policy.pending_timeout_seconds.
type gpuBlocker struct {
	blocked  bool
	canDrain bool
	reason   string
}

func assessGPUConflict(n Offer, ld *load, concrete string) gpuBlocker {
	if concrete == "" || len(n.Info.ModelTopology) == 0 {
		return gpuBlocker{}
	}
	if t, ok := n.Info.ModelTopology[concrete]; !ok || t.Unconstrained {
		return gpuBlocker{}
	}
	// 1. Executing Swarm attempts on conflicting GPU models (can drain).
	var execModels []string
	for nm, count := range ld.nodeModel {
		if nm.node == n.ID && count > 0 && modelsConflictGPU(n.Info, concrete, nm.model) {
			execModels = append(execModels, nm.model)
		}
	}
	if len(execModels) > 0 {
		slices.Sort(execModels)
		m := execModels[0]
		return gpuBlocker{
			blocked:  true,
			canDrain: true,
			reason:   fmt.Sprintf("%s on %s held by %s (%d active)", sharedGPULabel(n.Info, concrete, m), n.ID, m, ld.nodeModel[nodeModel{n.ID, m}]),
		}
	}
	// 2. Active conflicting model leases (can drain on expiry/release).
	var leaseModels []string
	for nm, ls := range ld.modelLeases {
		if nm.node == n.ID && len(ls) > 0 && modelsConflictGPU(n.Info, concrete, nm.model) {
			leaseModels = append(leaseModels, nm.model)
		}
	}
	if len(leaseModels) > 0 {
		slices.Sort(leaseModels)
		m := leaseModels[0]
		l := ld.modelLeases[nodeModel{n.ID, m}][0]
		msg := fmt.Sprintf("%s on %s reserved by lease %s (%s)", sharedGPULabel(n.Info, concrete, m), n.ID, l.ID, m)
		if l.Holder != "" {
			msg += fmt.Sprintf(" [%s]", l.Holder)
		}
		return gpuBlocker{blocked: true, canDrain: true, reason: msg}
	}
	// 3. Waiting-only parent affinity on a conflicting model (waiting-only deadlock -> Starved=true).
	var waitModels []string
	for nm, count := range ld.waitingModels {
		if nm.node == n.ID && count > 0 && modelsConflictGPU(n.Info, concrete, nm.model) {
			waitModels = append(waitModels, nm.model)
		}
	}
	if len(waitModels) > 0 {
		slices.Sort(waitModels)
		m := waitModels[0]
		return gpuBlocker{
			blocked:  true,
			canDrain: false,
			reason:   fmt.Sprintf("%s on %s retained by waiting parent on %s (cannot switch conflicting model while parent waits)", sharedGPULabel(n.Info, concrete, m), n.ID, m),
		}
	}
	// 4. Live external inference occupancy or competing resident model on overlapping GPU.
	targetInf, hasTarget := n.inferenceFor("pi", concrete)
	var extBlockers []string
	for _, inf := range n.Inference {
		if !modelsConflictGPU(n.Info, concrete, inf.Model) {
			continue
		}
		switch inf.State {
		case api.ModelLoading:
			extBlockers = append(extBlockers, fmt.Sprintf("%s on %s loading %s", sharedGPULabel(n.Info, concrete, inf.Model), n.ID, inf.Model))
		case api.ModelReady:
			if inf.Busy > 0 || inf.Queued > 0 {
				extBlockers = append(extBlockers, fmt.Sprintf("%s on %s busy with external %s (busy=%d, queued=%d)",
					sharedGPULabel(n.Info, concrete, inf.Model), n.ID, inf.Model, inf.Busy, inf.Queued))
			} else if inf.Busy == -1 {
				extBlockers = append(extBlockers, fmt.Sprintf("%s on %s occupied by %s (occupancy unknown)",
					sharedGPULabel(n.Info, concrete, inf.Model), n.ID, inf.Model))
			} else if hasTarget && (targetInf.State == api.ModelSleeping || targetInf.State == api.ModelOffline) {
				extBlockers = append(extBlockers, fmt.Sprintf("%s on %s held by resident %s",
					sharedGPULabel(n.Info, concrete, inf.Model), n.ID, inf.Model))
			}
		}
	}
	if len(extBlockers) > 0 {
		slices.Sort(extBlockers)
		return gpuBlocker{blocked: true, canDrain: false, reason: extBlockers[0]}
	}
	return gpuBlocker{}
}

// nodeGPUParkedBlockers returns a deterministic, human-readable list of every
// material GPU blocker preventing concrete from running immediately on nodeID.
func nodeGPUParkedBlockers(info api.NodeInfo, inference []api.InferenceModel, holds []Holding, leases []api.Lease, nodeID model.NodeID, concrete string) []string {
	if concrete == "" || len(info.ModelTopology) == 0 {
		return nil
	}
	if t, ok := info.ModelTopology[concrete]; !ok || t.Unconstrained {
		return nil
	}
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
		}
	}
	activeByModel := map[string]int{}
	waitingByModel := map[string]int{}
	for _, h := range holds {
		if h.Node != nodeID || !modelsConflictGPU(info, concrete, h.Model) {
			continue
		}
		if h.Waiting {
			waitingByModel[h.Model]++
		} else {
			activeByModel[h.Model]++
		}
	}
	for _, m := range slices.Sorted(maps.Keys(activeByModel)) {
		add(fmt.Sprintf("%s active: %s (%d running)", sharedGPULabel(info, concrete, m), m, activeByModel[m]))
	}
	for _, m := range slices.Sorted(maps.Keys(waitingByModel)) {
		add(fmt.Sprintf("%s affinity: %s (%d waiting)", sharedGPULabel(info, concrete, m), m, waitingByModel[m]))
	}
	for _, l := range leases {
		if l.Node == nodeID && !l.ExclusiveNode && modelsConflictGPU(info, concrete, l.Model) {
			lbl := fmt.Sprintf("%s leased: %s (%s)", sharedGPULabel(info, concrete, l.Model), l.Model, l.ID)
			add(lbl)
		}
	}
	for _, inf := range inference {
		if !modelsConflictGPU(info, concrete, inf.Model) {
			continue
		}
		switch inf.State {
		case api.ModelLoading:
			add(fmt.Sprintf("%s loading: %s", sharedGPULabel(info, concrete, inf.Model), inf.Model))
		case api.ModelReady:
			if activeByModel[inf.Model] > 0 {
				continue // already reported with active count
			}
			switch {
			case inf.Busy > 0:
				add(fmt.Sprintf("%s busy: %s (external %d/%d)", sharedGPULabel(info, concrete, inf.Model), inf.Model, inf.Busy, inf.Slots))
			case inf.Busy == -1:
				add(fmt.Sprintf("%s ready: %s (occupancy unknown)", sharedGPULabel(info, concrete, inf.Model), inf.Model))
			default:
				add(fmt.Sprintf("%s idle: %s ready", sharedGPULabel(info, concrete, inf.Model), inf.Model))
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}
