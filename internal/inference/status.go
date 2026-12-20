package inference

import (
	"context"
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/vitarb/swarm/internal/api"
)

// Basalt's /health, /props and model list can all say "loaded" while
// the weights are asleep. /v1/status reports both state and scheduler.
func (e endpoint) basalt(ctx context.Context, m *api.InferenceModel, generate bool) {
	var s struct {
		Service, Model          string
		Loaded, Loading, Asleep *bool
		External                *bool `json:"external_sleep"`
		Swap, Load              json.RawMessage
		Started                 int64
		VRAM                    struct{ Pending *json.RawMessage }
		Models                  []struct {
			ID     string
			Owner  string `json:"owned_by"`
			Asleep *bool
			Status struct{ Value string }
		}
		Concurrency struct {
			Serving                    int
			Running, Queued, Preempted *int
		}
		Activity struct {
			Requests *int
			InFlight *int  `json:"in_flight"`
			Last     int64 `json:"last_request_at"`
		}
		Context struct {
			MaxPositions int `json:"max_positions"`
		}
	}
	if state := request(ctx, e.origin+"/v1/status", nil, &s); state != "" {
		m.State = state
		return
	}
	if s.Service != "basalt" || s.Model != e.alias || len(s.Models) != 1 {
		return
	}
	if s.Context.MaxPositions > 0 {
		m.ContextWindow = s.Context.MaxPositions
	}
	row := s.Models[0]
	if row.ID != e.alias || row.Owner != "basalt" || s.Loading == nil || s.Loaded == nil {
		return
	}
	if *s.Loading || row.Status.Value == "loading" {
		m.State = api.ModelLoading
		return
	}
	if s.Asleep == nil || row.Asleep == nil || s.External == nil {
		return
	}
	if *s.Asleep || *row.Asleep || *s.External {
		m.State = api.ModelSleeping
		return
	}
	if !*s.Loaded && row.Status.Value == "unloaded" {
		m.State = api.ModelOffline
		return
	}
	if !*s.Loaded || row.Status.Value != "loaded" || !isNullOrEmpty(s.Load) || !isNullOrEmpty(s.Swap) || s.VRAM.Pending != nil {
		return
	}
	if generate && e.idleSeconds > 0 {
		// Avoid the idle transition even if the status snapshot is a
		// little behind. An ordinary generation could wake this engine.
		last := s.Activity.Last
		if last == 0 && s.Activity.Requests != nil && *s.Activity.Requests == 0 {
			last = s.Started // Basalt uses service start until the first request.
		}
		age := time.Now().Unix() - last
		if last <= 0 || age < 0 || age+15 >= e.idleSeconds {
			return
		}
	}
	c := s.Concurrency
	if c.Serving <= 0 || c.Running == nil || c.Preempted == nil || c.Queued == nil || s.Activity.InFlight == nil ||
		*c.Running < 0 || *c.Preempted < 0 || *c.Queued < 0 || *s.Activity.InFlight < 0 || *c.Running > c.Serving-*c.Preempted {
		return
	}
	m.State, m.Slots = api.ModelReady, c.Serving
	m.Busy, m.Queued = *c.Running+*c.Preempted, *c.Queued
	// A request can be in flight before the scheduler counts it.
	// Do not invent a queue depth or advertise known idle slots.
	if *s.Activity.InFlight-m.Busy > m.Queued {
		m.Busy = -1
	}
}

func (e endpoint) llama(ctx context.Context, m *api.InferenceModel, generate bool) {
	var p struct {
		Alias      string          `json:"model_alias"`
		Path       string          `json:"model_path"`
		Slots      int             `json:"total_slots"`
		Sleeping   *bool           `json:"is_sleeping"`
		HasSlots   bool            `json:"endpoint_slots"`
		Autoload   json.RawMessage `json:"models_autoload"`
		DefaultGen struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		Role   string
		Basalt json.RawMessage
	}
	if state := request(ctx, e.origin+"/props", nil, &p); state != "" {
		m.State = state
		return
	}
	if p.Role != "" || p.Autoload != nil || p.Basalt != nil || p.Sleeping == nil ||
		p.Alias != e.alias || e.file == "" || filepath.Base(p.Path) != filepath.Base(e.file) {
		return
	}
	if p.DefaultGen.NCtx > 0 {
		m.ContextWindow = p.DefaultGen.NCtx
	}
	if *p.Sleeping {
		m.State = api.ModelSleeping
		return
	}
	if p.Slots <= 0 || !p.HasSlots {
		return
	}
	// llama.cpp treats /slots as a task. Background polling would keep
	// an idle server awake, so defer it to a generation request.
	if !generate && e.idleSeconds > 0 {
		m.State, m.Slots, m.Busy = api.ModelReady, p.Slots, -1
		return
	}
	var slots []struct {
		ID         *int
		Processing *bool `json:"is_processing"`
	}
	if request(ctx, e.origin+"/slots?autoload=false", nil, &slots) != "" || len(slots) != p.Slots {
		return
	}
	seen := make([]bool, len(slots))
	busy := 0
	for _, slot := range slots {
		if slot.ID == nil || *slot.ID < 0 || *slot.ID >= len(slots) || seen[*slot.ID] || slot.Processing == nil {
			return
		}
		seen[*slot.ID] = true
		if *slot.Processing {
			busy++
		}
	}
	m.State, m.Slots, m.Busy = api.ModelReady, p.Slots, busy
}

func isNullOrEmpty(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}
