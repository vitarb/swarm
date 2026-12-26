package ui

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	current  *frame
	refresh  time.Time
	gen      uint64
	inflight *pollFlight
}

type pollFlight struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	canceled bool
	result   *frame
	err      error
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
		if prev != nil && (slot.inflight != nil || delay > 0) && (prev.version != after || left <= 0) {
			h.mu.Unlock()
			return prev, nil
		}
		f := slot.inflight
		if f != nil {
			f.waiters++
		} else {
			flightCtx, cancel := context.WithCancel(context.Background())
			f = &pollFlight{done: make(chan struct{}), cancel: cancel, waiters: 1}
			slot.inflight = f
			slot.gen++
			h.startFlight(flightCtx, cancel, id, slot, f, prev, after, delay, deadline)
		}
		h.mu.Unlock()

		var timer *time.Timer
		var timeout <-chan time.Time
		if prev != nil {
			timer = time.NewTimer(max(0, left))
			timeout = timer.C
		}
		var timedOut, ctxCanceled bool
		select {
		case <-ctx.Done():
			ctxCanceled = true
		case <-f.done:
		case <-timeout:
			timedOut = true
		}
		if timer != nil {
			timer.Stop()
		}

		h.mu.Lock()
		f.waiters--
		if f.waiters == 0 && !f.canceled {
			// If we left early (context cancel or shorter deadline) and no
			// other viewers remain, detach and cancel the upstream poll.
			select {
			case <-f.done:
			default:
				f.canceled = true
				if slot.inflight == f {
					slot.inflight = nil
				}
				slot.gen++
				f.cancel()
				h.scheduleEvictLocked(id, slot, slot.gen)
			}
		}
		res, ferr := f.result, f.err
		h.mu.Unlock()

		if ctxCanceled {
			return nil, ctx.Err()
		}
		if timedOut {
			return prev, nil
		}
		if ferr != nil {
			return nil, ferr
		}
		if prev == nil && res != nil && res.version == after && time.Now().Before(deadline) {
			continue
		}
		return res, nil
	}
}

func (h *handler) startFlight(flightCtx context.Context, cancel context.CancelFunc, id model.RunID, slot *watch, f *pollFlight, prev *frame, after uint64, delay time.Duration, deadline time.Time) {
	go func() {
		var next *frame
		var err error
		var started time.Time
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("ui watch panic: %v", r)
			}
			cancel()
			h.mu.Lock()
			f.result = next
			f.err = err
			if slot.inflight == f {
				slot.inflight = nil
			}
			slot.gen++
			if err == nil && next != nil {
				slot.current = next
				slot.refresh = started.Add(frameInterval)
				h.scheduleEvictLocked(id, slot, slot.gen)
			} else if err != nil && !errors.Is(err, context.Canceled) {
				if h.watches[id] == slot && slot.inflight == nil {
					delete(h.watches, id)
				}
			} else if slot.current != nil {
				h.scheduleEvictLocked(id, slot, slot.gen)
			} else if h.watches[id] == slot && slot.inflight == nil {
				delete(h.watches, id)
			}
			close(f.done)
			h.mu.Unlock()
		}()

		if delay > 0 {
			left := time.Until(deadline)
			if d := min(delay, left); d > 0 {
				t := time.NewTimer(d)
				select {
				case <-flightCtx.Done():
					t.Stop()
					err = flightCtx.Err()
					return
				case <-t.C:
				}
			}
		}
		// On a cold cache, first learn the current version. A restarted server
		// may have a lower version than the caller remembers.
		poll := time.Duration(0)
		if prev != nil && prev.version == after {
			poll = max(0, time.Until(deadline))
		}
		v, runErr := h.c.Run(flightCtx, id, after, poll)
		started = time.Now()
		if runErr != nil {
			err = runErr
			return
		}
		p := MonitorPage(v, h.o.Now())
		data, mErr := json.Marshal(&p)
		if mErr != nil {
			err = mErr
			return
		}
		next = &frame{version: p.Version, raw: data}
	}()
}

func (h *handler) scheduleEvictLocked(id model.RunID, slot *watch, gen uint64) {
	time.AfterFunc(2*time.Second, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.watches[id] == slot && slot.gen == gen && slot.inflight == nil {
			delete(h.watches, id)
		}
	})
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
