package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func makeRow(id, state string, settled bool) ui.Row {
	return ui.Row{
		Agent: client.Agent{
			ID:      id,
			State:   state,
			Settled: settled,
			Model:   "qwen4-35b-mxfp8",
			Tokens:  12500,
		},
	}
}

func TestSelectTilesDynamicFocus(t *testing.T) {
	done1 := makeRow("sim-core", string(model.StateDone), true)
	done2 := makeRow("sim-engine", string(model.StateDone), true)
	done3 := makeRow("ui-canvas", string(model.StateDone), true)
	live1 := makeRow("integrate", string(model.StateRunning), false)
	live2 := makeRow("qa-review", string(model.StateRunning), false)

	// Tile indices preserve the complete list's digit shortcuts.
	sel := selectTiles([]ui.Row{done1, done2, done3, live1}, "", 120, 40, false)
	if !slices.Equal(sel.tiles, []int{3}) || !slices.Equal(sel.ribbon, []int{0, 1, 2}) || sel.selected != 3 {
		t.Fatalf("single active: %+v", sel)
	}
	sel = selectTiles([]ui.Row{done1, live1, live2}, "qa-review", 120, 40, false)
	if !slices.Equal(sel.tiles, []int{1, 2}) || !slices.Equal(sel.ribbon, []int{0}) || sel.selected != 2 {
		t.Fatalf("two active: %+v", sel)
	}
	// No executing agents means the run summary owns the canvas.
	sel = selectTiles([]ui.Row{done1, done2, done3}, "", 120, 40, false)
	if len(sel.tiles) != 0 || len(sel.ribbon) != 3 {
		t.Fatalf("all settled: %+v", sel)
	}
}

func TestComputeTilesNonOverlappingCover(t *testing.T) {
	for _, tc := range []struct {
		n, w, h int
	}{
		{1, 100, 40},
		{2, 100, 40},
		{2, 180, 30},
		{3, 100, 42},
		{3, 180, 42},
		{4, 120, 40},
		{4, 90, 40},
		{5, 120, 42},
		{5, 90, 42},
		{6, 120, 42},
		{6, 90, 42},
	} {
		cols := 1
		if tc.w >= 2*minTileWidth {
			cols = 2
		}
		rects := computeTiles(tc.n, tc.w, tc.h, cols)
		if len(rects) != tc.n {
			t.Fatalf("(%d,%d,%d): got %d rects", tc.n, tc.w, tc.h, len(rects))
		}
		area := 0
		for _, r := range rects {
			if r.W <= 0 || r.H <= 0 || r.X < 0 || r.Y < 0 || r.X+r.W > tc.w || r.Y+r.H > tc.h {
				t.Fatalf("(%d,%d,%d): out-of-bounds rect %+v", tc.n, tc.w, tc.h, r)
			}
			area += r.W * r.H
		}
		if area != tc.w*tc.h {
			t.Fatalf("(%d,%d,%d): area=%d want %d", tc.n, tc.w, tc.h, area, tc.w*tc.h)
		}
	}
}

