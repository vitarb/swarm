package api

import (
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// HistoryLimit bounds the shared, newest-first projection. The full event
// stream is still available through the events route.
const HistoryLimit = 128

// Milestone describes a change worth revisiting in a run. Seq and Time
// belong to its newest underlying event, including for generated insights.
// Only kind "insight" carries model provenance. It cannot drive run state.
// Current waits use kind "wait" and have no event timestamp or sequence.
type Milestone struct {
	Seq     uint64       `json:"seq,omitempty"`
	Time    time.Time    `json:"t,omitzero"`
	Kind    string       `json:"kind"`
	Text    string       `json:"text"`
	Sources []Evidence   `json:"sources,omitempty"`
	Model   string       `json:"model,omitempty"`
	Node    model.NodeID `json:"node,omitempty"`
}

// Evidence points at the original attempt even if an agent has retried.
// Check evidence uses the agent whose tree was checked. Result and Log
// are immutable artifact digests, never paths or model-supplied URLs.
type Evidence struct {
	Agent     string `json:"agent"`
	Attempt   string `json:"attempt,omitempty"`
	Check     string `json:"check,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Result    string `json:"result,omitempty"`
	Log       string `json:"log,omitempty"`
}

const (
	SummaryBudget       = 4 * time.Second
	SummaryInterval     = 20 * time.Second
	SummaryInputLimit   = 6
	SummaryExcerptLimit = 1200
	SummaryTextLimit    = 168
)

// SummaryJob is a bounded batch of evidence from a single run. The
// server keeps the mapping from source numbers to real evidence.
type SummaryJob struct {
	ID       string         `json:"id"`
	Model    string         `json:"model"`
	BudgetMS int64          `json:"budget_ms"`
	Previous string         `json:"previous,omitempty"`
	Inputs   []SummaryInput `json:"inputs"`
}

type SummaryInput struct {
	Agent   string `json:"agent"`
	Title   string `json:"title,omitempty"`
	Event   string `json:"event"`
	Excerpt string `json:"excerpt,omitempty"`
}

type SummaryResult struct {
	Abstained bool   `json:"abstained,omitempty"` // worker completed inference without a publishable finding
	ID        string `json:"id"`
	Text      string `json:"text,omitempty"`
	Sources   []int  `json:"sources,omitempty"` // one-based input indices
}
