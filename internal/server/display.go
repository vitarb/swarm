package server

import (
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Each node has one ephemeral display job, either a title or an
// observation. There is no work queue, reservation or durable attempt.
type displayOffer struct {
	run        model.RunID
	until      time.Time
	title      *api.TitleJob
	summary    *summaryOffer
	acked      bool
	deliveries int
}

func (d *displayOffer) id() string {
	if d == nil {
		return ""
	}
	if d.title != nil {
		return d.title.ID
	}
	if d.summary != nil {
		return d.summary.request.ID
	}
	return ""
}

func (e *Engine) idleModel(now time.Time, history bool) (*conn, api.InferenceModel) {
	// Never compete for a full node. Prefer a confirmed idle model to a
	// machine that can only check its slots at the point of dispatch.
	held := e.cluster(now).Holdings
	ld := newLoad(held)
	var chosen *conn
	var best api.InferenceModel
	for _, n := range sortedNodes(e.nodes) {
		c := e.conns[n.ID]
		if !n.Reported || !n.Live(now, e.cfg.Lease) || n.Draining || n.Updating || len(n.Info.Problems) > 0 ||
			n.Info.MaxTasks > 0 && ld.tasks[n.ID] >= n.Info.MaxTasks ||
			c == nil || c.display != nil && now.Before(c.display.until) {
			continue
		}
		pi := n.Info.Harnesses["pi"]
		if !pi.Ready {
			continue
		}
		for _, m := range n.Inference {
			if !slices.Contains(pi.Models, m.Model) || !m.CanSummarize() || history && !m.SupportsHistory {
				continue
			}
			if piReserved(held, n.ID, m.Model) {
				continue
			}
			if chosen == nil || best.Busy < m.Busy {
				chosen, best = c, m
			}
		}
	}
	return chosen, best
}

// An agent can be between model calls without being idle. Its worker
// also enforces this reservation at dispatch and when a wait ends.
func piReserved(held []Holding, node model.NodeID, selector string) bool {
	return slices.ContainsFunc(held, func(h Holding) bool {
		return !h.Waiting && h.Node == node && h.Harness == "pi" && api.PiUsesModel(selector, h.Model)
	})
}

// Real work always wins. Check occupancy up to first dispatch only:
// an in-flight observation can itself make an otherwise idle model busy.
func (e *Engine) offerDisplay(n *NodeState, resp *api.PollResponse) {
	c := e.conns[n.ID]
	job := c.display
	if job == nil {
		return
	}
	now := e.now()
	if !empty(*resp) || job.until.Sub(now) < time.Millisecond {
		c.display = nil
		return
	}
	var selector string
	if job.title != nil {
		selector = job.title.Model
	} else {
		selector = job.summary.request.Model
	}
	if piReserved(e.cluster(now).Holdings, n.ID, selector) {
		c.display = nil
		return
	}
	if job.deliveries == 0 && !slices.ContainsFunc(n.Inference, func(m api.InferenceModel) bool {
		return m.Model == selector && m.CanSummarize() && (job.summary == nil || m.SupportsHistory)
	}) {
		c.display = nil
		return
	}
	if job.title != nil {
		resp.Title = job.title
	} else {
		resp.Summary = &job.summary.request
	}
}

// Keep the countdown out of Poll's duplicate comparison. Each HTTP response
// owns its budget even while the previous response is still being encoded.
func (d *displayOffer) dispatch(resp *api.PollResponse, now time.Time) bool {
	ms := d.until.Sub(now).Milliseconds()
	if ms <= 0 {
		return false
	}
	if d.title != nil {
		title := *d.title
		title.BudgetMS = ms
		resp.Title = &title
	} else {
		summary := d.summary.request
		summary.BudgetMS = ms
		resp.Summary = &summary
	}
	d.deliveries++
	return true
}