func TestScrubAndHighlightSafety(t *testing.T) {
	sc := newScrubberForHost(true, "workbox")
	got := sc.Text("read /home/alice/repo/app.js on workbox")
	if strings.Contains(got, "/home/alice") || strings.Contains(got, "workbox") {
		t.Fatalf("scrub leaked private info: %q", got)
	}
	if !strings.Contains(got, "app.js") || !strings.Contains(got, "local") {
		t.Fatalf("unexpected scrub output: %q", got)
	}
	// ANSI formatting around or inside hostnames must be stripped before redaction.
	scNodes := newScrubberForHost(true, "workbox", "node-alpha")
	if got := scNodes.Text("running on \x1b[32mnode-alpha\x1b[0m and \x1b[1mnode-\x1b[0malpha"); strings.Contains(strings.ToLower(got), "node-alpha") {
		t.Fatalf("ANSI-formatted hostname leaked through Scrubber.Text: %q", got)
	}
	// Opening TUI History or History evidence must suppress summary requests.
	var sl summaryLoader
	sl.update(Snapshot{Page: &ui.Page{Run: ui.Head{ID: "r1"}, SummaryPending: 5}}, Options{})
	if sl.due == nil {
		t.Fatalf("summaryLoader failed to schedule request for open run")
	}
	sl.update(Snapshot{
		Page:    &ui.Page{Run: ui.Head{ID: "r1"}, SummaryPending: 5},
		history: historySelection{open: true},
	}, Options{})
	if sl.due != nil {
		t.Fatalf("summaryLoader scheduled request while History is open")
	}
	sl.update(Snapshot{
		Page:    &ui.Page{Run: ui.Head{ID: "r1"}, SummaryPending: 5},
		history: historySelection{evidence: true},
	}, Options{})
	if sl.due != nil {
		t.Fatalf("summaryLoader scheduled request while History evidence is open")
	}

	// Rust attribute #[derive] must not be treated as a # comment.
	hl := highlightCode("#[derive(Debug)]", 24)
	if visibleLen(hl) != 24 {
		t.Fatalf("highlight width=%d want 24", visibleLen(hl))
	}
	if strings.HasPrefix(hl, ansiMuted) {
		t.Fatalf("rust attribute highlighted as comment: %q", hl)
	}

	// Embedded ANSI escape in untrusted code must be stripped cleanly.
	safe := highlightCode("const x = \x1b[31m42;", 20)
	if visibleLen(safe) != 20 {
		t.Fatalf("sanitized width=%d want 20", visibleLen(safe))
	}
}

func TestIngestStreamChunkAndRender(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	ev1, _ := json.Marshal(api.LogEvent{
		T:       now,
		Kind:    "tool_start",
		Tool:    "write",
		Summary: "write: /workspace/src/sim/engine.js",
		File:    "src/sim/engine.js",
		Code:    "export function step(dt) {\n  return dt * 60;\n}\n",
	})
	st := &AgentStream{AttemptID: "r-1-2"}
	IngestStreamChunk(st, append(ev1, '\n'))
	if st.LatestFile != "src/sim/engine.js" || len(st.LatestCode) != 3 || st.ToolCalls != 1 {
		t.Fatalf("unexpected stream state: %+v", st)
	}

	done := makeRow("sim-core", string(model.StateDone), true)
	done.Patch = &client.Patch{Insertions: 420}
	live := makeRow("integrate", string(model.StateRunning), false)
	live.Node = "workbox"
	live.Activity = &client.Activity{Phase: "writing", Doing: "write: src/sim/engine.js"}

	snap := Snapshot{
		Now: now,
		Page: &ui.Page{
			Run: ui.Head{
				ID:      "r-1",
				Repo:    "tower-defense",
				Status:  string(model.StatusOpen),
				Created: now.Add(-45 * time.Second),
				Totals:  ui.Totals{Tokens: 45000},
			},
			Agents: []ui.Row{done, live},
		},
		Nodes: []api.NodeView{{
			ID: "workbox", State: api.NodeReady, Attempts: 1,
			Info: api.NodeInfo{MaxTasks: 4},
			Host: &api.HostUsage{CPUCores: 64, CPUUsedCores: 2.5, MemTotalMiB: 262144, MemUsedMiB: 49152},
		}},
		Streams: map[string]*AgentStream{"integrate": st},
	}

	// The monitor shows the timeline, hardware and the active preview, scrubbing the host.
	full := Render(snap, Options{Scrub: true}, 140, 36)
	if !strings.Contains(full, "SWARM RUN") || !strings.Contains(full, "HARDWARE") || !strings.Contains(full, "src/sim/engine.js") {
		t.Fatalf("standalone render missing expected sections")
	}
	if strings.Contains(full, "workbox") {
		t.Fatalf("scrubbed render leaked node hostname")
	}
	// The completed agent stays in the roster.
	if !strings.Contains(full, "sim-core") || strings.Contains(full, "DONE sim-core") {
		t.Fatalf("inactive done agent stole a live tile")
	}

	// Panes-only mode hides resources for split video/tmux embedding.
	panes := Render(snap, Options{PanesOnly: true, ModelLabel: "qwen4-35b-mxfp8"}, 110, 48)
	if strings.Contains(panes, "SWARM RUN") || !strings.Contains(panes, "SWARM LIVE AGENTS") {
		t.Fatalf("panes-only mode rendered wrong header/resources")
	}

	// Short terminal (80x10) with 4 active agents must still render at least one readable tile.
	shortSnap := Snapshot{
		Now: now,
		Page: &ui.Page{
			Run: ui.Head{ID: "r-short", Created: now.Add(-10 * time.Second)},
			Agents: []ui.Row{
				makeRow("a1", string(model.StateRunning), false),
				makeRow("a2", string(model.StateRunning), false),
				makeRow("a3", string(model.StateRunning), false),
				makeRow("a4", string(model.StateRunning), false),
				makeRow("done0", string(model.StateDone), true),
			},
		},
		ErrText: "dial refused",
	}
	shortFrame := Render(shortSnap, Options{PanesOnly: true}, 80, 10)
	if !strings.Contains(shortFrame, "a1") || !strings.Contains(shortFrame, "stale") {
		t.Fatalf("short terminal render missing live tile or stale badge")
	}
	// Every rendered row must fit exact width without exceeding 80 visible cols.
	for i, ln := range strings.Split(strings.TrimPrefix(shortFrame, "\x1b[H"), "\n") {
		if v := visibleLen(ln); v != 80 {
			t.Fatalf("row %d visibleLen=%d want 80", i, v)
		}
	}

	// A reviewer without code still shows its message in the inspector.
	roStream := &AgentStream{AttemptID: "r-ro-1"}
	msgLine, _ := json.Marshal(api.LogEvent{T: now, Kind: "message", Summary: "Found beam origin bug at (0,0)"})
	IngestStreamChunk(roStream, append(msgLine, '\n'))
	snap.Page.Agents[1].ReadOnly = true
	snap.Streams[live.ID] = roStream
	if frame := Render(snap, Options{}, 100, 24); !strings.Contains(frame, "beam origin") {
		t.Fatalf("missing read-only reviewer message: %s", frame)
	}
}

