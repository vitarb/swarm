package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func TestRunHardwareExcludesOtherRunsAndKeepsFleetInRuns(t *testing.T) {
	s := fleetSample()
	frame := func() string { return sgr.ReplaceAllString(Render(s, Options{}, 80, 24), "") }
	for _, label := range []string{"alpha", "1/4", "1 waiting", "42%", "LIVE AGENTS"} {
		if !strings.Contains(frame(), label) {
			t.Errorf("missing %q beside the live tiles", label)
		}
	}
	for _, mode := range []string{"run", "grid", "agent"} {
		s.HideSidebar = mode == "grid"
		s.PinnedID = ""
		if mode == "agent" {
			s.PinnedID = "worker01"
		}
		header, _, _ := strings.Cut(frame(), "\n")
		if !strings.Contains(header, "[f] Host") || !strings.Contains(header, "1 running") {
			t.Errorf("%s header lost its run context: %s", mode, header)
		}
		for _, detail := range []bool{false, true} {
			s.Fleet = detail
			got := frame()
			for _, label := range []string{"beta", "2/2 slots", "93%", "19.2/20.0 GiB", "3/6", "All runs", "ALL HOSTS"} {
				if strings.Contains(got, label) {
					t.Errorf("%s (detail %t) leaked unrelated %q", mode, s.Fleet, label)
				}
			}
			if s.Fleet && (!strings.Contains(got, "RTX A6000") || !strings.Contains(got, "1/4 slots")) {
				t.Errorf("run detail lost the active machine")
			}
		}
		s.Fleet = false
	}
	s.Picking, s.PinnedID = true, ""
	if !strings.Contains(frame(), "[f] Fleet 3/6") {
		t.Errorf("missing global occupancy on Runs")
	}
	s.Fleet = true
	got := frame()
	for _, label := range []string{"alpha", "beta", "1/4", "2/2", "1 waiting", "42%", "93%", "19.2/20.0 GiB"} {
		if !strings.Contains(got, label) {
			t.Errorf("fleet missing %q", label)
		}
	}
}

func TestIdleRunsNeverOpenLiveHardware(t *testing.T) {
	for _, state := range []string{"done", "failed", "closed", "pending", "waiting", "question", "lost", "unplaced"} {
		t.Run(state, func(t *testing.T) {
			s := fleetSample()
			row := &s.Page.Agents[0]
			switch state {
			case "closed":
				s.Page.Run.Status = string(model.StatusClosed)
			case "waiting":
				row.Activity.Waiting = true
			case "question":
				row.Attention = "question"
			case "lost":
				row.Attempts[0].Lost = true
				row.Attempts[0].LostAt = s.Now
			case "unplaced":
				row.Node, row.Attempts[0].Node = "", ""
			default:
				row.State, row.Settled = state, state != "pending"
			}
			r := newRunner(Config{RunID: s.Page.Run.ID})
			r.page, r.nodes = s.Page, s.Nodes
			for _, stale := range []bool{false, true} {
				r.nodesStale = stale
				press(r, 'f')
				if r.fleet {
					t.Error("f opened live hardware")
				}
				for _, w := range []int{70, 80, 160} {
					out := Render(r.snapshot(s.Now), Options{}, w, 30)
					for _, banned := range []string{"[f]", "HARDWARE", "Stale", "RTX A6000", "VRAM", "93%", "slots", "2 nodes"} {
						if strings.Contains(out, banned) {
							t.Errorf("width %d leaked %q on %s", w, banned, state)
						}
					}
					if state == "done" && !strings.Contains(out, "@alpha") {
						t.Errorf("width %d lost historical placement", w)
					}
				}
			}
		})
	}
}

