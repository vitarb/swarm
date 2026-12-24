package ui

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// A watch has at most one in-flight upstream request. Its only retained
// frame is the latest complete page, shared by web and terminal viewers.
// There is no background poll when the last viewer leaves.
const frameInterval = time.Second / 4

type watch struct {
	current *frame
	busy    chan struct{}
	refresh time.Time
}

type frame struct {
	version    uint64
	raw        []byte
	once       sync.Once
	compressed []byte
}

func (h *handler) nextFrame(ctx context.Context, id model.RunID, after uint64, wait time.Duration) (*frame, error) {
	deadline := time.Now().Add(wait)
	for {
		h.mu.Lock()
		slot := h.watches[id]
		if slot == nil {
			slot = &watch{}
			h.watches[id] = slot
		}
		prev := slot.current
		delay := time.Until(slot.refresh)
		left := time.Until(deadline)
		if prev != nil && (slot.busy != nil || delay > 0) && (prev.version != after || left <= 0) {
			h.mu.Unlock()
			return prev, nil
		}
		if done := slot.busy; done != nil {
			h.mu.Unlock()
			// A new viewer may join a long poll with a shorter deadline.
			var timeout <-chan time.Time
			if prev != nil {
				timeout = time.After(left)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-done:
			case <-timeout:
				return prev, nil
			}
			continue
		}
		slot.busy = make(chan struct{})
		h.mu.Unlock()
		if delay > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(min(delay, left)):
			}
		}
		// On a cold cache, first learn the current version. A restarted server
		// may have a lower version than the caller remembers.
		poll := time.Duration(0)
		if prev != nil && prev.version == after {
			poll = max(0, time.Until(deadline))
		}
		v, err := h.c.Run(ctx, id, after, poll)
		started := time.Now()
		var next *frame
		if err == nil {
			p := MonitorPage(v, h.o.Now())
			var data []byte
			data, err = json.Marshal(&p)
			if err == nil {
				next = &frame{version: p.Version, raw: data}
			}
		}
		h.mu.Lock()
		close(slot.busy)
		slot.busy = nil
		if err == nil {
			slot.current = next
			slot.refresh = started.Add(frameInterval)
		} else {
			delete(h.watches, id)
		}
		h.mu.Unlock()
		if err != nil {
			return nil, err
		}
		time.AfterFunc(2*time.Second, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.watches[id] == slot && slot.refresh == started.Add(frameInterval) && slot.busy == nil {
				delete(h.watches, id)
			}
		})
		if prev == nil && next.version == after && time.Now().Before(deadline) {
			continue
		}
		return next, nil
	}
}

// MonitorPage builds the shared wire representation for both monitors.
func MonitorPage(v *api.RunView, now time.Time) Page {
	p := Project(v, now)
	seen := make(map[model.NodeID]bool)
	for _, tid := range v.Run.Order {
		for _, a := range v.Run.Tasks[tid].Attempts {
			if a.Node != "" && !seen[a.Node] {
				seen[a.Node] = true
				p.PlacementNodes = append(p.PlacementNodes, a.Node)
			}
		}
	}
	// Keep timing and digest references for inspection. Logs, check
	// output, published file contents and patch bodies load on demand.
	for i := range p.Agents {
		r := &p.Agents[i]
		r.PlacementReason = ""
		r.Models = nil
		if r.Patch != nil {
			r.Patch.Paths = nil
		}
	}
	return p
}

func (f *frame) write(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Accept-Encoding")
	if len(f.raw) > 4096 {
		for _, enc := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
			if strings.EqualFold(strings.TrimSpace(enc), "gzip") {
				f.once.Do(func() {
					var buf bytes.Buffer
					z, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
					z.Write(f.raw)
					z.Close()
					f.compressed = buf.Bytes()
				})
				w.Header().Set("Content-Encoding", "gzip")
				w.Write(f.compressed)
				return
			}
		}
	}
	w.Write(f.raw)
}