func TestMultiNodeModelEffortAndSixTiles(t *testing.T) {
	now := time.Date(2026, 12, 15, 19, 30, 0, 0, time.UTC)
	mk := func(id, node, modelName, effort string) ui.Row {
		r := makeRow(id, string(model.StateRunning), false)
		r.Node = node
		r.Model = modelName
		r.Effort = effort
		return r
	}
	agents := []ui.Row{
		mk("arch", "primarybox", "deepseek-local/deepseek-v4.1-flash-1214", "high"),
		mk("w1", "workerbox", "qwen4-q3-96k-local/qwen4-35b-q3-96k", "high"),
		mk("w2", "workerbox", "qwen4-q3-96k-local/qwen4-35b-q3-96k", "high"),
		mk("w3", "primarybox", "qwen4-local/qwen4-35b-mxfp8", "high"),
		mk("w4", "primarybox", "qwen4-local/qwen4-35b-mxfp8", "high"),
		mk("w5", "primarybox", "qwen4-local/qwen4-35b-mxfp8", "high"),
	}
	sel := selectTiles(agents, "", 160, 44, false)
	if len(sel.visible()) != 6 || len(sel.tiles) != 6 || len(sel.ribbon) != 0 {
		t.Fatalf("expected all 6 active agents tiled, got %+v", sel)
	}

	snap := Snapshot{
		Now: now,
		Page: &ui.Page{
			Run:    ui.Head{ID: "r-multi", Repo: "demo", Created: now.Add(-20 * time.Second)},
			Agents: agents,
		},
		Nodes: []api.NodeView{
			{ID: "primarybox", State: api.NodeReady, Attempts: 4, Info: api.NodeInfo{MaxTasks: 4}},
			{ID: "workerbox", State: api.NodeReady, Attempts: 2, Info: api.NodeInfo{MaxTasks: 2}},
		},
	}

	// Unscrubbed standalone view shows per-agent model:effort, mixed top bar, and real node names.
	unscrubbed := Render(snap, Options{}, 160, 46)
	for _, want := range []string{"3 models (mixed)", "2 nodes", ":high", "qwen4-35b-q3-96k:high", "@workerbox", "@primarybox"} {
		if !strings.Contains(unscrubbed, want) {
			t.Fatalf("unscrubbed multi-node render missing %q", want)
		}
	}
	for i, ln := range strings.Split(strings.TrimPrefix(unscrubbed, "\x1b[H"), "\n") {
		if v := visibleLen(ln); v != 160 {
			t.Fatalf("row %d visibleLen=%d want 160", i, v)
		}
	}

	// Scrubbed panes-only view redacts BOTH primarybox and workerbox to node-1 / node-2.
	scrubbed := Render(snap, Options{PanesOnly: true, Scrub: true}, 116, 48)
	if strings.Contains(scrubbed, "primarybox") || strings.Contains(scrubbed, "workerbox") {
		t.Fatalf("scrubbed multi-node render leaked node hostnames")
	}
	if !strings.Contains(scrubbed, "@node-1") || !strings.Contains(scrubbed, "@node-2") {
		t.Fatalf("scrubbed multi-node render missing @node-1 / @node-2 aliases")
	}
	for i, ln := range strings.Split(strings.TrimPrefix(scrubbed, "\x1b[H"), "\n") {
		if v := visibleLen(ln); v != 116 {
			t.Fatalf("scrubbed row %d visibleLen=%d want 116", i, v)
		}
	}
}

