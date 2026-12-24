package httpapi

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
	"github.com/vitarb/swarm/internal/ui"
)

// The default smoke test uses a deterministic clock. With -scale-soak, the
// loopback endpoint also serves the real dashboard and swarm top for the
// duration of each scenario. No harness processes or provider calls.
//
// go test -v -count=1 -timeout=15m ./internal/server/httpapi -run '^TestMonitorLoad$/^1x2000$' -args -scale-soak=10m
var scaleSoak = flag.Duration("scale-soak", 0, "wall time per TestMonitorLoad scenario (e.g. 10m)")

func TestMonitorLoad(t *testing.T) {
	if *scaleSoak < 0 || *scaleSoak%time.Second != 0 {
		t.Fatal("-scale-soak must be a non-negative whole number of seconds")
	}
	for _, tc := range []struct{ runs, agents int }{{1, 40}, {1, 2000}, {50, 40}, {1, 5000}} {
		if *scaleSoak == 0 && tc.runs*tc.agents > 40 {
			continue
		}
		t.Run(fmt.Sprintf("%dx%d", tc.runs, tc.agents), func(t *testing.T) {
			monitorLoad(t, tc.runs, tc.agents)
		})
	}
}

// Replay a running cluster from the durable event store so setup doesn't
// benchmark sequential submission of thousands of start RPCs. Leave one task
// pending for the scheduler to assign over the real node protocol.
func seedMonitor(t *testing.T, e *env, runs, agents int) (*fakeNode, model.RunID) {
	const node = "sim"
	prompt, err := e.lead.Upload(e.ctx, strings.NewReader("Synthetic load fixture"))
	if err != nil {
		t.Fatal(err)
	}
	spec := testSpec()
	spec.Policy.MaxTasks, spec.Policy.MaxParallel = agents, agents
	info := nodeInfo(float64(runs*agents), runs*agents, nil)
	info.MemoryMiB = runs * agents * spec.Defaults.Resources.MemoryMiB
	n := e.node(node, info)
	const first = model.RunID("load-000")
	for i := range runs {
		id := model.RunID(fmt.Sprintf("load-%03d", i))
		spec.Goal = fmt.Sprintf("Synthetic workers · %03d", i)
		var events []model.Event
		add := func(actor string, b model.Body) uint64 {
			seq := uint64(len(events) + 1)
			events = append(events, model.Event{Seq: seq, Time: e.clock.Now(), Actor: actor, Body: b})
			return seq
		}
		add(model.ActorLead, &model.RunCreated{Run: id, Spec: spec, Base: e.base})
		for j := range agents {
			taskID := model.TaskID(fmt.Sprintf("worker-%04d", j))
			ts := model.ResolveTask(&spec, model.TaskSpec{ID: taskID, Title: fmt.Sprintf("Process partition %04d", j), Track: fmt.Sprintf("track-%02d", j/100), Prompt: prompt})
			rev := add(model.ActorLead, &model.TaskDeclared{Spec: ts})
			if i == 0 && j == agents-1 {
				continue
			}
			a := model.AttemptID(fmt.Sprintf("%s-%d", id, j+1))
			add(model.ActorSystem, &model.AttemptCreated{Attempt: a, Task: taskID, Cause: model.CauseInitial, SpecRev: rev})
			add(model.ActorSystem, &model.AttemptPlaced{Attempt: a, Node: node, Epoch: info.Epoch})
			add(model.ActorNode(node), &model.AttemptStarted{Attempt: a, StartTree: e.base.Tree})
			n.order = append(n.order, a)
			n.held[a] = api.AttemptReport{Attempt: a, Stage: api.StageRunning, Progress: api.Progress{Phase: "thinking", LastAction: "Inspect dependencies", MemoryMiB: 256, PeakMemoryMiB: 256}}
		}
		if _, _, err := e.srv.events.AppendBatch(id, events); err != nil {
			t.Fatal(err)
		}
	}
	e.restart()
	n.c = e.lead
	n.register()
	a := n.assignment()
	n.start(a.Attempt, a.Base.Tree)
	n.poll(0)
	if _, err := e.lead.PostMessage(e.ctx, first, api.MessageRequest{To: model.AddrBoard, Kind: model.MsgFinding, Body: "Synthetic load scenario"}); err != nil {
		t.Fatal(err)
	}
	e.srv.SetUI(ui.Handler(e.lead, ui.Options{Now: e.clock.Now, Version: "load-test"}))
	return n, first
}

func cycleLogs(t *testing.T, e *env, n *fakeNode, offsets []int64) {
	chunk, err := json.Marshal(api.LogEvent{T: e.clock.Now(), Kind: "tool_end", Tool: "bash", Summary: "Run tests", Output: "\x1b[32m✓\x1b[0m\n" + strings.Repeat("build ", 900)})
	if err != nil {
		t.Fatal(err)
	}
	chunk = append(chunk, '\n')
	for i := range offsets {
		a := n.order[i]
		end, err := n.c.PutLog(e.ctx, a, api.LogStream, offsets[i], bytes.NewReader(chunk))
		if err != nil {
			t.Fatal(err)
		}
		var dst bytes.Buffer
		_, size, err := e.lead.GetLog(e.ctx, a, api.LogStream, offsets[i], 0, &dst)
		if err != nil || size != end || !bytes.Equal(dst.Bytes(), chunk) {
			t.Fatalf("log %s: end %d size %d: %v", a, end, size, err)
		}
		offsets[i] = end
	}
}

