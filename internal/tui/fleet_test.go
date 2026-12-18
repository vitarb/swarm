package tui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func fleetSample() Snapshot {
	// This run only uses alpha. Beta has two busy slots in another run.
	s := parallelRun(1)
	s.Nodes[0].Attempts, s.Nodes[0].Waiting = 2, 1
	s.Nodes[1].Attempts = 2
	s.Nodes[0].Host.GPUs = []api.GPUUsage{{Name: "RTX A6000", Utilization: new(42), MemUsedMiB: 2048, MemTotalMiB: 49152}}
	s.Nodes[1].Host.GPUs = []api.GPUUsage{{Name: "Radeon RX 7900 XT", Utilization: new(93), MemUsedMiB: 19660, MemTotalMiB: 20480}, {Index: 1, Name: "Small GPU", MemTotalMiB: 512}}
	return s
}

func TestFleetReturnsToSameView(t *testing.T) {
	s := fleetSample()
	s.Page = parallelRun(2).Page
	r := newRunner(Config{})
	r.nodes, r.page, r.streams = s.Nodes, s.Page, s.Streams
	r.activeID = s.Page.Run.ID
	r.runs = []api.RunSummary{{ID: "grid"}}
	draw := func() string { return sgr.ReplaceAllString(Render(r.snapshot(s.Now), Options{}, 80, 24), "") }
	for _, k := range []key{0, 'g', 'l', 27, 27} {
		if k != 0 {
			press(r, k)
		}
		before := draw()
		press(r, 'f')
		title := "SWARM HOSTS"
		if r.choice == browseRuns {
			title = "SWARM FLEET"
		}
		if got := draw(); !strings.Contains(got, title) || !strings.Contains(got, "RTX A6000") || !strings.Contains(got, "3 free") {
			t.Fatalf("fleet missing selected host or capacity:\n%s", got)
		}
		press(r, keyDown)
		if got := draw(); !strings.Contains(got, "Radeon RX 7900 XT") || !strings.Contains(got, "Small GPU") {
			t.Fatalf("second host not inspectable:\n%s", got)
		}
		press(r, '?')
		press(r, 27)
		if !strings.Contains(draw(), "Radeon RX 7900 XT") {
			t.Fatal("help lost the selected host")
		}
		press(r, 27)
		if draw() != before {
			t.Fatalf("escape lost previous view after %v", k)
		}
	}
}

func TestFleetFollowsMachineByIDAndFiltersLiveTiles(t *testing.T) {
	s := parallelRun(4)
	s.Page.Agents[3].Activity.Waiting = true
	r := newRunner(Config{LocalNode: "beta"})
	r.page, r.streams, r.nodes = s.Page, s.Streams, s.Nodes
	r.activeID = s.Page.Run.ID
	frame := func() string { return sgr.ReplaceAllString(Render(r.snapshot(s.Now), Options{}, 132, 36), "") }
	press(r, 'f')
	got := frame()
	if !strings.Contains(got, "2 live on alpha") || !strings.Contains(got, "worker01.go") || !strings.Contains(got, "worker03.go") || strings.Contains(got, "worker02.go") {
		t.Fatalf("live group did not match agent placement: %s", got)
	}
	press(r, 'j')
	slices.Reverse(r.nodes)
	got = frame()
	if !strings.Contains(got, "beta · local") || !strings.Contains(got, "1 live on beta") || !strings.Contains(got, "worker02.go") || strings.Contains(got, "worker01.go") || strings.Contains(got, "worker04") {
		t.Fatalf("selection or waiting filter lost: %s", got)
	}
	press(r, 'F')
	press(r, 27)
	press(r, 'f')
	if got = frame(); !strings.Contains(got, "beta · local") || strings.Contains(got, "THIS RUN") || strings.Contains(got, "worker02") {
		t.Fatalf("browsing runs should open local detail without the previous run: %s", got)
	}
}