// ---- live Run loop: httptest server exercising the long-poll swarm top ----

// lockedBuffer collects frames written by Run from its render goroutine.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fakeSwarm serves the runs, nodes and logs the monitor polls, with the same
// long-poll semantics as the real server: GET /ui/runs/{run} answers once
// its version is above `after` (or after a short hold), and logs answer from
// an offset with the size header.
type fakeSwarm struct {
	mu       sync.Mutex
	version  uint64
	view     *api.RunView
	changed  chan struct{}
	logBody  []byte
	runCalls int
	afters   []uint64
	lastWait string
	logCalls int
}

func newFakeSwarm(view *api.RunView) *fakeSwarm {
	return &fakeSwarm{version: view.Version, view: view, changed: make(chan struct{})}
}

func (f *fakeSwarm) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	})
	mux.HandleFunc("GET /v1/runs", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		version := f.version
		f.mu.Unlock()
		runs := []api.RunSummary{{
			ID: "r-1", Status: model.StatusOpen, Created: time.Now(),
			Tasks: map[model.TaskState]int{model.StateRunning: int(version)},
		}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(runs)
	})
	mux.HandleFunc("GET /ui/runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		f.mu.Lock()
		f.runCalls++
		f.afters = append(f.afters, after)
		f.lastWait = r.URL.Query().Get("wait")
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		for {
			f.mu.Lock()
			version, view, watch := f.version, f.view, f.changed
			f.mu.Unlock()
			if version > after {
				_ = json.NewEncoder(w).Encode(ui.MonitorPage(view, time.Now()))
				return
			}
			timer := time.NewTimer(200 * time.Millisecond)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return
			case <-watch:
				timer.Stop()
			case <-timer.C:
				_ = json.NewEncoder(w).Encode(ui.MonitorPage(view, time.Now())) // server may answer early
				return
			}
		}
	})
	mux.HandleFunc("GET /v1/attempts/{attempt}/logs/{name}", func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		f.mu.Lock()
		f.logCalls++
		body := f.logBody
		f.mu.Unlock()
		w.Header().Set(api.HeaderLogSize, strconv.Itoa(len(body)))
		if offset < int64(len(body)) {
			_, _ = w.Write(body[offset:])
		}
	})
	return mux
}

// bump installs a new run view and wakes any held long poll.
func (f *fakeSwarm) bump(view *api.RunView) {
	f.mu.Lock()
	f.version = view.Version
	f.view = view
	close(f.changed)
	f.changed = make(chan struct{})
	f.mu.Unlock()
}

func (f *fakeSwarm) calls() (int, []uint64, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runCalls, slices.Clone(f.afters), f.lastWait
}

type fakeAgent struct {
	id       string
	state    model.TaskState
	attempt  string
	finished bool
}

func fakeView(version uint64, agents ...fakeAgent) *api.RunView {
	now := time.Now()
	run := &model.Run{
		ID: "r-1", Status: model.StatusOpen, Created: now,
		Spec:  model.RunSpec{Repo: "demo", Goal: "demo goal"},
		Tasks: map[model.TaskID]*model.Task{},
	}
	for _, ag := range agents {
		t := &model.Task{
			Spec:     model.TaskSpec{ID: model.TaskID(ag.id), Kind: model.KindAgent, Title: ag.id, Harness: "pi"},
			State:    ag.state,
			Declared: now,
		}
		if ag.attempt != "" {
			phase := model.PhaseRunning
			if ag.finished {
				phase = model.PhaseFinished
			}
			t.Attempts = []*model.Attempt{{
				ID: model.AttemptID(ag.attempt), Task: model.TaskID(ag.id),
				N: 1, Phase: phase, Created: now,
			}}
		}
		run.Tasks[model.TaskID(ag.id)] = t
		run.Order = append(run.Order, model.TaskID(ag.id))
	}
	return &api.RunView{Run: run, Version: version}
}

