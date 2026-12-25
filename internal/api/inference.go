package api

import (
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// TitleBudget bounds opportunistic inference. Late answers are discarded.
const TitleBudget = 750 * time.Millisecond

// TitleInterval limits offers for the same run across all viewers.
const TitleInterval = 30 * time.Second

// ResolveModel matches a selector against this node's aliases and inventory.
// An empty selector requires a concrete Pi default. A bare ID shared by
// multiple providers returns the matching names instead of guessing.
func (h HarnessStatus) ResolveModel(want string) (concrete string, ambiguous []string, ok bool) {
	if want == "" {
		want = h.DefaultModel
		provider, id, _ := strings.Cut(want, "/")
		if provider == "" || id == "" || strings.ContainsAny(want, "* \t\r\n") {
			return "", nil, false
		}
	} else if target, isAlias := h.Aliases[want]; isAlias {
		want = target
	}
	models := h.Models
	if len(models) == 0 {
		return want, nil, true
	}
	if p, _, hasSlash := strings.Cut(want, "/"); hasSlash {
		if slices.Contains(models, want) || slices.Contains(models, p+"/*") {
			return want, nil, true
		}
		return "", nil, false
	}
	if slices.Contains(models, want) {
		return want, nil, true
	}
	var matches []string
	for _, m := range models {
		if strings.HasSuffix(m, "/"+want) && !slices.Contains(matches, m) {
			matches = append(matches, m)
		}
	}
	slices.Sort(matches)
	if len(matches) == 1 {
		return matches[0], nil, true
	}
	if len(matches) > 1 {
		return "", matches, false
	}
	return "", nil, false
}

// InferenceModel describes one Pi selector at the last node poll. An
// inventory entry in HarnessStatus.Models alone does not imply residency.
// Slots measure inference requests, independently of node agent slots.
type InferenceModel struct {
	Model           string `json:"model"` // provider/model
	State           string `json:"state"`
	Slots           int    `json:"slots,omitempty"`
	Busy            int    `json:"busy"` // -1 if polling occupancy would disturb idle sleep
	Queued          int    `json:"queued,omitempty"`
	ContextWindow   int    `json:"context_window,omitempty"`   // verified per-request token context limit (0 = unknown)
	Summary         bool   `json:"summary,omitempty"`          // operator selected this model for display summaries
	SupportsHistory bool   `json:"supports_history,omitempty"` // worker understands indexed evidence
}

const (
	ModelReady    = "ready"
	ModelSleeping = "sleeping"
	ModelLoading  = "loading"
	ModelOffline  = "offline"
	ModelUnknown  = "unknown"
)

// Active-model locality tiers reported on NodeView.
const (
	LocalityLocal   = "local"
	LocalityCloud   = "cloud"
	LocalityUnknown = "unknown"
)

// ActiveModel summarizes active non-waiting attempts for one (harness, model)
// pair on a node, preserving explicit locality instead of assuming every model
// is local.
type ActiveModel struct {
	Harness  string `json:"harness,omitempty"`
	Model    string `json:"model"`
	Locality string `json:"locality,omitempty"` // local, cloud, or unknown
	Count    int    `json:"count"`
}

// ModelLocality classifies an active (harness, selector) pair using the node's
// probed local inference inventory first and provider prefixes second. Bare Pi
// selectors absent from inference stay LocalityUnknown rather than guessing.
func ModelLocality(harness, selector string, inference []InferenceModel) string {
	switch harness {
	case "claude", "codex", "agy":
		return LocalityCloud
	case "pi":
		if selector != "" {
			for _, inf := range inference {
				if inf.Model == selector {
					return LocalityLocal
				}
			}
			if provider, _, ok := strings.Cut(selector, "/"); ok {
				if provider == "local" || provider == "ollama" || strings.HasSuffix(provider, "-local") {
					return LocalityLocal
				}
				return LocalityCloud
			}
		}
		return LocalityUnknown
	default:
		return LocalityUnknown
	}
}

// ModelsConflictGPU reports whether two distinct concrete selectors on the same
// node share mutually exclusive GPU hardware according to topology.
//
// Matches local-model/backend.py lock rules:
//   - Same model never conflicts with itself.
//   - Absent topology (cloud models, checks, unconfigured nodes) or Unconstrained
//     never triggers GPU conflicts.
//   - Wildcard ("all" / missing gpu_slots) or Unknown local topology conflicts
//     with every other GPU-backed model on the node.
//   - Explicit slot sets conflict iff they share at least one slot.
func ModelsConflictGPU(topology map[string]ModelTopology, m1, m2 string) bool {
	if m1 == "" || m2 == "" || m1 == m2 || len(topology) == 0 {
		return false
	}
	t1, ok1 := topology[m1]
	t2, ok2 := topology[m2]
	if !ok1 || !ok2 {
		return false
	}
	if t1.Unconstrained || t2.Unconstrained {
		return false
	}
	if t1.Wildcard || t2.Wildcard || t1.Unknown || t2.Unknown {
		return true
	}
	for _, s := range t1.Slots {
		if slices.Contains(t2.Slots, s) {
			return true
		}
	}
	return false
}

// SharedGPULabel returns a compact human-readable label for the overlapping
// GPU slots between two conflicting models on one node.
func SharedGPULabel(topology map[string]ModelTopology, m1, m2 string) string {
	t1 := topology[m1]
	t2 := topology[m2]
	if t1.Unknown || t2.Unknown {
		return "GPU (unknown topology)"
	}
	if t1.Wildcard && t2.Wildcard {
		return "GPU (all)"
	}
	var shared []string
	switch {
	case t1.Wildcard:
		shared = slices.Clone(t2.Slots)
	case t2.Wildcard:
		shared = slices.Clone(t1.Slots)
	default:
		for _, s := range t1.Slots {
			if slices.Contains(t2.Slots, s) {
				shared = append(shared, s)
			}
		}
	}
	if len(shared) == 0 {
		return "GPU"
	}
	slices.Sort(shared)
	if len(shared) == 1 {
		return "GPU " + shared[0]
	}
	return "GPUs " + strings.Join(shared, ",")
}

// CanSummarize is a candidate filter. The node must verify availability
// again before generation, including occupancy when it can't be sampled.
func (m InferenceModel) CanSummarize() bool {
	return m.Summary && m.State == ModelReady && (m.Busy == 0 || m.Busy == -1) && m.Queued == 0 && m.Slots > 0
}

// TitleJob is ephemeral, bounded work. It never carries a prompt, logs,
// repository contents, credentials or a URL supplied by the caller.
type TitleJob struct {
	ID       string   `json:"id"`
	Model    string   `json:"model"`
	Titles   []string `json:"titles"`
	BudgetMS int64    `json:"budget_ms"` // remaining at dispatch, independent of clock skew
}

type TitleResult struct {
	ID   string `json:"id"`
	Text string `json:"text,omitempty"` // empty when skipped
}

// RunTitle is display-only, with provenance to distinguish it from facts.
type RunTitle struct {
	Text  string       `json:"text"`
	Model string       `json:"model"`
	Node  model.NodeID `json:"node"`
}

// PiUsesModel reports whether an active Pi task could use this resident
// selector. Bare model IDs and an unresolved default must reserve it too.
func PiUsesModel(selector, requested string) bool {
	return requested == "" || requested == selector ||
		!strings.Contains(requested, "/") && strings.HasSuffix(selector, "/"+requested)
}