func TestFleetHonorsHostReportingBoundaries(t *testing.T) {
	s := fleetSample()
	s.Fleet, s.Picking = true, true
	s.FleetID = "alpha"
	frame := func() string { return sgr.ReplaceAllString(Render(s, Options{}, 140, 36), "") }
	check := func(labels ...string) {
		t.Helper()
		got := frame()
		for _, want := range labels {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in fleet", want)
			}
		}
	}
	check("2/2 ready", "3/6 slots", "3 free", "1 waiting", "6.0/40 cores", "68.0/144.0 GiB", "3 GPUs")
	s.Nodes[0].State = api.NodeDraining
	check("1/2 ready", "3/3 slots", "0 free", "draining", "6.0/40 cores")
	s.Nodes[0].State = api.NodeOffline
	s.Nodes[0].LastSeen = s.Now.Add(-32 * time.Second)
	check("offline", "seen 32s ago", "2/2 slots", "2.0/8 cores", "4.0/16.0 GiB")
	if strings.Contains(frame(), "RTX A6000") || strings.Contains(frame(), "42%") || strings.Contains(frame(), "worker01") {
		t.Error("offline reading reused")
	}
	s.Nodes[0].State = api.NodeReady
	s.Nodes[0].Info.Problems = []string{"missing /home/alpha/tool.conf"}
	s.Nodes[0].Host = nil
	s.Nodes[0].ReservedMiB = 1024
	check("unhealthy", "3/3 slots", "0 free", "No host readings", "CPU 1/2", "RAM 1/2", "1.0 GiB")
	if got := Render(s, Options{Scrub: true}, 128, 30); strings.Contains(got, "alpha") || strings.Contains(got, "beta") || strings.Contains(got, "/home") || !strings.Contains(got, "node-1") {
		t.Error("scrubbing missed a fleet identifier")
	}
	s.Nodes[1].Info.MaxTasks = 0
	check("3/∞", "unlimited")
	s.Nodes[1].State = api.NodeOffline
	s.Nodes[0].State = api.NodeOffline
	check("0/2 ready", "offline", "0 free")
	if strings.Contains(frame(), "∞") {
		t.Error("offline machine contributed unlimited capacity")
	}
}