// waitFor polls until cond holds or the deadline passes.
func waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return cond()
}

func startTUI(t *testing.T, f *fakeSwarm) (*lockedBuffer, context.CancelFunc, chan error) {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	client, err := api.New(srv.URL, "test-token")
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	buf := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{API: client, Out: buf})
	}()
	t.Cleanup(func() {
		cancel()
		srv.Close()
	})
	return buf, cancel, done
}

// TestRunLongPollWakesOnVersionBump verifies the background watch passes the
// last version to API.Run with wait>0, wakes when the server's version bumps,
// and exits cleanly on context cancellation.
func TestRunLongPollWakesOnVersionBump(t *testing.T) {
	ev, _ := json.Marshal(api.LogEvent{T: time.Now(), Kind: "message", Summary: "hello from alpha"})
	f := newFakeSwarm(fakeView(1, fakeAgent{id: "alpha", state: model.StateRunning, attempt: "att-1"}))
	f.mu.Lock()
	f.logBody = append(ev, '\n')
	f.mu.Unlock()

	buf, cancel, done := startTUI(t, f)
	if !waitFor(10*time.Second, func() bool { return strings.Contains(buf.String(), "alpha") }) {
		t.Fatalf("first run view never rendered:\n%s", buf.String())
	}
	if _, _, wait := f.calls(); wait != "5" {
		t.Fatalf("run long poll wait = %q, want 5s", wait)
	}

	// The 1s clock tick keeps re-rendering (elapsed durations) even while no
	// server data changes.
	n := len(buf.String())
	time.Sleep(1300 * time.Millisecond)
	if len(buf.String()) <= n {
		t.Fatal("clock tick did not re-render")
	}

	// A new agent arrives with a higher version; the held long poll must wake.
	f.bump(fakeView(2,
		fakeAgent{id: "alpha", state: model.StateRunning, attempt: "att-1"},
		fakeAgent{id: "beta", state: model.StateRunning, attempt: "att-2"},
	))
	if !waitFor(10*time.Second, func() bool { return strings.Contains(buf.String(), "beta") }) {
		t.Fatalf("version bump never woke the watch:\n%s", buf.String())
	}
	calls, afters, _ := f.calls()
	if calls < 2 {
		t.Fatalf("run polled %d times, want repeated long polls", calls)
	}
	sawAfterV1 := false
	for _, a := range afters {
		if a == 1 {
			sawAfterV1 = true
		}
	}
	if !sawAfterV1 {
		t.Fatalf("no long poll continued from version 1: %v", afters)
	}

	// Cancellation must unwind every background goroutine and return.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not exit after context cancellation")
	}
}

// Stop tailing once a terminal log reaches EOF, even without a final newline.
func TestRunSettledLogsStop(t *testing.T) {
	for _, end := range []string{"", "\n"} {
		t.Run(strconv.Quote(end), func(t *testing.T) {
			f := newFakeSwarm(fakeView(1, fakeAgent{id: "done1", state: model.StateDone, attempt: "att-1", finished: true}))
			line, _ := json.Marshal(api.LogEvent{T: time.Now(), Kind: "result", Summary: "all done"})
			f.logBody = append(line, end...)
			_, cancel, done := startTUI(t, f)
			calls := func() int {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.logCalls
			}
			if !waitFor(5*time.Second, func() bool { return calls() > 0 }) {
				t.Fatal("settled attempt log never fetched")
			}
			time.Sleep(DefaultLogInterval + 200*time.Millisecond)
			if got := calls(); got != 1 {
				t.Fatalf("settled log requested %d times", got)
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not exit after context cancellation")
			}
		})
	}
}

