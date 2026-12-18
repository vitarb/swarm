package api

import (
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// TitleBudget bounds opportunistic inference. Late answers are discarded.
const TitleBudget = 750 * time.Millisecond

// TitleInterval limits offers for the same run across all viewers.
const TitleInterval = 30 * time.Second

// InferenceModel describes one Pi selector at the last node poll. An
// inventory entry in HarnessStatus.Models alone does not imply residency.
// Slots measure inference requests, independently of node agent slots.
type InferenceModel struct {
	Model           string `json:"model"` // provider/model
	State           string `json:"state"`
	Slots           int    `json:"slots,omitempty"`
	Busy            int    `json:"busy"` // -1 if polling occupancy would disturb idle sleep
	Queued          int    `json:"queued,omitempty"`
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