func TestHostScopeSurvivesBriefGapsOnlyInSameRun(t *testing.T) {
	s := fleetSample()
	r := newRunner(Config{RunID: s.Page.Run.ID})
	r.page, r.nodes = s.Page, s.Nodes
	row := &r.page.Agents[0]
	row.Activity.Quiet = 600
	hasHardware := func(offset time.Duration) bool {
		snap := r.snapshot(s.Now.Add(offset))
		out := Render(snap, Options{}, 120, 30)
		return strings.Contains(out, "HARDWARE") || strings.Contains(out, "SWARM HOSTS")
	}
	if !hasHardware(0) {
		t.Fatal("quiet worker treated as idle")
	}
	row.Activity.Waiting = true
	if !hasHardware(time.Second) || !hasHardware(2*time.Second) {
		t.Error("collapsed during a brief gap")
	}
	row.Activity.Waiting = false
	if !hasHardware(3 * time.Second) {
		t.Fatal("worker did not resume")
	}
	r.handleKey('f', r.snapshot(s.Now.Add(3*time.Second)), 120, 30)
	row.Activity.Waiting = true
	if !hasHardware(4*time.Second) || !hasHardware(6*time.Second) || hasHardware(8*time.Second) || r.fleet {
		t.Error("repaints extended the idle grace or left host details open")
	}
	row.Activity.Waiting = false
	if !hasHardware(9*time.Second) || r.fleet {
		t.Error("resumed work should open in the run view")
	}
	row.State, row.Settled = "done", true
	if hasHardware(9 * time.Second) {
		t.Error("settlement should collapse immediately")
	}
	row.State, row.Settled = "running", false
	if !hasHardware(10 * time.Second) {
		t.Fatal("new work in an open run did not restore hardware")
	}
	r.switchRunLocked("other")
	r.page = gridSnapshot(1).Page
	r.page.Agents[0].Activity.Waiting = true
	if hasHardware(10 * time.Second) {
		t.Error("grace crossed into a different run")
	}
}

func TestMachineRowsStableThroughPollingAndDispatchGaps(t *testing.T) {
	s := fleetSample()
	s.Page = parallelRun(2).Page
	r := newRunner(Config{RunID: s.Page.Run.ID})
	r.page = s.Page
	positions := func(offset time.Duration) []int {
		frame := sgr.ReplaceAllString(Render(r.snapshot(s.Now.Add(offset)), Options{}, 134, 34), "")
		lines := strings.Split(frame, "\n")
		var positions []int
		for _, name := range []string{"worker01", "worker02", "HARDWARE"} {
			positions = append(positions, slices.IndexFunc(lines, func(line string) bool { return strings.Contains(truncPlain(line, 50), name) }))
		}
		return positions
	}
	first := positions(0)
	if first[2] < 0 || !r.nodesOn {
		t.Fatal("did not reserve rows while waiting for the first poll")
	}
	if out := Render(r.snapshot(s.Now), Options{}, 134, 34); strings.Contains(out, "free slots") || !strings.Contains(out, "awaiting reading") {
		t.Error("unknown machines were counted as measured")
	}
	r.nodes = s.Nodes
	slices.Reverse(r.nodes)
	if !slices.Equal(first, positions(time.Second)) {
		t.Error("the first poll moved the timeline")
	}
	snap := r.snapshot(s.Now.Add(time.Second))
	got := snap.visibleNodes()
	if len(got) != 2 || got[0].ID != "alpha" || got[1].ID != "beta" {
		t.Fatal("report order displaced the host rows")
	}
	r.nodes[0].Host = nil
	if !slices.Equal(first, positions(2*time.Second)) {
		t.Error("a missing GPU report moved the timeline")
	}
	r.nodesStale = true
	if !slices.Equal(first, positions(3*time.Second)) {
		t.Error("a failed poll moved the timeline")
	}
	r.nodesStale = false
	r.page.Agents[1].Activity.Waiting = true
	if !slices.Equal(first, positions(4*time.Second)) || !slices.Equal(first, positions(5*time.Second)) {
		t.Error("a brief handoff on one worker moved the panel")
	}
	last := r.snapshot(s.Now.Add(8 * time.Second)).visibleNodes()
	if len(last) != 1 || last[0].ID != "alpha" {
		t.Error("kept monitoring a waiting host while another kept working")
	}
	if !slices.Equal(first, positions(8*time.Second)) {
		t.Error("the panel moved on transition to one host")
	}
}

func checkView(version uint64, done bool) *api.RunView {
	v := fakeView(version, fakeAgent{"build", model.StateDone, "a1", true}, fakeAgent{"lint", model.StateRunning, "c2", done})
	v.Run.Spec.Checks = []model.CheckSpec{{Name: "lint", Required: true}}
	v.Run.Spec.Goal = "Checked on beta"
	v.Run.Tasks["build"].Attempts[0].Node = "alpha"
	c := v.Run.Tasks["lint"]
	c.Spec.Kind, c.Spec.Check, c.Spec.From = model.KindCheck, "lint", []model.TaskID{"build"}
	c.Attempts[0].Node = "beta"
	if done {
		c.State = model.StateDone
	}
	v.Run = v.Run.Fork() // Index the hand-built check like a replayed run.
	return v
}

