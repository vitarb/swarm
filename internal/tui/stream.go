package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

// AgentStream holds the incrementally tailed live stream data for one agent.
type AgentStream struct {
	Events      []api.LogEvent
	Stderr      []string // bounded stderr tail, fetched on settled non-done attempts
	ToolCalls   int
	LatestFile  string
	LatestCode  []string
	Offset      int64
	AttemptID   string
	drained     bool
	stderrReads int
	stderrErr   string
	errText     string
}

// Retries keep the agent ID but replace the attempt and its log.
func (s Snapshot) stream(r ui.Row) *AgentStream {
	st := s.Streams[r.ID]
	if st != nil && r.Attempt != "" && st.AttemptID != "" && st.AttemptID != r.Attempt {
		return nil
	}
	return st
}

// Keep the reads independent so a slow log cannot stall the other previews.
// Each attempt has at most one queued or active read, including on busy runs
// where the watch wakes more often than the poll interval.
func (r *runner) tailLogs(ctx context.Context, updates chan<- struct{}) {
	t := time.NewTicker(r.cfg.Interval)
	defer t.Stop()
	type read struct {
		attempt string
		cancel  context.CancelFunc
		settled bool
	}
	var pending []ui.Row
	var gen uint64
	const maxReads = 4
	done := make(chan *read, maxReads)
	reading := make(map[string]*read)
	active := 0
poll:
	for ctx.Err() == nil {
		for len(pending) > 0 && active < maxReads {
			ag := pending[0]
			pending = pending[1:]
			readCtx, cancel := context.WithCancel(ctx)
			req := &read{attempt: ag.Attempt, cancel: cancel}
			reading[ag.Attempt] = req
			active++
			go func(gen uint64) {
				r.tailAgent(readCtx, ag, gen, updates)
				cancel()
				done <- req
			}(gen)
		}
		initialOnly := false
		select {
		case <-ctx.Done():
			break poll
		case d := <-done:
			active--
			if reading[d.attempt] == d {
				delete(reading, d.attempt)
				if d.settled {
					notify(r.logsWake)
				}
			}
			continue
		case <-t.C:
		case <-r.logsWake:
			initialOnly = true
		}
		targets, current := r.tailTargets()
		for id, req := range reading {
			if gen != current || !slices.ContainsFunc(targets, func(t tailTarget) bool { return t.Attempt == id }) {
				req.cancel()
				delete(reading, id)
			}
		}
		var next []ui.Row
		for _, target := range targets {
			if req := reading[target.Attempt]; req != nil {
				req.settled = target.Settled
				continue
			}
			// A redraw should neither restart every stream nor discard
			// a periodic read that was still waiting for a free worker.
			if !initialOnly || target.initial || (gen == current && slices.ContainsFunc(pending, func(a ui.Row) bool { return a.Attempt == target.Attempt })) {
				next = append(next, target.Row)
			}
		}
		gen, pending = current, next
	}
	for range active {
		<-done
	}
}

func (r *runner) resize(w, h int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.width != w || r.height != h {
		r.width, r.height = w, h
		notify(r.logsWake)
	}
}

type tailTarget struct {
	ui.Row
	initial bool
}

// Use the same viewport that drives rendering. Only mounted tiles or an
// inspected worker can own a log request, regardless of swarm size.
func (r *runner) tailTargets() ([]tailTarget, uint64) {
	r.mu.Lock()
	s := r.monitorSnapshotLocked()
	s.Streams = maps.Clone(r.streams)
	w, h, gen := r.width, r.height, r.runGen
	r.mu.Unlock()
	if s.Page == nil || s.Picking || s.Help || s.ShowFault {
		return nil, gen
	}
	s.prepareBrowser(r.cfg.Options)
	l := s.layout(r.cfg.Options, w, h)
	var visible []int
	switch {
	case s.Fleet:
		s.Nodes = s.visibleNodes()
		if len(s.Nodes) > 0 && !s.NodesStale {
			_, _, _, group := s.fleetSize(w, l.body)
			visible = group.tiles[:min(maxVisibleTiles, len(group.tiles))]
		}
	case s.history.open:
		if s.history.evidence {
			_, src := s.history.current()
			if i, ok := s.index.byID[src.Agent]; ok {
				visible = []int{i}
			}
		}
	case len(l.page.tiles) > 0:
		visible = l.page.visible()
	case l.index >= 0:
		visible = []int{l.index}
	}
	var out []tailTarget
	for _, i := range visible {
		ag := s.Page.Agents[i]
		if ag.Attempt == "" {
			continue
		}
		initial := true
		if st := s.Streams[ag.ID]; st != nil && st.AttemptID == ag.Attempt {
			initial = ag.Settled && !st.drained && st.errText == ""
			needStderr := ag.Settled && isFailedState(ag.State) && st.needsStderr()
			if st.drained && !needStderr {
				continue
			}
		}
		out = append(out, tailTarget{ag, initial})
		if i == l.index {
			out[0], out[len(out)-1] = out[len(out)-1], out[0]
		}
	}
	return out, gen
}