func TestFleetHidesOldReadingsDuringFailedPoll(t *testing.T) {
	s := fleetSample()
	replies := make(chan []api.NodeView, 3)
	replies <- s.Nodes
	replies <- nil
	replies <- s.Nodes[:1]
	close(replies)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/nodes" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if nodes := <-replies; nodes != nil {
			_ = json.NewEncoder(w).Encode(nodes)
		} else {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	apiClient, err := api.New(srv.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	r := newRunner(Config{API: apiClient})
	r.choice = browseRuns
	press(r, 'f')
	refresh := func() string {
		r.refreshNodes(t.Context(), make(chan struct{}, 1))
		return Render(r.snapshot(s.Now), Options{}, 120, 24)
	}
	if got := refresh(); !strings.Contains(got, "3/6 slots") || !strings.Contains(got, "93%") {
		t.Fatal("no first fleet sample")
	}
	if got := refresh(); !strings.Contains(got, "Stale") || strings.Contains(got, "93%") || strings.Contains(got, "3/6") {
		t.Fatal("old fleet still visible")
	}
	if got := refresh(); !strings.Contains(got, "1/4 slots") || strings.Contains(got, "beta") || strings.Contains(got, "Stale") {
		t.Fatal("recovery did not replace fleet")
	}
}

func TestFleetPagingAndSize(t *testing.T) {
	s := fleetSample()
	gpu := s.Nodes[0].Host.GPUs[0]
	gpu.Name = "accelerator\033[2J\n"
	s.Nodes[0].Host.GPUs = []api.GPUUsage{gpu, gpu, gpu}
	s.Fleet, s.Picking = true, true
	for _, size := range [][2]int{{1, 1}, {2, 3}, {10, 12}, {28, 8}, {35, 16}, {70, 24}, {80, 24}, {107, 14}, {108, 15}, {132, 33}, {168, 48}} {
		w, h := size[0], size[1]
		out := Render(s, Options{}, w, h)
		lines := strings.Split(strings.TrimPrefix(out, "\033[H"), "\n")
		if len(lines) != h || strings.Contains(out, "\033[2J") {
			t.Fatalf("invalid frame %v", size)
		}
		for i, line := range lines {
			if got := visibleLen(line); got != w {
				t.Fatalf("%v row %d has %d cells", size, i, got)
			}
		}
	}
	for h := 1; h <= 9; h++ {
		lines := hardwareLines(s, Scrubber{}, 35, h)
		if len(lines) > h {
			t.Errorf("height %d gave %d lines", h, len(lines))
		}
		for _, ln := range lines {
			if visibleLen(ln) > 35 {
				t.Errorf("wide 35-column row: %s", ln)
			}
		}
		if h == 5 && !strings.Contains(strings.Join(lines, "\n"), "+2") {
			t.Error("silently omitted two GPUs")
		}
	}
	r := newRunner(Config{})
	r.choice = browseRuns
	for i := range 30 {
		n := api.NodeView{State: api.NodeReady}
		n.ID = model.NodeID(fmt.Sprintf("machine-%02d", i))
		r.nodes = append(r.nodes, n)
	}
	step := func(k key) string {
		r.handleKey(k, r.snapshot(s.Now), 80, 24)
		return sgr.ReplaceAllString(Render(r.snapshot(s.Now), Options{}, 80, 24), "")
	}
	seen := map[string]bool{}
	frame := step('f')
	for range len(r.nodes) {
		for _, n := range r.nodes {
			if strings.Contains(frame, string(n.ID)) {
				seen[string(n.ID)] = true
			}
		}
		if r.fleetID == string(r.nodes[len(r.nodes)-1].ID) {
			break
		}
		frame = step(keyPgDown)
	}
	if len(seen) != len(r.nodes) || !strings.Contains(frame, "› "+r.fleetID) {
		t.Errorf("fleet paging showed %d/%d nodes", len(seen), len(r.nodes))
	}
}

func TestFleetPartialHostAndEmptyState(t *testing.T) {
	s := fleetSample()
	s.Fleet, s.Picking = true, true
	s.Nodes[1].Host.CPUCores = 0
	s.Nodes[1].Host.GPUs[0].Utilization = nil
	got := sgr.ReplaceAllString(Render(s, Options{}, 120, 28), "")
	if !strings.Contains(got, "CPU 1/2") || !strings.Contains(got, "68.0/144.0 GiB") || strings.Contains(got, "93%") {
		t.Error("missing CPU or GPU load should not invalidate memory or look idle")
	}
	s.Nodes = nil
	got = Render(s, Options{}, 80, 24)
	if !strings.Contains(got, "No machines") || strings.Contains(got, "0/0") {
		t.Fatal("empty fleet misreported capacity")
	}
	r := newRunner(Config{Options: Options{PanesOnly: true}})
	press(r, 'f')
	if r.fleet {
		t.Error("panes-only mode cannot sample machines")
	}
}

func TestCompactFleetKeepsDevicesAndAgentStatus(t *testing.T) {
	s := parallelRun(4)
	s.SelectedID = "worker02"
	for i := range s.Nodes {
		s.Nodes[i].Host.GPUs = []api.GPUUsage{
			{Index: 1, Name: "Main", MemTotalMiB: 20480, Utilization: new(95)},
			{Index: 0, Name: "Other", MemTotalMiB: 512, Utilization: new(4)},
		}
	}
	got := sgr.ReplaceAllString(Render(s, Options{}, 80, 24), "")
	if !strings.Contains(got, "@beta") || strings.Contains(got, "› beta") || !strings.Contains(got, "95% VRAM") || !strings.Contains(got, "free slots") {
		t.Errorf("compact host marker or units missing: %s", got)
	}
	s.Fleet = true
	got = sgr.ReplaceAllString(Render(s, Options{}, 80, 24), "")
	top, agents, ok := strings.Cut(got, "THIS RUN")
	if !ok || strings.Count(top, "4% VRAM") < 2 || !strings.Contains(top, "› beta") || !strings.Contains(agents, "test worker02") || !strings.Contains(agents, "test worker04") || strings.Contains(agents, "worker01") {
		t.Fatalf("lost devices or live agent status at 80x24: %s", got)
	}
}

func TestFleetKeepsHostAndAgentsWithManyProblems(t *testing.T) {
	s := fleetSample()
	s.Fleet = true
	for i := 0; i < 30; i++ {
		s.Nodes[0].Info.Problems = append(s.Nodes[0].Info.Problems, fmt.Sprintf("problem %d", i))
	}
	out := Render(s, Options{}, 80, 24)
	for _, want := range []string{"problem 0", "more", "4.0/32 cores", "THIS RUN", "worker01"} {
		if !strings.Contains(out, want) {
			t.Errorf("host problems hid %q", want)
		}
	}
	s.Fleet = false
	s.Nodes[0].Info.Problems = nil
	if out = Render(s, Options{}, 80, 14); !strings.Contains(out, "GPU") {
		t.Error("hidden GPUs uncounted in short overview")
	}
}

func TestPanesOnlyHelpSkipsResourceControls(t *testing.T) {
	r := newRunner(Config{Options: Options{PanesOnly: true}})
	press(r, '?')
	frame := Render(r.snapshot(time.Now()), r.cfg.Options, 90, 24)
	if !strings.Contains(frame, "SWARM HELP") || strings.Contains(frame, "Fleet") || strings.Contains(frame, "sidebar") {
		t.Error("unavailable controls advertised in panes-only help")
	}
}

func TestModelLineOnSelectedHost(t *testing.T) {
	s := fleetSample()
	s.Picking, s.Fleet, s.FleetID = true, true, "alpha"
	s.Nodes[0].Inference = []api.InferenceModel{
		{Model: "local/qwen", State: api.ModelSleeping, Summary: true},
		{Model: "local/large", State: api.ModelReady, Busy: 1, Slots: 2},
	}
	draw := func() string { return sgr.ReplaceAllString(Render(s, Options{}, 130, 28), "") }
	got := draw()
	for _, want := range []string{"large", "1/2 slots busy", "RTX A6000", "WHOLE HOST"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	s.Nodes[0].Inference[1].Busy = -1
	if got := draw(); !strings.Contains(got, "2 slots, usage unknown") {
		t.Fatal(got)
	}
	s.Nodes[0].Inference[1].State = api.ModelOffline
	got = draw()
	if !strings.Contains(got, "qwen  sleeping") || strings.Contains(got, "1/2 slots busy") {
		t.Fatal(got)
	}
	s.NodesStale = true
	if strings.Contains(draw(), "qwen") {
		t.Fatal("stale model shown")
	}
}

func TestRunHardwareTracksSelectedPiWithoutMovingMeters(t *testing.T) {
	s := parallelRun(3)
	s.Page.Agents[0].Harness, s.Page.Agents[0].Model = "pi", "local/lite"
	s.Page.Agents[2].Harness, s.Page.Agents[2].Model = "pi", "qwen4"
	s.Nodes[0].Inference = []api.InferenceModel{
		{Model: "local/summary", Summary: true, State: api.ModelReady, Slots: 8},
		{Model: "local/lite", State: api.ModelLoading},
		{Model: "local/qwen4", State: api.ModelReady, Slots: 2, Busy: 2, Queued: 3},
	}
	for i := range s.Nodes {
		s.Nodes[i].Host.GPUs = []api.GPUUsage{
			{Index: 0, MemTotalMiB: 8192, Utilization: new(65)},
			{Index: 1, MemTotalMiB: 2048, Utilization: new(2)},
		}
	}
	s.SelectedID = "worker03"
	for _, w := range []int{35, 48, 64, 78} {
		draw := func() []string {
			ls := hardwareLines(s, Scrubber{}, w, 7)
			for i, row := range ls {
				if visibleLen(row) > w {
					t.Fatalf("width %d row %d overflow: %q", w, i, row)
				}
				ls[i] = sgr.ReplaceAllString(row, "")
			}
			return ls
		}
		lines := draw()
		body := strings.Join(lines, "\n")
		for _, word := range []string{"HARDWARE", "qwen4", "2/2 req", "3 queued", "2/4 slots", "CPU", "RAM"} {
			if !strings.Contains(body, word) {
				t.Fatalf("missing %q at %d cols\n%s", word, w, body)
			}
		}
		if len(lines) != 7 || strings.Count(body, "VRAM") != 4 || strings.Contains(body, "summary") {
			t.Fatal(body)
		}
		m := &s.Nodes[0].Inference[2]
		m.Busy, m.Queued = -1, 0
		unknown := draw()
		if !strings.Contains(unknown[0], "?/2 req") || !slices.Equal(lines[1:], unknown[1:]) {
			t.Fatalf("unknown usage changed host rows: %v", unknown)
		}
		m.Busy, m.Queued = 2, 3
		s.SelectedID = "worker01"
		loading := draw()
		if !strings.Contains(loading[0], "lite") || !strings.Contains(loading[0], "loading") || !slices.Equal(lines[1:], loading[1:]) {
			t.Fatalf("selection changed host rows: %v", loading)
		}
		s.SelectedID = "worker03"
	}
}

func TestFleetShowsExecutingModelInsteadOfSummaryDefault(t *testing.T) {
	s := parallelRun(3)
	s.Fleet, s.FleetID = true, "alpha"
	s.Page.Agents[0].Harness, s.Page.Agents[0].Model = "pi", "local/stopped"
	s.Page.Agents[0].Activity.Waiting = true
	s.Page.Agents[1].Harness, s.Page.Agents[1].Model = "pi", "local/other"
	s.Page.Agents[2].Harness, s.Page.Agents[2].Model = "pi", "local/audit"
	s.Nodes[0].Inference = []api.InferenceModel{
		{Model: "local/summary", Summary: true, State: api.ModelReady, Slots: 8},
		{Model: "local/audit", State: api.ModelReady, Slots: 2, Busy: 2, Queued: 1},
		{Model: "local/stopped", State: api.ModelReady, Slots: 5},
	}
	s.Nodes[0].Info.Harnesses = map[string]api.HarnessStatus{"pi": {Ready: true}}
	s.Nodes[0].Host.GPUs = []api.GPUUsage{{Index: 0, MemTotalMiB: 8192, Utilization: new(65)}, {Index: 1, MemTotalMiB: 2048, Utilization: new(2)}}
	s.SelectedID = "worker01"
	for _, size := range [][2]int{{80, 24}, {128, 36}} {
		screen := sgr.ReplaceAllString(Render(s, Options{}, size[0], size[1]), "")
		detail, _, _ := strings.Cut(screen, "THIS RUN")
		if !strings.Contains(detail, "audit") || !strings.Contains(detail, "1 queued") || strings.Contains(detail, "summary") || strings.Contains(detail, "stopped") {
			t.Fatalf("wrong selected model in %v:\n%s", size, detail)
		}
	}
	s.Picking = true
	if got := s.fleetModel(s.Nodes[0]); got.Model != "local/summary" {
		t.Errorf("picker used previous run: %+v", got)
	}
}

func TestRunModelScopeAndUnknownReadings(t *testing.T) {
	s := parallelRun(2)
	s.Nodes[0].Inference = []api.InferenceModel{{Model: "local/lite", State: api.ModelReady, Slots: 2}}
	s.Nodes[1].Inference = []api.InferenceModel{{Model: "local/lite", State: api.ModelReady, Slots: 8, Busy: 7}}
	r := &s.Page.Agents[0]
	r.Harness, r.Model = "pi", "local/lite"
	draw := func() string {
		return sgr.ReplaceAllString(hardwareLines(s, Scrubber{}, 44, 7)[0], "")
	}
	if got := draw(); !strings.Contains(got, "0/2 req") || strings.Contains(got, "7/8") {
		t.Fatal(got)
	}
	s.Nodes[0].Inference[0].Slots = 0
	if got := draw(); !strings.Contains(got, "req unknown") {
		t.Fatal(got)
	}
	s.Nodes[0].Inference = nil
	if got := draw(); !strings.Contains(got, "req unknown") {
		t.Fatal(got)
	}
	for _, state := range []string{api.ModelSleeping, api.ModelOffline} {
		s.Nodes[0].Inference = []api.InferenceModel{{Model: "local/lite", State: state}}
		if got := draw(); !strings.Contains(got, state) || strings.Contains(got, "0/") {
			t.Fatal(got)
		}
	}
	for _, condition := range []string{"offline", "stale", "other harness", "waiting", "lost", "settled"} {
		s.Nodes[0].State = api.NodeReady
		s.NodesStale = false
		r.Harness, r.Activity.Waiting, r.Attempts[0].Lost, r.Settled = "pi", false, false, false
		switch condition {
		case "offline":
			s.Nodes[0].State = api.NodeOffline
		case "stale":
			s.NodesStale = true
		case "other harness":
			r.Harness = "codex"
		case "waiting":
			r.Activity.Waiting = true
		case "lost":
			r.Attempts[0].Lost = true
		case "settled":
			r.Settled = true
		}
		if got := draw(); strings.Contains(got, "lite") || strings.Contains(got, "req") {
			t.Errorf("%s: %s", condition, got)
		}
	}
}

func TestFleetRunHostWindow(t *testing.T) {
	s := parallelRun(16)
	s.Nodes = nil
	for i := range s.Page.Agents {
		node := fmt.Sprintf("host-%02d", i)
		s.Nodes = append(s.Nodes, api.NodeView{ID: model.NodeID(node), State: api.NodeReady})
		s.Page.Agents[i].Node = node
	}
	r := newRunner(Config{RunID: s.Page.Run.ID})
	r.nodes, r.page = s.Nodes, s.Page
	step := func(k key) string {
		r.handleKey(k, r.snapshot(s.Now), 132, 14)
		return sgr.ReplaceAllString(Render(r.snapshot(s.Now), Options{}, 132, 14), "")
	}
	first := step('f')
	next := step(keyPgDown)
	nextHost := r.fleetID
	if nextHost == "host-00" || !strings.Contains(next, "› "+nextHost) {
		t.Errorf("page down selection hidden:\n%s", next)
	}
	last := step(keyEnd)
	if !strings.Contains(last, "› host-15") || !strings.Contains(last, "THIS RUN") {
		t.Errorf("last machine or run hidden:\n%s", last)
	}
	for _, n := range s.Nodes {
		if string(n.ID) == nextHost {
			break
		}
		if !strings.Contains(first+next, string(n.ID)) {
			t.Fatalf("paging skipped %s", n.ID)
		}
	}
}

func TestHardwareSlotPipsRespectWidth(t *testing.T) {
	s := fleetSample()
	wide := sgr.ReplaceAllString(strings.Join(hardwareLines(s, Scrubber{}, 68, 7), "\n"), "")
	if !strings.Contains(wide, "▪▫▫▫") {
		t.Errorf("expected alpha slot pips ▪▫▫▫ (1 busy of 4) in wide hardware strip:\n%s", wide)
	}
	if !strings.Contains(wide, "▪▪") {
		t.Errorf("expected beta slot pips ▪▪ (2 busy of 2) in wide hardware strip:\n%s", wide)
	}
	for _, w := range []int{35, 48, 68} {
		for _, line := range hardwareLines(s, Scrubber{}, w, 7) {
			if visibleLen(line) > w {
				t.Errorf("hardware line overflowed width %d (%d): %s", w, visibleLen(line), line)
			}
		}
	}
}