func TestOnlyCurrentChecksContributeHosts(t *testing.T) {
	view := checkView(1, false)
	check := view.Run.Tasks["lint"]
	a := check.Current()
	check.Attempts = []*model.Attempt{{ID: "c1", Node: "old", Lost: &model.Mark{}}, a}
	view.Live = map[model.AttemptID]api.Live{"c1": {Node: "old"}}
	s := fleetSample()
	p := ui.Project(view, s.Now)
	r := newRunner(Config{RunID: p.Run.ID})
	r.nodes, r.page = s.Nodes, &p
	snap := r.snapshot(s.Now)
	if nodes := snap.visibleNodes(); len(nodes) != 1 || nodes[0].ID != "beta" {
		t.Fatal("wrong placement for running check")
	}
	out := Render(snap, Options{}, 134, 34)
	if !strings.Contains(out, "93%") || strings.Contains(out, "42%") {
		t.Error("agent's former machine shown instead of its check host")
	}
	a.Lost = &model.Mark{}
	p = ui.Project(view, s.Now)
	if len(activeHosts(&p)) != 0 {
		t.Error("lost check still considered active")
	}
}

func TestPanesOnlyDoesNotCreateHardwareWhenTilesDisappear(t *testing.T) {
	s := fleetSample()
	r := newRunner(Config{Options: Options{PanesOnly: true}})
	r.page = s.Page
	r.snapshot(s.Now)
	r.page.Agents[0].Activity.Waiting = true
	for _, check := range []bool{false, true} {
		if check {
			r.page.Agents[0].Checks = []ui.CheckRow{{Node: "beta"}}
			r.page.Agents[0].State = "done"
		}
		snap := r.snapshot(s.Now.Add(time.Second))
		for _, frame := range []Snapshot{snap, s} {
			body := Render(frame, r.cfg.Options, 80, 24)
			if strings.Contains(body, "HARDWARE") || strings.Contains(body, "awaiting reading") || r.nodesOn {
				t.Error("panes-only mode showed unavailable hardware")
			}
		}
	}
}

func TestRunWatchFailureExpiresHostsAndRecovers(t *testing.T) {
	s := fleetSample()
	r := newRunner(Config{RunID: s.Page.Run.ID})
	r.page, r.nodes = s.Page, s.Nodes
	r.handleKey('f', r.snapshot(s.Now), 120, 35)
	r.errText = "connection lost"
	if !r.snapshot(s.Now).Fleet {
		t.Fatal("brief disconnect discarded the view")
	}
	idle := r.snapshot(s.Now.Add(idleGrace))
	out := Render(idle, Options{}, 120, 35)
	if r.nodesOn || idle.Fleet || strings.Contains(out, "HARDWARE") || !strings.Contains(out, "! stale") {
		t.Error("lost watch kept presenting live hardware for stale placements")
	}
	r.errText = ""
	snap := r.snapshot(s.Now.Add(2 * idleGrace))
	if !r.nodesOn || len(snap.visibleNodes()) != 1 || !strings.Contains(Render(snap, Options{}, 120, 35), "awaiting reading") {
		t.Error("watch recovery did not request a fresh reading")
	}
}

func TestNodePollingFollowsLifecycleAndPreservesScrubbing(t *testing.T) {
	f := newFakeSwarm(checkView(1, true))
	mux := http.NewServeMux()
	mux.Handle("/", f.handler(t))
	poll := make(chan struct{}, 10)
	nodes := fleetSample().Nodes
	mux.HandleFunc("GET /v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		poll <- struct{}{}
		_ = json.NewEncoder(w).Encode(nodes)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client, err := api.New(srv.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var output lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{API: client, RunID: "r-1", Out: &output, Options: Options{Scrub: true}})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	last := func() string {
		out := output.String()
		return out[max(0, strings.LastIndex(out, "\x1b[H")):]
	}
	await := func(want string) {
		t.Helper()
		if !waitFor(5*time.Second, func() bool { return strings.Contains(last(), want) }) {
			t.Fatalf("did not see %q: %s", want, last())
		}
	}
	await("1 settled")
	if len(poll) != 0 || !strings.Contains(last(), "Checked on node-2") {
		t.Error("opened a settled run with live metrics or an exposed check host")
	}
	f.bump(checkView(2, false))
	await("93%")
	if strings.Contains(last(), "42%") || !strings.Contains(last(), "node-2") {
		t.Error("polled agent host instead of the running check host")
	}
	<-poll
	f.bump(checkView(3, true))
	await("1 settled")
	if strings.Contains(last(), "HARDWARE") || !strings.Contains(last(), "Checked on node-2") {
		t.Error("the completed check lost its alias or kept showing hardware")
	}
	select {
	case <-poll:
		t.Error("polled nodes while idle")
	case <-time.After(nodesInterval + watchBackoff):
	}
	f.bump(checkView(4, false))
	await("93%")
	if strings.Contains(output.String(), "beta") {
		t.Error("unmasked check-only host")
	}
}