// TestRunClosedRunKeepsPolling verifies a closed run is not abandoned: the
// watch keeps long polling (the server answers with the current view at each
// timeout) while backing off unchanged answers instead of hammering, and
// `after` tracks the view version rather than restarting at 0.
func TestRunClosedRunKeepsPolling(t *testing.T) {
	view := fakeView(1)
	view.Run.Status = model.StatusClosed
	f := newFakeSwarm(view)
	_, cancel, done := startTUI(t, f)
	time.Sleep(1600 * time.Millisecond)
	calls, afters, _ := f.calls()
	if calls < 2 {
		t.Fatalf("closed run stopped being polled: %d calls", calls)
	}
	if calls > 12 {
		t.Fatalf("closed run hammered the server: %d calls in 1.6s", calls)
	}
	for _, a := range afters[1:] {
		if a != 1 {
			t.Fatalf("closed run re-polled from stale after=%d: %v", a, afters)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not exit after context cancellation")
	}
}

// TestWatchRunDoesNotPublishAfterSwitch verifies a run switch landing while a
// long poll is in flight stops the watch from publishing its stale view or
// error into the newly selected run.
func TestWatchRunDoesNotPublishAfterSwitch(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "view"
		if fail {
			name = "error"
		}
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var mu sync.Mutex
			hits := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				hits++
				mu.Unlock()
				<-release
				if fail {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(fakeView(9))
			}))
			t.Cleanup(srv.Close)
			client, err := api.New(srv.URL, "test-token")
			if err != nil {
				t.Fatalf("api.New: %v", err)
			}
			run := newRunner(Config{API: client})
			run.activeID = "r-1"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				run.watchOneRun(ctx, "r-1", make(chan struct{}, 1))
			}()
			if !waitFor(5*time.Second, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return hits == 1
			}) {
				t.Fatal("initial long poll never reached the server")
			}
			// Switch away while the poll is held, then let the answer land.
			run.mu.Lock()
			run.switchRunLocked("r-2")
			run.mu.Unlock()
			unblock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("watch did not stop after the run switch")
			}
			if run.page != nil || run.errText != "" {
				t.Fatalf("stale watch published after switch: page=%v err=%q", run.page != nil, run.errText)
			}
		})
	}
}

// TestSwitchCancelsInFlightPoll verifies run selection and '0' cancel the in-flight run
// long poll immediately so the new focus is watched at once.
func TestSwitchCancelsInFlightPoll(t *testing.T) {
	for _, k := range []key{'r', '0'} {
		r := newRunner(Config{})
		r.runs = []api.RunSummary{{ID: "ra"}, {ID: "rb"}}
		r.activeID = "ra"
		if k == '0' {
			r.choice, r.activeID = fixedRun, "rb"
		}
		ctx, cancel := context.WithCancel(context.Background())
		wctx, wcancel := context.WithCancel(ctx)
		defer wcancel()
		r.mu.Lock()
		r.watchCancel = wcancel
		r.mu.Unlock()
		press(r, k)
		if k == 'r' {
			if wctx.Err() != nil {
				t.Fatal("opening picker interrupted active run")
			}
			press(r, keyDown)
			press(r, '\r')
		}
		if wctx.Err() == nil {
			t.Fatalf("key %d did not cancel the in-flight poll", k)
		}
		if k == 'r' && (r.activeID != "rb" || r.choice != fixedRun) {
			t.Fatalf("picker should switch to rb, got %q manual=%v", r.activeID, r.choice == fixedRun)
		}
		if k == '0' && r.activeID != "ra" {
			t.Fatalf("0 should clear the manual run, got %q", r.activeID)
		}
		cancel()
	}
}

func press(r *runner, k key) bool {
	return r.handleKey(k, r.snapshot(time.Now()), 120, 40)
}