// tailAgent parses off the UI lock, then publishes one immutable update.
func (r *runner) tailAgent(ctx context.Context, ag ui.Row, gen uint64, updates chan<- struct{}) {
	r.mu.Lock()
	if r.runGen != gen {
		r.mu.Unlock()
		return
	}
	old := r.streams[ag.ID]
	r.mu.Unlock()

	st := readAttemptLogs(ctx, r.cfg.API, ag.Attempt, old, ag.Settled, isFailedState(ag.State))
	if old != nil && old.AttemptID == st.AttemptID && old.Offset == st.Offset &&
		old.errText == st.errText && old.drained == st.drained && old.stderrReads == st.stderrReads {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runGen != gen || ctx.Err() != nil || r.page == nil {
		return
	}
	// A retry may already be streaming under the same agent ID.
	for _, row := range r.page.Agents {
		if row.ID == ag.ID && row.Attempt == ag.Attempt {
			r.streams[ag.ID] = st
			r.recentStreams = slices.DeleteFunc(r.recentStreams, func(id string) bool { return id == ag.ID })
			r.recentStreams = append(r.recentStreams, ag.ID)
			if len(r.recentStreams) > 2*maxVisibleTiles {
				delete(r.streams, r.recentStreams[0])
				r.recentStreams = r.recentStreams[1:]
			}
			notify(updates)
			return
		}
	}
}

// Live and archived attempts can lose either response independently.
// Reuse successful reads without mutating the previous snapshot.
func readAttemptLogs(ctx context.Context, c *api.Client, id string, old *AgentStream, settled, failed bool) *AgentStream {
	st := AgentStream{AttemptID: id}
	if old != nil && old.AttemptID == id {
		st = *old
		st.Events = slices.Clip(st.Events)
	}
	if !st.drained {
		st.poll(ctx, c, settled)
	}
	if settled && failed && st.needsStderr() {
		st.fetchStderr(ctx, c)
	}
	return &st
}

// The stream is append-only JSONL. A window holds many normalized events,
// including code previews, without buffering an entire long session.
const logWindowSize = 256 << 10

var errWindowFull = errors.New("stream window full")

type logWindow struct {
	data  []byte
	limit int
}

func (b *logWindow) Write(p []byte) (int, error) {
	n := min(len(p), b.limit-len(b.data))
	b.data = append(b.data, p[:n]...)
	if n < len(p) {
		return n, errWindowFull
	}
	return n, nil
}

func (st *AgentStream) poll(ctx context.Context, c *api.Client, settled bool) {
	ctx, cancel := context.WithTimeout(ctx, logTailDuration)
	defer cancel()
	window := logWindow{limit: logWindowSize}
	start := st.Offset
	id := model.AttemptID(st.AttemptID)
	n, size, err := c.GetLog(ctx, id, api.LogStream, start, 0, &window)
	if err == errWindowFull && size-start > logWindowSize {
		// GetLog exposes the size even when we stop the transfer early.
		// Seek near EOF and discard the first (possibly partial) line.
		start = size - logWindowSize
		window.data = window.data[:0]
		n, size, err = c.GetLog(ctx, id, api.LogStream, start, 0, &window)
	}
	st.errText = ""
	if err != nil && err != errWindowFull {
		st.errText = err.Error()
	}
	st.drained = err == nil && settled && start+n >= size
	data := window.data
	if !st.drained {
		// Retry incomplete lines on a live log or an interrupted transfer.
		data = data[:bytes.LastIndexByte(data, '\n')+1]
	}
	if len(data) == 0 {
		return
	}
	end := start + int64(len(data))
	if start > st.Offset {
		_, data, _ = bytes.Cut(data, []byte{'\n'})
	}
	st.Offset = end
	IngestStreamChunk(st, data)
}

func isFailedState(state string) bool {
	switch model.TaskState(state) {
	case model.StateFailed, model.StateTimedOut, model.StateOOM, model.StateStopped, model.StateInputConflict:
		return true
	}
	return false
}

// Raw check output and stderr can be much larger than the preview. A
// stopped transfer still supplies the log size for a bounded seek to EOF.
func readLogTail(ctx context.Context, c *api.Client, id model.AttemptID, name string, limit int) (string, bool, error) {
	w := logWindow{limit: limit}
	_, size, err := c.GetLog(ctx, id, name, 0, 0, &w)
	truncated := err == errWindowFull && size > int64(limit)
	if truncated {
		w.data = w.data[:0]
		_, _, err = c.GetLog(ctx, id, name, size-int64(limit), 0, &w)
	}
	if err != nil && err != errWindowFull {
		return "", false, err
	}
	return trimTailBytes(w.data, truncated), truncated, nil
}

// Retry a failed stderr read once on the next tick, independently of the
// stream. An empty response is a successful read.
func (st *AgentStream) needsStderr() bool {
	return st.stderrReads == 0 || st.stderrReads == 1 && st.stderrErr != ""
}

func (st *AgentStream) fetchStderr(ctx context.Context, c *api.Client) {
	ctx, cancel := context.WithTimeout(ctx, logTailDuration)
	defer cancel()
	st.stderrReads++
	text, _, err := readLogTail(ctx, c, model.AttemptID(st.AttemptID), api.LogStderr, 16<<10)
	if err != nil {
		st.stderrErr = err.Error()
		return
	}
	st.stderrErr = ""
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	const maxStderrLines = 40
	if len(lines) > maxStderrLines {
		lines = lines[len(lines)-maxStderrLines:]
	}
	st.Stderr = lines
}

// IngestStreamChunk parses normalized api.LogEvent JSONL bytes into st.
func IngestStreamChunk(st *AgentStream, data []byte) {
	const maxEvents = 120
	for line := range bytes.Lines(data) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev api.LogEvent
		if json.Unmarshal(line, &ev) != nil || ev.Kind == "" {
			continue
		}
		st.Events = append(st.Events, ev)
		if len(st.Events) > maxEvents {
			st.Events = st.Events[len(st.Events)-maxEvents:]
		}
		if ev.Kind == "tool_start" {
			st.ToolCalls++
		}
		if ev.File != "" && ev.Code != "" {
			st.LatestFile = ev.File
			st.LatestCode = splitTrimLines(ev.Code, 60)
		}
	}
}

func splitTrimLines(s string, maxLines int) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	raw := strings.Split(s, "\n")
	for len(raw) > 0 && strings.TrimSpace(raw[0]) == "" {
		raw = raw[1:]
	}
	for len(raw) > 0 && strings.TrimSpace(raw[len(raw)-1]) == "" {
		raw = raw[:len(raw)-1]
	}
	if len(raw) > maxLines {
		raw = raw[:maxLines]
	}
	return raw
}

// Return a prior block of code to put a short replacement in context.
// The latest nonempty edit is already shown as LatestCode.
func (st *AgentStream) earlierEdit() (string, []string) {
	if len(st.LatestCode) >= 12 {
		return "", nil
	}
	latest := true
	for _, ev := range slices.Backward(st.Events) {
		if ev.File == "" || ev.Code == "" {
			continue
		}
		if latest {
			latest = false
			continue
		}
		if lines := splitTrimLines(ev.Code, 60); len(lines) >= 3 && (ev.File != st.LatestFile || !slices.Equal(lines, st.LatestCode)) {
			return ev.File, lines
		}
	}
	return "", nil
}
