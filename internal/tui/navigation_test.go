package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func TestAgentSelectionSurvivesUpdates(t *testing.T) {
	r := newRunner(Config{})
	r.activeID = "grid"
	r.page = gridSnapshot(12).Page
	press(r, keyEnd)
	press(r, '\r')
	if r.sel.id != "worker12" || !r.sel.focus {
		t.Fatalf("cannot focus last row: %+v", r.sel)
	}
	// The first worker delegates, shifting every sibling one row.
	child := makeRow("new", "running", false)
	child.Parent = r.page.Agents[0].ID
	r.page.Agents = slices.Insert(r.page.Agents, 1, child)
	press(r, 'l')
	press(r, keyPgDown)
	if r.sel.id != "worker12" || r.sel.view != "log" {
		t.Fatalf("lost log selection: %+v", r.sel)
	}
	press(r, 27)
	if r.sel.view != "" || r.sel.focus || r.sel.id != "worker12" {
		t.Fatal("Esc should return directly to the selected row of the run")
	}
	for i := range r.page.Agents {
		r.page.Agents[i].Settled = true
		r.page.Agents[i].State = "done"
	}
	r.applyRuns([]api.RunSummary{{ID: "newer", Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StateRunning: 1}}})
	if r.activeID != "grid" || r.sel.id != "worker12" {
		t.Fatal("completion stole agent focus")
	}
	press(r, keyUp)
	if r.sel.id != "worker11" || r.sel.focus {
		t.Fatalf("arrow navigation: %+v", r.sel)
	}
	press(r, '0')
	if r.activeID != "newer" || r.sel.id != "" {
		t.Fatal("follow did not resume")
	}
}

func TestGridNavigationAndWaiting(t *testing.T) {
	r := newRunner(Config{})
	snap := gridSnapshot(8)
	r.page, r.streams = snap.Page, snap.Streams
	r.page.Agents[1].Activity.Waiting = true
	r.page.Agents[5].Questions = []client.Message{{ID: "q1", Body: "Which queue?"}, {ID: "q2", Body: "How many workers?"}}
	r.page.Attention = []ui.Attention{{Kind: ui.AttnQuestion, Agent: "worker06", MessageID: "q1"}, {Kind: ui.AttnQuestion, Agent: "worker06", MessageID: "q2"}}
	step := func(k key) string {
		r.handleKey(k, r.snapshot(time.Now()), 104, 14)
		return Render(r.snapshot(time.Now()), r.cfg.Options, 104, 14)
	}
	if out := step('g'); !strings.Contains(out, "1–2 of 6") || strings.Count(out, "doWork") != 2 {
		t.Fatal(out)
	}
	step(keyDown)
	if r.sel.id != "worker03" {
		t.Fatal("grid selected waiting agent")
	}
	step(keyRight)
	if r.sel.id != "worker04" {
		t.Fatalf("wrong page: %s", r.sel.id)
	}
	step(keyLeft)
	if r.sel.id != "worker01" {
		t.Fatalf("wrong page: %s", r.sel.id)
	}
	for _, body := range []string{"Which queue?", "How many workers?", "Which queue?"} {
		if out := step('a'); !strings.Contains(out, body) || !strings.Contains(out, "SWARM AGENT") {
			t.Fatal(out)
		}
	}
	if out := step(27); !strings.Contains(out, "1–2 of 6") {
		t.Fatal(out)
	}
	for i := range r.page.Agents {
		r.page.Agents[i].Activity.Waiting = true
	}
	if out := step('0'); !strings.Contains(out, "SWARM RUN") || strings.Contains(out, "╭") {
		t.Fatal(out)
	}
	r.page.Agents[4].Activity.Waiting = false
	if out := Render(r.snapshot(time.Now()), r.cfg.Options, 104, 14); strings.Count(out, "╭") != 1 || !strings.Contains(out, "worker05.go") {
		t.Fatal(out)
	}
}