// TestRunnerHandleKeys covers run selection, focus, following and quit.
func TestRunnerHandleKeys(t *testing.T) {
	r := newRunner(Config{})
	r.runs = []api.RunSummary{{ID: "ra"}, {ID: "rb"}}
	r.activeID = "ra"
	r.page = &ui.Page{Agents: []ui.Row{makeRow("a1", string(model.StateRunning), false), makeRow("a2", string(model.StateRunning), false)}}

	if press(r, 'q') != true {
		t.Fatal("q must quit")
	}
	if press(r, '1') {
		t.Fatal("digit must not quit")
	}
	if got := r.snapshot(time.Now()).PinnedID; got != "a1" {
		t.Fatalf("pin = %q, want a1", got)
	}
	press(r, '1')
	press(r, '\r')
	if got := r.snapshot(time.Now()).PinnedID; got != "a1" {
		t.Fatalf("repeated focus should keep the same agent, got %q", got)
	}
	press(r, 'r')
	if r.choice != browseRuns || r.activeID != "ra" {
		t.Fatal("r should open run picker")
	}
	press(r, keyDown)
	press(r, '\r')
	if r.activeID != "rb" || r.choice != fixedRun {
		t.Fatalf("picker should switch to rb (manual), got %q manual=%v", r.activeID, r.choice == fixedRun)
	}
	if r.page != nil {
		t.Fatal("run switch must drop the old page")
	}
	press(r, '0')
	if r.choice != followRun {
		t.Fatal("0 must return to dynamic focus")
	}
	if r.activeID != "ra" {
		t.Fatalf("0 must clear the manual run so dynamic focus can resume, got %q", r.activeID)
	}

	// --run stays selected until explicit navigation.
	p := newRunner(Config{RunID: "pinned"})
	p.applyRuns([]api.RunSummary{{ID: "ra"}, {ID: "rb"}})
	if p.activeID != "pinned" {
		t.Fatal("a refresh dropped the explicitly pinned run")
	}
	press(p, 'r')
	if p.choice != browseRuns || p.activeID != "pinned" {
		t.Fatal("Run list should leave the existing watch intact")
	}
	press(p, '0')
	if p.choice != followRun || p.activeID != string(p.runs[0].ID) {
		t.Fatal("a user can explicitly resume following from Runs")
	}
}

// TestRunnerSnapshotCopiesStreams verifies the render snapshot does not share
// mutable stream state with the background goroutines.
func TestRunnerSnapshotCopiesStreams(t *testing.T) {
	r := newRunner(Config{})
	st := &AgentStream{AttemptID: "att-1"}
	r.streams["a1"] = st
	snap := r.snapshot(time.Now())
	st.LatestFile = "mutated.go"
	if snap.Streams["a1"].LatestFile != "" {
		t.Fatal("snapshot shares stream state with live runner")
	}
}

// TestRunSlowLogsDoNotBlockRender verifies a slow stream log tail cannot
// stall the render loop: frames keep arriving on the clock tick while the
// log endpoint drags its feet.
func TestRunSlowLogsDoNotBlockRender(t *testing.T) {
	view := fakeView(1, fakeAgent{id: "alpha", state: model.StateRunning, attempt: "att-1"})
	f := newFakeSwarm(view)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/logs/") {
			time.Sleep(400 * time.Millisecond) // slow tail
		}
		f.handler(t).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	client, err := api.New(srv.URL, "test-token")
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	buf := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, Config{API: client, Out: buf}) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Run returned %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not exit after context cancellation")
		}
	})

	if !waitFor(10*time.Second, func() bool { return strings.Contains(buf.String(), "alpha") }) {
		t.Fatal("run view never rendered under slow logs")
	}
	n := len(buf.String())
	time.Sleep(1200 * time.Millisecond)
	if len(buf.String()) <= n {
		t.Fatal("render loop stalled while a log tail was slow")
	}
}

func TestRenderGateAndStage(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	gate := ui.Row{
		Agent: client.Agent{
			ID:            "impl",
			State:         string(model.StateBlocked),
			Hold:          true,
			ReadyGate:     true,
			Role:          "worker",
			Stage:         "build",
			EffectiveBase: "abcdef123456",
			Model:         "qwen4-35b",
			Why:           "held at gate; inputs ready",
		},
	}
	snap := Snapshot{
		Now: now,
		Page: &ui.Page{
			Run: ui.Head{
				ID:      "r-gate",
				Repo:    "demo",
				Status:  string(model.StatusOpen),
				Created: now.Add(-15 * time.Second),
			},
			Agents:    []ui.Row{gate},
			Attention: []ui.Attention{{Kind: ui.AttnGate, Agent: "impl", Text: "held at gate; inputs ready"}},
		},
	}
	frame := Render(snap, Options{}, 140, 32)
	for _, want := range []string{"1 gate", "Gate", "[build]", "role worker", "base abcdef1"} {
		if !strings.Contains(frame, want) {
			t.Errorf("rendered frame missing %q", want)
		}
	}
}