func monitorLoad(t *testing.T, runs, agents int) {
	e := newEnv(t, false, server.Config{})
	ticks := 2
	if *scaleSoak > 0 {
		ticks = int(*scaleSoak / time.Second)
		e.clock.Advance(time.Since(e.clock.Now()))
	}
	n, first := seedMonitor(t, e, runs, agents)
	t.Logf("dashboard %s run %s, %d active agents", e.hs.URL, first, len(n.held))
	if len(n.held) != runs*agents {
		t.Fatalf("held %d attempts, want %d", len(n.held), runs*agents)
	}
	// Keep the first six workers on-screen and emitting log data while
	// the others alternate between tools and waiting in groups of 25.
	var offsets [6]int64
	phaseIDs := n.order[len(offsets):]
	var polls, visible []time.Duration
	var version uint64
	begin := time.Now()
	for sec := range ticks {
		if *scaleSoak > 0 {
			time.Sleep(time.Until(begin.Add(time.Duration(sec) * time.Second)))
		}
		e.clock.Advance(time.Second)
		e.srv.Engine().Tick()
		cycleLogs(t, e, n, offsets[:])
		for a, r := range n.held {
			r.Progress.CPUSeconds += 0.5
			n.held[a] = r
		}
		// Always include one sentinel in the selected run, even on 50x40.
		// Slide by 12 so half the previous batch resumes each tick.
		for j := range 25 {
			i := 0
			if j > 0 {
				i = 1 + (sec*12+j-1)%(len(phaseIDs)-1)
			}
			a := phaseIDs[i]
			r := n.held[a]
			r.Waiting = !r.Waiting
			r.Progress.ToolCalls++
			r.Progress.Phase = "tool"
			r.Progress.LastAction = fmt.Sprintf("Round %d · testing", sec)
			n.held[a] = r
		}
		start := time.Now()
		if p := n.poll(0); len(p.Stop)+len(p.Unknown)+len(p.Assignments) > 0 {
			t.Fatalf("unexpected scheduler change at tick %d", sec)
		}
		polls = append(polls, time.Since(start))
		resp, err := e.hs.Client().Get(fmt.Sprintf("%s/ui/runs/%s?after=%d&wait=1", e.hs.URL, first, version))
		if err != nil {
			t.Fatal(err)
		}
		var page ui.Page
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || page.Version <= version || len(page.Agents) != agents {
			t.Fatalf("run page HTTP %d version %d after %d, agents %d: %v", resp.StatusCode, page.Version, version, len(page.Agents), err)
		}
		idx := slices.IndexFunc(page.Agents, func(r ui.Row) bool { return r.Attempt == string(phaseIDs[0]) })
		if idx < 0 || (page.Agents[idx].DisplayState == "waiting") != n.held[phaseIDs[0]].Waiting {
			t.Fatalf("missing or stale sentinel %s at tick %d", phaseIDs[0], sec)
		}
		version = page.Version
		visible = append(visible, time.Since(start))
		summaries, err := e.lead.Runs(e.ctx, "")
		if err != nil || len(summaries) != runs {
			t.Fatalf("runs %d/%d: %v", len(summaries), runs, err)
		}
		waiting := 0
		for _, s := range summaries {
			waiting += s.Waiting
			if s.Agents != agents || s.Fault != "" || s.AgentStates[model.StateRunning] != agents {
				t.Fatalf("unexpected run %s counts %v fault %s", s.ID, s.AgentStates, s.Fault)
			}
		}
		for _, r := range n.held {
			if r.Waiting {
				waiting--
			}
		}
		if waiting != 0 {
			t.Fatalf("waiting count off by %d at tick %d", waiting, sec)
		}
		if (sec%30 == 0 || sec == ticks-1) && *scaleSoak > 0 {
			runtime.GC()
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			fds, _ := os.ReadDir("/proc/self/fd")
			t.Logf("tick %d: post-GC heap=%d MiB goroutines=%d fds (Linux)=%d", sec, mem.HeapAlloc>>20, runtime.NumGoroutine(), len(fds))
		}
	}
	time.Sleep(time.Until(begin.Add(*scaleSoak)))
	slices.Sort(polls)
	slices.Sort(visible)
	p95 := (len(polls)*95 - 1) / 100
	t.Logf("ticks=%d transitions=%d elapsed=%s p95 node poll=%s p95 report to decoded dashboard=%s", len(polls), len(polls)*25, time.Since(begin), polls[p95], visible[p95])
}