func TestInspectShortcuts(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	r.page = gridSnapshot(1).Page
	agent := &r.page.Agents[0]
	agent.State, agent.Settled = "done", true
	agent.Patch = &client.Patch{SHA: "patch"}
	agent.Checks = []ui.CheckRow{{Check: client.Check{State: "done"}}, {Check: client.Check{State: "failed"}}}
	for _, tc := range []struct {
		k     key
		view  string
		check int
	}{
		{'c', "checks", 1}, {'[', "checks", 0}, {']', "checks", 1}, {'\t', "diff", -1}, {keyBackTab, "checks", 1}, {'v', "result", -1}, {'l', "log", -1}, {'d', "diff", -1},
		{'C', "checks", 1}, {'V', "result", -1}, {'L', "log", -1}, {'D', "diff", -1},
	} {
		press(r, tc.k)
		if r.sel.view != tc.view || !r.sel.focus || (tc.check >= 0 && r.sel.check != tc.check) {
			t.Fatalf("key %d: %+v", tc.k, r.sel)
		}
	}
	press(r, '?')
	press(r, 27)
	if r.sel.view != "diff" || r.help {
		t.Fatal("help discarded focused diff")
	}
	// Pressing h from focused agent opens History and Esc returns to the focused diff.
	press(r, 'h')
	if !r.history.open {
		t.Fatal("h did not open history from focused agent")
	}
	press(r, 27)
	if r.history.open || !r.sel.focus || r.sel.view != "diff" {
		t.Fatalf("Esc from history did not restore focused diff: %+v", r.sel)
	}
	// Bracket keys must not hijack into Checks when on Diff or when checks < 2.
	press(r, '[')
	if r.sel.view != "diff" {
		t.Fatalf("[ hijacked out of diff into %q", r.sel.view)
	}
	// Pressing a while hovering attention item 0 (unfocused) must open item 0, not skip to item 1.
	r.page.Agents = append(r.page.Agents, makeRow("worker02", "failed", true))
	r.page.Attention = []ui.Attention{
		{Kind: ui.AttnUnapplied, Agent: agent.ID},
		{Kind: ui.AttnFailed, Agent: "worker02"},
	}
	r.sel = selection{id: agent.ID, focus: false}
	press(r, 'a')
	if !r.sel.focus || r.sel.id != agent.ID {
		t.Fatalf("a skipped hovered item 0: %+v", r.sel)
	}
	r.sel = selection{id: agent.ID, focus: true, view: "diff"}
	press(r, 27)
	press(r, 27)
	if r.choice != browseRuns || r.pickerID != "grid" {
		t.Fatal("Esc from --run should reach Runs")
	}
}

func TestEscapeHierarchy(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	r.page = gridSnapshot(2).Page
	r.runs = []api.RunSummary{{ID: "grid"}, {ID: "other"}}
	press(r, 'g')
	press(r, keyDown)
	press(r, '\r')
	press(r, 'd')
	press(r, 'g')
	if !r.sel.focus || r.sel.view != client.ViewDiff {
		t.Fatal("sidebar shortcut left the agent")
	}
	press(r, 27)
	if r.sel.focus || r.sel.id != "worker02" || r.choice == browseRuns {
		t.Fatal("Esc should go from diff to the same agent in the run")
	}
	press(r, 27)
	press(r, 27)
	if r.choice != browseRuns || r.pickerID != "grid" {
		t.Fatal("Runs must be the root, in either run layout")
	}
	press(r, '\r')
	s := r.snapshot(time.Now())
	if r.choice == browseRuns || s.PinnedID != "" || s.View != "" || s.layout(Options{}, 120, 40).left == 0 {
		t.Fatal("reopening the same run should show the default overview")
	}
	press(r, 'l')
	if !r.sel.focus || r.sel.view != client.ViewLog {
		t.Fatal("l should always mean log")
	}
	press(r, 'r')
	press(r, keyDown)
	press(r, '\r')
	if r.choice == browseRuns || r.activeID != "other" || r.sel.id != "" {
		t.Fatal("opening a different run retained a previous agent")
	}
}

func TestInteractiveLanding(t *testing.T) {
	active := api.RunSummary{ID: "alpha", Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StateRunning: 1}}
	other := active
	other.ID = "beta"
	queued := api.RunSummary{ID: "queue", Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StatePending: 1}}
	idle := api.RunSummary{ID: "idle", Status: model.StatusOpen}
	for _, tc := range []struct {
		name   string
		cfg    Config
		runs   []api.RunSummary
		wantID string // Empty means the Runs screen.
	}{
		{"empty", Config{In: os.Stdin}, nil, ""},
		{"idle", Config{In: os.Stdin}, []api.RunSummary{idle}, ""},
		{"one live", Config{In: os.Stdin}, []api.RunSummary{idle, active, queued}, "alpha"},
		{"two live", Config{In: os.Stdin}, []api.RunSummary{active, other}, ""},
		{"one queued", Config{In: os.Stdin}, []api.RunSummary{idle, queued}, "queue"},
		{"explicit", Config{In: os.Stdin, RunID: "idle"}, []api.RunSummary{active, idle}, "idle"},
		{"noninteractive", Config{}, []api.RunSummary{idle}, "idle"},
		{"embedded", Config{In: os.Stdin, Options: Options{PanesOnly: true}}, []api.RunSummary{idle}, "idle"},
	} {
		r := newRunner(tc.cfg)
		r.applyRuns(tc.runs)
		if (r.choice == browseRuns) != (tc.wantID == "") || r.activeID != tc.wantID {
			t.Errorf("%s: picker=%t, run=%q, want run %q", tc.name, r.choice == browseRuns, r.activeID, tc.wantID)
		}
	}
}

