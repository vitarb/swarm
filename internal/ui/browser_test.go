package ui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestWebBrowser(t *testing.T) {
	srv := browserFixtureServer(t)
	t.Cleanup(srv.Close)
	runBrowser(t, "web_browser.py", srv.URL)
}

func runBrowser(t *testing.T, script, url string, params ...string) {
	t.Helper()
	chromium, err := exec.LookPath("chromium")
	if err != nil {
		chromium, err = exec.LookPath("google-chrome")
	}
	if err != nil {
		t.Skip("chromium is not on PATH")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not on PATH")
	}
	if err := exec.Command(python, "-c", "import playwright").Run(); err != nil {
		t.Skip("python playwright is not installed")
	}

	args := append([]string{"-B", filepath.Join("testdata", script), url, chromium}, params...)
	if shots := os.Getenv("UI_BROWSER_SHOTS_DIR"); shots != "" {
		args = append(args, shots)
	}
	cmd := exec.Command(python, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("browser regression failed: %v\n%s", err, out)
	}
	if len(out) > 0 {
		t.Logf("%s", out)
	}
}

func browserFixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	now := t0.Add(180 * time.Second)
	i64 := func(v int64) *int64 { return &v }

	artifacts := map[string][]byte{}
	putArt := func(body string) model.Digest {
		sum := sha256.Sum256([]byte(body))
		dg := hex.EncodeToString(sum[:])
		artifacts[dg] = []byte(body)
		return model.Digest(dg)
	}

	resultDG := putArt("## Verification Summary\n\n| Metric | Value |\n| --- | ---: |\n| Total | 67,739 |\n\n````md\n```go\nreturn nil\n```\n````\n")
	patchDG := putArt("diff --git a/internal/ui/page.go b/internal/ui/page.go\n--- a/internal/ui/page.go\n+++ b/internal/ui/page.go\n@@ -1,2 +1,3 @@\n package ui\n+// verified\n")
	lintLogDG := putArt("ok  github.com/vitarb/swarm/internal/ui 0.12s\n")

	f := &fixture{t: t}
	f.add(0, model.ActorLead, &model.RunCreated{
		Run:  "r-browser-1",
		Base: model.Base{Tree: gh("base"), Commit: gh("base commit"), Head: gh("head")},
		Spec: model.RunSpec{
			Repo: "swarm", Session: "verify", Goal: "Verify dashboard layouts and interactions",
			Defaults: model.Defaults{Harness: "pi", Resources: res()},
			Checks: []model.CheckSpec{
				{Name: "lint", Command: "go vet ./...", Required: true, Resources: res()},
				{Name: "test", Command: "go test ./...", Required: true, Resources: res()},
			},
			Workspace: model.Workspace{Deps: model.DepsNone},
			Policy:    model.Policy{MaxParallel: 4, MaxTasks: 12, MaxDepth: 2, MaxAttempts: 3, PendingTimeoutSeconds: 600},
		},
	})

	// 1. worker-1 (running, Pi, executing on node-a, rich stream with tall scrollable code edit)
	f.add(1, model.ActorLead, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "worker-1", Kind: model.KindAgent, Title: "Build API normalization layer",
		Harness: "pi", Model: "local/model-35b", Effort: "high", Prompt: dg("p1"), Resources: res(),
	}})
	w1a := f.start(1, 2, "worker-1", model.CauseInitial, "node-a", nil, nil)

	// 2. worker-2 (running, Codex, executing on node-b, inclusive input tokens)
	f.add(2, model.ActorLead, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "worker-2", Kind: model.KindAgent, Title: "Implement browser layout tests",
		Harness: "codex", Model: "openai/gpt-5-codex", Effort: "high", Prompt: dg("p2"), Resources: res(),
	}})
	w2a := f.start(2, 3, "worker-2", model.CauseInitial, "node-b", nil, nil)

	// 3. check-runner (done agent with passing lint + actively running test check)
	f.add(3, model.ActorLead, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "check-runner", Kind: model.KindAgent, Title: "Stream check output live",
		Harness: "claude", Model: "anthropic/claude-opus-4-6", Effort: "high", Prompt: dg("p3"), Resources: res(),
	}})
	cra := f.start(3, 4, "check-runner", model.CauseInitial, "node-a", nil, nil)
	crPatchDG := dg("patch check-runner")
	f.finish(50, cra, model.AttemptFinished{
		Outcome: model.OutcomeDone, Result: resultDG,
		Patch: &model.Patch{Digest: crPatchDG, Commit: gh("commit check-runner"), Tree: gh("tree check-runner")},
		Usage: model.Usage{InputTokens: i64(2000), OutputTokens: i64(800), CacheReadTokens: i64(8000)},
	})
	f.add(50, model.ActorSystem, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "check.lint.check-runner", Kind: model.KindCheck, Check: "lint", Command: "go vet ./...",
		From: []model.TaskID{"check-runner"}, Resources: res(),
	}})
	lck := f.start(50, 51, "check.lint.check-runner", model.CauseInitial, "node-a",
		[]model.Input{{Task: "check-runner", Attempt: cra, Patch: crPatchDG}}, nil)
	f.finish(65, lck, model.AttemptFinished{
		Outcome: model.OutcomeDone, Exit: exit(0), Check: &model.CheckResult{Log: lintLogDG},
	})
	f.add(50, model.ActorSystem, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "check.test.check-runner", Kind: model.KindCheck, Check: "test", Command: "go test ./...",
		From: []model.TaskID{"check-runner"}, Resources: res(),
	}})
	tck := f.start(51, 52, "check.test.check-runner", model.CauseInitial, "node-a",
		[]model.Input{{Task: "check-runner", Attempt: cra, Patch: crPatchDG}}, nil)

	// 4. review-done (done with unapplied patch — attention item rank 4)
	f.add(5, model.ActorLead, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "review-done", Kind: model.KindAgent, Title: "Polish drawer formatting and shortcuts",
		Harness: "claude", Model: "anthropic/claude-sonnet-4-6", Effort: "medium", Prompt: dg("p4"), Resources: res(),
	}})
	rda := f.start(5, 6, "review-done", model.CauseInitial, "node-a", nil, nil)
	f.finish(80, rda, model.AttemptFinished{
		Outcome: model.OutcomeDone, Result: resultDG,
		Patch: &model.Patch{
			Digest: patchDG, Commit: gh("commit review-done"), Tree: gh("tree review-done"),
			Bytes: 120, Files: 1, Insertions: 42, Deletions: 11,
		},
		Usage: model.Usage{InputTokens: i64(3100), OutputTokens: i64(1400), CacheReadTokens: i64(15000)},
	})

	// 5. root-fail (failed with Pi usage 9042 + 5919 + 52778 = 67739, 85% cached — attention rank 2, FIRST in List!)
	f.add(8, model.ActorLead, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "root-fail", Kind: model.KindAgent, Title: "Migrate storage schema",
		Harness: "pi", Model: "local/model-35b", Effort: "high", Prompt: dg("p5"), Resources: res(),
	}})
	rfa := f.start(8, 9, "root-fail", model.CauseInitial, "node-a", nil, nil)
	f.finish(40, rfa, model.AttemptFinished{
		Outcome: model.OutcomeFailed, Exit: exit(1),
		Error:   &model.Failure{Code: "exit_1", Message: "migration check failed"},
		Metrics: model.Metrics{Turns: 4, ToolCalls: 11, ToolErrors: 3},
		Usage:   model.Usage{InputTokens: i64(9042), OutputTokens: i64(5919), CacheReadTokens: i64(52778)},
	})

	// 6 & 7. blocked-b -> blocked-c transitive chain under root-fail (unreported tokens)
	f.add(10, model.ActorLead, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "blocked-b", Kind: model.KindAgent, Title: "Rebuild index tables",
		From: []model.TaskID{"root-fail"}, Harness: "pi", Prompt: dg("p6"), Resources: res(),
	}})
	f.add(11, model.ActorLead, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "blocked-c", Kind: model.KindAgent, Title: "Run integration queries",
		From: []model.TaskID{"blocked-b"}, Harness: "pi", Prompt: dg("p7"), Resources: res(),
	}})

	run, err := model.Fold(f.evs)
	if err != nil {
		t.Fatalf("fold: %v", err)
	}
	v := &api.RunView{
		Run: run, Version: 7,
		Live: map[model.AttemptID]api.Live{
			w1a: {
				Node: "node-a", Stage: api.StageRunning,
				Progress: api.Progress{
					Phase: "editing", LastAction: "Editing internal/api/metrics.go",
					Turns: 3, ToolCalls: 8,
					Usage: model.Usage{InputTokens: i64(4000), OutputTokens: i64(1200), CacheReadTokens: i64(18000)},
				},
			},
			w2a: {
				Node: "node-b", Stage: api.StageRunning,
				Progress: api.Progress{
					Phase: "testing", LastAction: "Running layout assertions",
					Turns: 2, ToolCalls: 5,
					Usage: model.Usage{InputTokens: i64(29066), OutputTokens: i64(143), CacheReadTokens: i64(14464)},
				},
			},
		},
		Phases: map[model.AttemptID][]api.PhaseSpan{
			w1a: {
				{Phase: "preparing", Start: t0.Add(2 * time.Second), End: t0.Add(14 * time.Second)},
				{Phase: "thinking", Start: t0.Add(14 * time.Second), End: t0.Add(52 * time.Second)},
				{Phase: "tool", Start: t0.Add(52 * time.Second), End: t0.Add(138 * time.Second)},
				{Phase: "writing", Start: t0.Add(138 * time.Second)},
			},
			w2a: {
				{Phase: "preparing", Start: t0.Add(3 * time.Second), End: t0.Add(16 * time.Second)},
				{Phase: "thinking", Start: t0.Add(16 * time.Second), End: t0.Add(64 * time.Second)},
				{Phase: "tool", Start: t0.Add(64 * time.Second), End: t0.Add(148 * time.Second)},
				{Phase: "writing", Start: t0.Add(148 * time.Second)},
			},
			rda: {
				{Phase: "preparing", Start: t0.Add(6 * time.Second), End: t0.Add(14 * time.Second)},
				{Phase: "thinking", Start: t0.Add(14 * time.Second), End: t0.Add(36 * time.Second)},
				{Phase: "tool", Start: t0.Add(36 * time.Second), End: t0.Add(66 * time.Second)},
				{Phase: "writing", Start: t0.Add(66 * time.Second), End: t0.Add(80 * time.Second)},
			},
			rfa: {
				{Phase: "preparing", Start: t0.Add(9 * time.Second), End: t0.Add(15 * time.Second)},
				{Phase: "thinking", Start: t0.Add(15 * time.Second), End: t0.Add(26 * time.Second)},
				{Phase: "tool", Start: t0.Add(26 * time.Second), End: t0.Add(40 * time.Second)},
			},
		},
		Waits: []api.Milestone{
			{Kind: "wait", Text: "blocked-b and blocked-c wait on failed root-fail", Sources: []api.Evidence{{Agent: "root-fail", Attempt: string(rfa)}}},
		},
		History: []api.Milestone{
			{Kind: "insight", Seq: 12, Time: now.Add(-20 * time.Second), Model: "model-35b", Node: "node-a",
				Text:    "Normalization is active while root-fail blocks two downstream steps.",
				Sources: []api.Evidence{{Agent: "root-fail", Attempt: string(rfa)}}},
			{Kind: "failed", Seq: 11, Time: t0.Add(40 * time.Second),
				Text: "root-fail failed (exit_1)", Sources: []api.Evidence{{Agent: "root-fail", Attempt: string(rfa)}}},
		},
	}

	page := Project(v, now)
	summary := api.RunSummary{
		ID: run.ID, Repo: run.Spec.Repo, Session: run.Spec.Session, Goal: run.Spec.Goal,
		Status: run.Status, Created: run.Created, Updated: now,
		Tasks:         map[model.TaskState]int{model.StateRunning: 3, model.StateDone: 3, model.StateFailed: 1, model.StateBlocked: 2},
		Agents:        len(page.Agents),
		AgentStates:   map[model.TaskState]int{model.StateRunning: 2, model.StateDone: 2, model.StateFailed: 1, model.StateBlocked: 2},
		ActiveChecks:  1,
		Attention:     len(page.Attention),
		AttentionKind: page.Attention[0].Kind,
		Tokens:        page.Run.Totals.Tokens, Usage: page.Run.Totals.Usage,
		TokenReported: page.Run.Totals.TokenReported, TokenPartial: page.Run.Totals.TokenPartial,
	}
	// Second run: multi-lead collaboration (two peer co-leads, live upstream -> held gate,
	// cancelled task, stale sidebar card token total vs live page total).
	mf := &fixture{t: t, n: 50}
	mf.add(0, model.ActorMember("sim-lead-a"), &model.RunCreated{
		Run:  "r-browser-multi",
		Base: model.Base{Tree: gh("mbase"), Commit: gh("mcommit"), Head: gh("mhead")},
		Primary: &model.MemberJoined{
			ID: "sim-lead-a", ClientID: "c-lead-a", Status: model.MemberActive,
			Focus: "ledger summaries and CSV export", Scope: []string{"pkg/ledger"},
			Checkout: "node-a:/repo",
		},
		Spec: model.RunSpec{
			Repo: "sim-repo", Session: "multi", Goal: "Ledger analytics and alerts collaboration",
			Defaults:  model.Defaults{Harness: "pi", Resources: res()},
			Workspace: model.Workspace{Deps: model.DepsNone},
			Policy:    model.Policy{MaxParallel: 4, MaxTasks: 12, MaxDepth: 2, MaxAttempts: 3, PendingTimeoutSeconds: 600},
		},
	})
	mf.add(5, model.ActorMember("sim-lead-a"), &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "ledger-summary", Kind: model.KindAgent, Title: "Add tag summaries and top account helpers",
		Stage: "build", Track: "ledger", Harness: "pi", Model: "local/model-35b", Prompt: dg("mp1"), Resources: res(),
	}})
	lsa := mf.start(5, 6, "ledger-summary", model.CauseInitial, "node-a", nil, nil)
	mf.finish(60, lsa, model.AttemptFinished{
		Outcome: model.OutcomeDone, Result: resultDG,
		Patch: &model.Patch{Digest: patchDG, Commit: gh("commit ls"), Tree: gh("tree ls"), Bytes: 92, Files: 2, Insertions: 92},
		Usage: model.Usage{InputTokens: i64(2200), OutputTokens: i64(2700), CacheReadTokens: i64(23700)},
	})
	mf.add(8, model.ActorMember("sim-lead-a"), &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "ledger-csv", Kind: model.KindAgent, Title: "Add CSV export (cancelled attempt)",
		Stage: "build", Track: "ledger", Harness: "pi", Model: "local/model-35b", Prompt: dg("mp2"), Resources: res(),
	}})
	mf.add(25, model.ActorMember("sim-lead-a"), &model.TaskCancelled{Task: "ledger-csv"})
	mf.add(30, model.ActorMember("peer-alerts"), &model.MemberJoined{
		ID: "peer-alerts", ClientID: "c-lead-b", Status: model.MemberPlanning,
		Focus: "alert rules and multi-rule engine", Scope: []string{"pkg/alerts"},
		Checkout: "node-a:/wt-alerts",
	})
	mf.add(32, model.ActorMember("peer-alerts"), &model.MessagePosted{
		ID: "mm1", From: model.ActorMember("peer-alerts"), To: model.AddrLeads,
		Recipients: []string{model.ActorMember("sim-lead-a")}, Kind: model.MsgNote,
		Body: "Joined on pkg/alerts/; spawning alerts-engine and staging held sim-wire gate.",
	})
	mf.add(35, model.ActorMember("peer-alerts"), &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "alerts-engine", Kind: model.KindAgent, Title: "Add multi-rule alert engine and formatter",
		Stage: "build", Track: "alerts", Harness: "pi", Model: "local/model-35b", Prompt: dg("mp3"), Resources: res(),
	}})
	aea := mf.start(35, 36, "alerts-engine", model.CauseInitial, "node-b", nil, nil)
	mf.add(40, model.ActorMember("peer-alerts"), &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "sim-wire", Kind: model.KindAgent, Title: "Wire ledger summaries and alert engine into cmd/sim",
		Stage: "integrate", Track: "alerts", Hold: true, From: []model.TaskID{"ledger-summary", "alerts-engine"},
		Harness: "pi", Model: "local/model-35b", Prompt: dg("mp4"), Resources: res(),
	}})
	mf.add(45, model.ActorMember("sim-lead-a"), &model.TaskDeclared{Spec: model.TaskSpec{
		ID: "ledger-csv-v2", Kind: model.KindAgent, Title: "Add CSV export and import for Ledger",
		Stage: "build", Track: "ledger", Harness: "pi", Model: "local/model-35b", Prompt: dg("mp5"), Resources: res(),
	}})
	lca := mf.start(45, 46, "ledger-csv-v2", model.CauseInitial, "node-a", nil, nil)
	mf.add(50, model.ActorMember("sim-lead-a"), &model.MessagePosted{
		ID: "mm2", From: model.ActorMember("sim-lead-a"), To: model.ActorMember("peer-alerts"),
		Recipients: []string{model.ActorMember("peer-alerts")}, Kind: model.MsgNote,
		Body: "Ack peer-alerts — will inspect and release sim-wire once alerts-engine passes.",
	})
	mrun, err := model.Fold(mf.evs)
	if err != nil {
		t.Fatalf("fold multi: %v", err)
	}
	mv := &api.RunView{
		Run: mrun, Version: 9,
		MemberSeen: map[string]time.Time{"sim-lead-a": now.Add(-5 * time.Second), "peer-alerts": now.Add(-10 * time.Second)},
		Live: map[model.AttemptID]api.Live{
			aea: {
				Node: "node-b", Stage: api.StageRunning,
				Progress: api.Progress{
					Phase: "tool", LastAction: "Writing pkg/alerts/engine_test.go",
					Turns: 5, ToolCalls: 11, ToolErrors: 2,
					Usage: model.Usage{InputTokens: i64(2600), OutputTokens: i64(2100), CacheReadTokens: i64(34000)},
				},
			},
			lca: {
				Node: "node-a", Stage: api.StageRunning,
				Progress: api.Progress{
					Phase: "writing", LastAction: "Writing pkg/ledger/csv.go",
					Turns: 4, ToolCalls: 9, ToolErrors: 1,
					Usage: model.Usage{InputTokens: i64(2400), OutputTokens: i64(3100), CacheReadTokens: i64(24000)},
				},
			},
		},
		Phases: map[model.AttemptID][]api.PhaseSpan{
			lsa: {
				{Phase: "thinking", Start: t0.Add(6 * time.Second), End: t0.Add(24 * time.Second)},
				{Phase: "tool", Start: t0.Add(24 * time.Second), End: t0.Add(48 * time.Second)},
				{Phase: "writing", Start: t0.Add(48 * time.Second), End: t0.Add(60 * time.Second)},
			},
			aea: {
				{Phase: "thinking", Start: t0.Add(36 * time.Second), End: t0.Add(88 * time.Second)},
				{Phase: "tool", Start: t0.Add(88 * time.Second)},
			},
			lca: {
				{Phase: "thinking", Start: t0.Add(46 * time.Second), End: t0.Add(100 * time.Second)},
				{Phase: "writing", Start: t0.Add(100 * time.Second)},
			},
		},
	}
	multiPage := Project(mv, now)
	// Deliberately report an older/smaller token count on /ui/runs so the browser
	// test verifies the active sidebar card syncs live from S.page.run.totals.
	multiSummary := api.RunSummary{
		ID: mrun.ID, Repo: mrun.Spec.Repo, Session: mrun.Spec.Session, Goal: mrun.Spec.Goal,
		Status: mrun.Status, Created: mrun.Created, Updated: now.Add(-15 * time.Second),
		Tasks:         map[model.TaskState]int{model.StateRunning: 2, model.StateDone: 1, model.StateBlocked: 1, model.StateCancelled: 1},
		Agents:        len(multiPage.Agents),
		AgentStates:   map[model.TaskState]int{model.StateRunning: 2, model.StateDone: 1, model.StateBlocked: 1, model.StateCancelled: 1},
		Tokens:        50000,
		TokenReported: true,
	}
	cards := []Card{CardOf(summary), CardOf(multiSummary)}
	pages := map[string]Page{"r-browser-1": page, "r-browser-multi": multiPage}

	gpuUtil, gpuTemp, gpuW, gpuLim := 72, 61, 245.0, 600.0
	gpuBUtil, gpuBTemp, gpuBW, gpuBLim := 84, 68, 215.0, 315.0
	var histA, histB []api.HostSample
	for sec := 0; sec <= 180; sec += 12 {
		at := t0.Add(time.Duration(sec) * time.Second)
		gpuA, cpuA := 25+(sec*3)%68, 14+(sec/6)%28
		gpuB, cpuB := 30+(sec*5)%62, 18+(sec/4)%34
		if sec == 180 {
			gpuA, cpuA = gpuUtil, 19
			gpuB, cpuB = gpuBUtil, 25
		}
		histA = append(histA, api.HostSample{
			Time: at, CPUPct: cpuA, MemPct: 37,
			GPUPct: gpuA, HasGPU: true, VRAMUsedMiB: 42000, VRAMTotalMiB: 98304, BusySlots: 2,
		})
		histB = append(histB, api.HostSample{
			Time: at, CPUPct: cpuB, MemPct: 37,
			GPUPct: gpuB, HasGPU: true, VRAMUsedMiB: 16400, VRAMTotalMiB: 20480, BusySlots: 1,
		})
	}
	nodes := []api.NodeView{
		{
			ID: "node-a", State: api.NodeReady, Attempts: 2, LastSeen: now,
			Info: api.NodeInfo{
				OS: "linux", Arch: "amd64", CPU: 64, MemoryMiB: 262144, MaxTasks: 4, Priority: 10,
				Harnesses: map[string]api.HarnessStatus{"pi": {Installed: true, Ready: true}, "claude": {Installed: true, Ready: true}},
			},
			Host: &api.HostUsage{
				CPUCores: 64, CPUUsedCores: 12.4, MemTotalMiB: 262144, MemUsedMiB: 96000, MemAvailableMiB: 166144,
				GPUs: []api.GPUUsage{
					{Index: 0, Name: "Example GPU 96GB", Utilization: &gpuUtil, MemUsedMiB: 42000, MemTotalMiB: 98304, TemperatureC: &gpuTemp, PowerWatts: &gpuW, PowerLimitWatts: &gpuLim},
				},
			},
			History: histA,
			Inference: []api.InferenceModel{
				{Model: "local/model-35b", Summary: true, State: api.ModelReady, Busy: 1, Slots: 4},
				{Model: "local/model-xl", State: api.ModelOffline, Busy: 0, Slots: 1},
			},
		},
		{
			ID: "node-b", State: api.NodeReady, Attempts: 1, LastSeen: now,
			Info: api.NodeInfo{
				OS: "linux", Arch: "amd64", CPU: 16, MemoryMiB: 65536, MaxTasks: 2,
				Harnesses: map[string]api.HarnessStatus{"codex": {Installed: true, Ready: true}},
			},
			Host: &api.HostUsage{
				CPUCores: 16, CPUUsedCores: 4.0, MemTotalMiB: 65536, MemUsedMiB: 24000, MemAvailableMiB: 41536,
				GPUs: []api.GPUUsage{
					{Index: 0, Name: "Example GPU 20GB", Utilization: &gpuBUtil, MemUsedMiB: 16400, MemTotalMiB: 20480, TemperatureC: &gpuBTemp, PowerWatts: &gpuBW, PowerLimitWatts: &gpuBLim},
				},
			},
			History: histB,
			Inference: []api.InferenceModel{
				{Model: "local/model-35b-q4", State: api.ModelReady, Busy: 0, Slots: 2},
			},
		},
	}

	var tallCode strings.Builder
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&tallCode, "func line%02d(in int64) int64 { return in + %d }\n", i, i)
	}
	w1StreamLine, _ := json.Marshal(map[string]any{
		"t": now.Add(-5 * time.Second).Format(time.RFC3339), "kind": "tool_start",
		"tool": "edit", "summary": "Editing internal/api/metrics.go",
		"file": "internal/api/metrics.go", "code": tallCode.String(),
	})
	w2StreamLine, _ := json.Marshal(map[string]any{
		"t": now.Add(-4 * time.Second).Format(time.RFC3339), "kind": "tool_start",
		"tool": "bash", "summary": "go test ./internal/ui/...",
	})
	rfStreamLine, _ := json.Marshal(map[string]any{
		"t": t0.Add(39 * time.Second).Format(time.RFC3339), "kind": "error",
		"summary": "migration failed: column missing", "error": true,
	})

	logs := map[string][]byte{
		string(w1a) + "/stream":  append(w1StreamLine, '\n'),
		string(w2a) + "/stream":  append(w2StreamLine, '\n'),
		string(rfa) + "/stream":  append(rfStreamLine, '\n'),
		string(rfa) + "/stderr":  []byte("fatal: schema migration 004 failed with exit 1\n"),
		string(tck) + "/output":  []byte("=== RUN   TestLiveCheck\n    streaming live output...\n"),
		string(cra) + "/stream":  []byte(""),
		string(rda) + "/stream":  []byte(""),
		string(rfa) + "/samples": []byte(""),
		string(aea) + "/stream":  append(w2StreamLine, '\n'),
		string(lca) + "/stream":  append(w1StreamLine, '\n'),
		string(lsa) + "/stream":  []byte(""),
	}

	htmlDoc, csp := assemble("test")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", csp)
		w.Write(htmlDoc)
	})
	mux.HandleFunc("GET /ui/runs", func(w http.ResponseWriter, r *http.Request) {
		reply(w, cards)
	})
	mux.HandleFunc("GET /ui/runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		p, ok := pages[r.PathValue("run")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		wait, _ := strconv.ParseUint(r.URL.Query().Get("wait"), 10, 64)
		if after >= p.Version && wait > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Duration(wait) * time.Second):
			}
		}
		reply(w, p)
	})
	mux.HandleFunc("GET /v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nodes)
	})
	mux.HandleFunc("GET /v1/artifacts/{digest}", func(w http.ResponseWriter, r *http.Request) {
		data, ok := artifacts[r.PathValue("digest")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", max(0, len(data)-1), len(data)))
		w.Write(data)
	})
	mux.HandleFunc("GET /v1/attempts/{attempt}/logs/{name}", func(w http.ResponseWriter, r *http.Request) {
		data := logs[r.PathValue("attempt")+"/"+r.PathValue("name")]
		w.Header().Set("Swarm-Log-Size", strconv.Itoa(len(data)))
		off, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		wait, _ := strconv.ParseInt(r.URL.Query().Get("wait"), 10, 64)
		if off >= int64(len(data)) {
			if wait > 0 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(time.Duration(wait) * time.Second):
				}
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if off < 0 {
			off = 0
		}
		w.Write(data[off:])
	})
	return httptest.NewServer(mux)
}
