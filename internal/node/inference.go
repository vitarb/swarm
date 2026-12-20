package node

import (
	"context"
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/inference"
)

// Keep probes off the control path. A change in residency can affect the
// next placement, so report it even while the normal long poll is idle.
func (n *Node) probeModels(ctx context.Context) {
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		models := inference.Probe(probe, n.o.Getenv, n.o.Config.SummaryModel)
		cancel()
		for i := range models {
			models[i].SupportsHistory = models[i].Summary
		}
		n.mu.Lock()
		changed := !slices.Equal(n.models, models)
		n.models = models
		n.mu.Unlock()
		if changed {
			n.kick()
		}
		interval := 3 * time.Second
		if len(models) == 0 {
			interval = reprobe
		}
		sleep(ctx, interval)
	}
}

// Titles and history share one opportunistic slot. The result stays on
// the normal report path until the server stops repeating that offer.
type inferenceSlot struct {
	id      string
	history bool
	cancel  context.CancelFunc
	title   *api.TitleResult
	summary *api.SummaryResult
}

// usesSummaryModelLocked reports whether a uses or GPU-conflicts with the
// node's opportunistic summary model. Caller holds a.n.mu.
func (a *attempt) usesSummaryModelLocked() bool {
	selector := a.n.o.Config.SummaryModel
	if selector == "" || a.asg.Task.Harness != "pi" {
		return false
	}
	if api.PiUsesModel(selector, a.asg.Task.Model) {
		return true
	}
	return api.ModelsConflictGPU(a.n.topology, selector, a.asg.Task.Model)
}

func (n *Node) offerInference(resp *api.PollResponse) {
	selector := n.o.Config.SummaryModel
	var id string
	var ms int64
	title, summary := resp.Title, resp.Summary
	switch {
	case title != nil && summary == nil && title.Model == selector && len(title.Titles) > 0:
		id = title.ID
		ms = min(title.BudgetMS, api.TitleBudget.Milliseconds())
	case summary != nil && title == nil && summary.Model == selector && len(summary.Inputs) > 0:
		id = summary.ID
		ms = min(summary.BudgetMS, api.SummaryBudget.Milliseconds())
	}
	// Reject mixed or malformed offers even if they reuse the current ID.
	valid := id != "" && ms > 0 && selector != "" &&
		!resp.Drain && len(resp.Assignments)+len(resp.Stop)+len(resp.Unknown)+len(resp.Deliveries) == 0
	n.mu.Lock()
	defer n.mu.Unlock()
	if old := n.inference; old != nil {
		if valid && old.id == id && old.history == (summary != nil) {
			return
		}
		old.cancel()
		n.inference = nil
	}
	if !valid {
		return
	}
	// Leave a small return-trip margin so completions finishing near the
	// deadline still reach the server before its budget expires.
	localMS := ms
	if margin := min(int64(250), ms/6); ms-margin >= 100 {
		localMS = ms - margin
	}
	ctx, cancel := context.WithTimeout(n.ctx, time.Duration(localMS)*time.Millisecond)
	slot := &inferenceSlot{id: id, history: summary != nil, cancel: cancel}
	n.inference = slot
	// A parent may have resumed since our last report. Install the slot
	// first so setWaiting can cancel it even after this local recheck.
	var peers []*attempt
	for _, a := range n.attempts {
		if a.usesSummaryModelLocked() {
			peers = append(peers, a)
		}
	}
	n.goDo(func() {
		defer cancel()
		for _, a := range peers {
			a.mu.Lock()
			waiting := a.waiting > 0
			a.mu.Unlock()
			if !waiting {
				cancel()
				break
			}
		}
		var text string
		var result api.SummaryResult
		if ctx.Err() == nil {
			if summary != nil {
				result = inference.Summary(ctx, n.o.Getenv, selector, *summary)
			} else {
				text = inference.Title(ctx, n.o.Getenv, selector, *title)
			}
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		// A canceled request can finish after another offer has taken over.
		if n.inference != slot || n.ctx.Err() != nil {
			return
		}
		// Report contention as a skip, even if a reply raced cancellation.
		if ctx.Err() != nil {
			text, result = "", api.SummaryResult{ID: id}
		}
		if slot.history {
			slot.summary = &result
		} else {
			slot.title = &api.TitleResult{ID: id, Text: text}
		}
		n.kick()
	})
}