func TestFollowWaitsForFirstRun(t *testing.T) {
	r := newRunner(Config{In: os.Stdin})
	r.applyRuns(nil)
	press(r, '0')
	r.applyRuns(nil)
	r.applyRuns([]api.RunSummary{{ID: "first", Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StateRunning: 1}}})
	if r.choice == browseRuns || r.activeID != "first" {
		t.Fatal("empty refresh canceled Follow before the first job arrived")
	}
}

func TestSwitchingAgentsKeepsOpenView(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	r.page = gridSnapshot(2).Page
	press(r, 'l')
	r.sel.scroll = 3
	press(r, keyRight)
	if r.sel.id != "worker02" || r.sel.view != client.ViewLog || r.sel.scroll != 0 {
		t.Fatalf("expected the beginning of the next agent's log, got %+v", r.sel)
	}
	press(r, keyLeft)
	r.page.Agents = r.page.Agents[:1]
	r.sel.scroll = 3
	press(r, keyRight)
	if r.sel.view != client.ViewLog || r.sel.scroll != 3 {
		t.Fatal("a single agent has no sibling to switch to")
	}
}

func TestAgentScrollingAndBack(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	r.page = gridSnapshot(2).Page
	r.page.Agents[1].Questions = []client.Message{{Body: strings.Repeat("Read this\n", 100)}}
	press(r, '2')
	for _, step := range []struct {
		key  key
		want int
	}{{keyDown, 1}, {'j', 2}, {keyUp, 1}, {keyPgDown, 37}, {keyPgUp, 1}, {keyHome, 0}} {
		press(r, step.key)
		if r.sel.scroll != step.want || r.sel.id != "worker02" {
			t.Fatalf("key %d: expected scroll %d on worker02, got %+v", step.key, step.want, r.sel)
		}
	}
	press(r, keyEnd)
	press(r, 27)
	if r.sel != (selection{id: "worker02"}) || r.choice != fixedRun {
		t.Fatalf("back did not restore the selected row: %+v", r.sel)
	}
}

func TestTabVisitsAvailableViewsOnce(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	r.page = gridSnapshot(1).Page
	row := &r.page.Agents[0]
	row.State, row.Settled, row.Result = "done", true, "answer"
	row.Patch = &client.Patch{SHA: "patch"}
	press(r, '\r')
	snap := r.snapshot(time.Now())
	hints := sgr.ReplaceAllString(footer(snap, snap.layout(Options{}, 120, 40), 120), "")
	if !strings.Contains(hints, "d Diff") || !strings.Contains(hints, "l Log") || strings.Contains(hints, "c Checks") || strings.Contains(hints, "←→ Agent") {
		t.Fatalf("unavailable actions in the footer: %q", hints)
	}
	for _, want := range []string{client.ViewResult, client.ViewLog, client.ViewDiff, client.ViewResult, client.ViewLog} {
		got, _, _ := inspectorView(r.snapshot(time.Now()), *row)
		if got != want {
			t.Fatalf("tab reached %q, want %q", got, want)
		}
		press(r, '\t')
	}
	press(r, keyBackTab)
	press(r, keyBackTab)
	if r.sel.view != client.ViewResult {
		t.Fatalf("reverse tab reached %q", r.sel.view)
	}
}

func TestPublishedFileNavigation(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	r.page = gridSnapshot(2).Page
	row := &r.page.Agents[0]
	row.State, row.Settled, row.Result = "done", true, "answer"
	row.Files = []model.File{{Path: "a.md", Digest: "alpha"}, {Path: "b.md", Digest: "beta"}}
	step := func(k key, want string) {
		t.Helper()
		press(r, k)
		s := r.snapshot(time.Now())
		if got := wantedArtifact(s, *row); got != want || s.Scroll != 0 {
			t.Fatalf("key %d: got %q, want %q, scroll %d", k, got, want, s.Scroll)
		}
	}
	press(r, keyHome) // The second worker is the only one still executing.
	step('p', "alpha")
	r.sel.scroll = 10
	step('[', "beta")
	slices.Reverse(row.Files)
	if got := wantedArtifact(r.snapshot(time.Now()), *row); got != "beta" {
		t.Fatalf("changed file on refresh: %q", got)
	}
	step(']', "alpha")
	step(keyBackTab, "answer")
	step('\t', "beta")
	press(r, keyRight)
	press(r, 'p')
	if r.sel.id != "worker02" || r.sel.view == client.ViewFiles {
		t.Fatal("showed Files for an agent without publications")
	}
}

func TestRetryLogNavigation(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	r.page = gridSnapshot(1).Page
	row := &r.page.Agents[0]
	row.Attempt, row.Node, row.State, row.Settled = "winner", "alpha", "done", true
	row.Attempts = []ui.Bar{
		{ID: "winner", Lost: true, Outcome: "done", Node: "alpha"},
		{ID: "replacement", Outcome: "stopped", Node: "beta"},
	}
	r.streams[row.ID] = &AgentStream{AttemptID: row.Attempt, Events: []api.LogEvent{{Kind: "message", Summary: "Won late"}}}
	press(r, 'l')
	frame := func(s Snapshot) string { return sgr.ReplaceAllString(Render(s, Options{}, 100, 20), "") }
	if got := frame(r.snapshot(time.Now())); !strings.Contains(got, "Attempt 1/2  ·  winner  ·  deciding") || !strings.Contains(got, "Won late") {
		t.Fatal(got)
	}
	press(r, ']')
	s := r.snapshot(time.Now())
	if got := wantedArtifact(s, *row); got != "log:replacement" {
		t.Fatalf("wrong attempt requested: %q", got)
	}
	s.Artifact = &artifact{digest: "log:replacement", log: &AgentStream{AttemptID: "replacement", Events: []api.LogEvent{{Kind: "message", Summary: "Stopped early"}}}}
	got := frame(s)
	for _, want := range []string{"Attempt 2/2", "replacement", "@beta", "Stopped early"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	for _, stale := range []string{"@alpha", "deciding", "Won late", "Done"} {
		if strings.Contains(got, stale) {
			t.Errorf("showing the wrong attempt's %q in %s", stale, got)
		}
	}
	press(r, '[')
	if got := wantedArtifact(r.snapshot(time.Now()), *row); got != "" {
		t.Fatalf("returning to deciding attempt should reuse live stream, got %q", got)
	}
}

func TestPickerRefreshDuringActiveRun(t *testing.T) {
	summaries := []api.RunSummary{{ID: "older", Session: "selected", Status: model.StatusOpen}, {ID: "live", Session: "selected", Status: model.StatusOpen, Created: time.Now(), Tasks: map[model.TaskState]int{model.StateRunning: 1}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/runs" || req.URL.Query().Get("session") != "selected" {
			t.Errorf("unexpected runs request: %s", req.URL)
		}
		_ = json.NewEncoder(w).Encode(summaries)
	}))
	defer srv.Close()
	c, err := api.New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	r := newRunner(Config{API: c, Session: "selected", RunID: "live"})
	r.runs = summaries[1:]
	r.page = gridSnapshot(1).Page
	updates := make(chan struct{}, 1)
	r.refreshRuns(t.Context(), updates, true)
	if len(updates) != 0 {
		t.Fatal("explicit --run fetched other runs before Esc")
	}
	press(r, 27)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); r.pollRuns(ctx, updates) }()
	select {
	case <-updates:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("picker did not refresh")
	}
	cancel()
	<-done
	if len(r.runs) != 2 || r.pickerID != "live" {
		t.Fatal("picker lost selection while refreshing")
	}
	press(r, keyDown)
	r.applyRuns(append(slices.Clone(summaries), api.RunSummary{ID: "newest", Created: time.Now().Add(time.Minute)}))
	press(r, '\r')
	if r.activeID != "older" || r.choice != fixedRun {
		t.Fatal("refresh moved picker selection")
	}
}

// Opening a completed agent should fetch its log even if the user has a
// long polling interval. Repeated selection must not re-fetch a drained log.
func TestLogOnSelection(t *testing.T) {
	f := newFakeSwarm(fakeView(1,
		fakeAgent{id: "live", state: model.StateRunning, attempt: "running"},
		fakeAgent{id: "review", state: model.StateDone, attempt: "reviewed", finished: true},
	))
	f.logBody = []byte("{\"kind\":\"message\",\"summary\":\"Ready for review\"}\n")
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	c, err := api.New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	r := newRunner(Config{API: c, RunID: "r-1", Interval: time.Hour})
	ctx, cancel := context.WithCancel(t.Context())
	updates := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Go(func() { r.watchRuns(ctx, updates) })
	wg.Go(func() { r.tailLogs(ctx, updates) })
	defer func() { cancel(); wg.Wait() }()
	if !waitFor(time.Second, func() bool { return r.snapshot(time.Now()).Streams["live"] != nil }) {
		t.Fatal("no live log")
	}
	press(r, '2')
	press(r, 'l')
	if !waitFor(time.Second, func() bool {
		frame := Render(r.snapshot(time.Now()), r.cfg.Options, 80, 24)
		return strings.Contains(frame, "Ready for review")
	}) {
		t.Fatal("log didn't load on selection")
	}
	press(r, '1')
	press(r, '2')
	if targets, _ := r.tailTargets(true); len(targets) != 0 {
		t.Fatal("selection reloaded logs")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.logCalls != 2 {
		t.Fatalf("want one request per attempt, got %d", f.logCalls)
	}
}

func TestFollowPrefersRunningSession(t *testing.T) {
	r := newRunner(Config{})
	now := time.Now()
	active := api.RunSummary{ID: "live", Session: "named", Status: model.StatusOpen, Created: now, Tasks: map[model.TaskState]int{model.StateRunning: 2}}
	queued := api.RunSummary{ID: "queued", Status: model.StatusOpen, Created: now.Add(time.Minute), Tasks: map[model.TaskState]int{model.StatePending: 1}}
	idle := api.RunSummary{ID: "other", Status: model.StatusOpen, Created: now.Add(2 * time.Minute), Tasks: map[model.TaskState]int{model.StateDone: 3}}
	r.applyRuns([]api.RunSummary{idle, queued, active})
	if r.activeID != "live" || r.runs[0].ID != active.ID {
		t.Fatalf("running session lost to newer inactive work: selected %q, first %q", r.activeID, r.runs[0].ID)
	}
	press(r, 'r')
	frame := Render(r.snapshot(now), r.cfg.Options, 100, 24)
	if !strings.Contains(frame, "All sessions") || !strings.Contains(frame, "named") {
		t.Fatal(frame)
	}
	press(r, keyDown)
	press(r, '\r')
	if r.activeID != "queued" {
		t.Fatalf("selected %q", r.activeID)
	}
	r.applyRuns([]api.RunSummary{active, queued})
	if r.activeID != "queued" {
		t.Fatal("manual selection was lost")
	}
	press(r, '0')
	if r.activeID != "live" {
		t.Fatal("did not resume active session")
	}
}

func TestEmptySessionNamesFilter(t *testing.T) {
	r := newRunner(Config{Session: "missing"})
	for _, choice := range []runChoice{followRun, browseRuns} {
		r.choice = choice
		frame := Render(r.snapshot(time.Now()), r.cfg.Options, 80, 12)
		if !strings.Contains(frame, "missing") || !strings.Contains(frame, "--all") {
			t.Error("empty session should show its filter and how to clear it")
		}
	}
}

func TestAutomaticSelectionAfterRunIsPruned(t *testing.T) {
	r := newRunner(Config{})
	r.activeID = "pruned"
	r.page = gridSnapshot(2).Page
	r.errText = "not found"
	other := api.RunSummary{ID: "completed", Status: model.StatusClosed}
	r.applyRuns([]api.RunSummary{other})
	if r.activeID != "completed" || r.page != nil || r.errText != "" {
		t.Fatalf("stale selection %q after pruning", r.activeID)
	}
	r.applyRuns(nil)
	if r.activeID != "" {
		t.Fatal("emptied server retained stale selection")
	}
	r.choice = fixedRun
	r.activeID = "manual"
	r.applyRuns(nil)
	if r.activeID != "manual" {
		t.Fatal("automatic refresh cleared manual selection")
	}
}
