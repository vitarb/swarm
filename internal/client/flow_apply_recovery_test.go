package client

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
)

func TestSpawnFlowImplementAcceptAndValidation(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	writeFile(t, filepath.Join(e.repo, "swarm.toml"), `
[roles.worker]
harness = "claude"
model = "local-worker"

[roles.architect]
harness = "codex"
model = "frontier-accept"

[roles.reviewer]
harness = "agy"
model = "ro-reviewer"
read_only = true

[flows.gated-accept]
flow = "implement-accept"
gate = true
roles = { impl = "worker", accept = "architect" }
`)
	lead := openWorktree(e, e.repo, "lead-accept")

	// 1. Default implement-accept preview: DefaultGate=false, sliced flows fuse
	// mechanical merge directly into writable accept (omitting separate integrate)
	// with FromConflict="ref", and preserve original slice requirements!
	prev, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "implement-accept",
		Task:    "Harden storage engine",
		Preview: true,
		Slices: []FlowSlice{
			{ID: "raft", Task: "Enforce proposal admission cap"},
			{ID: "watch", Task: "Stamp WATCH sequences on propagation"},
		},
	})
	if err != nil {
		t.Fatalf("implement-accept preview: %v", err)
	}
	if prev.TaskCount != 3 || len(prev.Tasks) != 3 {
		t.Fatalf("tasks = %+v, want 3 (2 slices -> fused accept)", prev.Tasks)
	}
	acc := prev.Tasks[2]
	if acc.Stage != "accept" || acc.Role != "architect" || acc.ReadOnly || acc.Hold || acc.FromConflict != "ref" {
		t.Fatalf("accept task = %+v, want stage=accept role=architect writable hold=false from_conflict=ref", acc)
	}
	if !slices.Equal(acc.From, []string{prev.Tasks[0].ID, prev.Tasks[1].ID}) {
		t.Fatalf("accept From = %v, want [%s %s]", acc.From, prev.Tasks[0].ID, prev.Tasks[1].ID)
	}

	// 1b. Obsolete integrate role is rejected cleanly (implement-accept is always fused).
	if _, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "implement-accept",
		Task:    "Harden storage engine",
		Roles:   map[string]string{"integrate": "worker"},
		Preview: true,
		Slices: []FlowSlice{
			{ID: "raft", Task: "Enforce proposal admission cap"},
			{ID: "watch", Task: "Stamp WATCH sequences on propagation"},
		},
	}); err == nil || !strings.Contains(err.Error(), `has no step "integrate"`) {
		t.Fatalf("expected error for obsolete integrate role, got: %v", err)
	}

	// 1c. Preset gated-accept produces 3 fused tasks with held accept.
	prevPreset, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "gated-accept",
		Task:    "Harden storage engine",
		Preview: true,
		Slices: []FlowSlice{
			{ID: "raft", Task: "Enforce proposal admission cap"},
			{ID: "watch", Task: "Stamp WATCH sequences on propagation"},
		},
	})
	if err != nil {
		t.Fatalf("gated-accept sliced preview: %v", err)
	}
	if prevPreset.TaskCount != 3 || prevPreset.Tasks[2].Stage != "accept" || !prevPreset.Tasks[2].Hold {
		t.Fatalf("gated-accept sliced tasks = %+v, want 3 fused tasks with held accept", prevPreset.Tasks)
	}

	// 1d. Removed flows (plan-review, implement-review, compare-judge) are rejected cleanly.
	for _, removed := range []string{"plan-review", "implement-review", "compare-judge"} {
		if _, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
			Flow:    removed,
			Task:    "Harden storage engine",
			Preview: true,
		}); err == nil {
			t.Fatalf("expected removed flow %q to fail", removed)
		}
	}

	// 2. Preset gate=true holds accept; explicit gate=false overrides preset!
	gatedPrev, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "gated-accept",
		Task:    "Harden storage engine",
		Preview: true,
	})
	if err != nil || !gatedPrev.Tasks[1].Hold {
		t.Fatalf("gated-accept preview = %+v (%v), want accept held", gatedPrev, err)
	}
	gateFalse := false
	ungatedPrev, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "gated-accept",
		Task:    "Harden storage engine",
		Gate:    &gateFalse,
		Preview: true,
	})
	if err != nil || ungatedPrev.Tasks[1].Hold {
		t.Fatalf("explicit gate=false did not override preset: %+v (%v)", ungatedPrev, err)
	}

	// 3. Explicit read-only role on writable accept stage MUST be rejected.
	if _, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "implement-accept",
		Task:    "Harden storage engine",
		Roles:   map[string]string{"accept": "reviewer"},
		Preview: true,
	}); err == nil || !strings.Contains(err.Error(), "requires a writable agent") {
		t.Fatalf("expected writable-role error for read-only reviewer on accept, got: %v", err)
	}

	// 4. Colliding slice ID ("accept" or "integrate") MUST be rejected during preview.
	if _, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "implement-accept",
		Task:    "Harden storage engine",
		Slices:  []FlowSlice{{ID: "accept", Task: "collide"}},
		Preview: true,
	}); err == nil || !strings.Contains(err.Error(), "duplicate task id") {
		t.Fatalf("expected duplicate task id error, got: %v", err)
	}

	// 5. Real declaration: verify fused accept prompt includes original slice
	// requirements, conflict reconciliation invariant, git diff swarm-base..HEAD,
	// and /publish/acceptance_review.md contract.
	launched, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow: "implement-accept",
		Task: "Harden storage engine",
		Slices: []FlowSlice{
			{ID: "raft", Task: "Enforce proposal admission cap"},
			{ID: "watch", Task: "Stamp WATCH sequences on propagation"},
		},
	})
	if err != nil {
		t.Fatalf("implement-accept launch: %v", err)
	}
	if len(launched.Agents) != 3 {
		t.Fatalf("launched agents = %+v, want 3 (fused implement-accept)", launched.Agents)
	}
	acceptID := launched.Agents[2].ID
	promptView, err := lead.Inspect(e.ctx, InspectRequest{ID: acceptID, View: ViewPrompt})
	if err != nil {
		t.Fatalf("Inspect prompt: %v", err)
	}
	for _, want := range []string{
		"Enforce proposal admission cap",
		"Stamp WATCH sequences on propagation",
		"non-conflicting files",
		"git diff swarm-base..HEAD",
		"/publish/acceptance_review.md",
		"VERDICT: ACCEPTED",
		"VERDICT: NEEDS_WORK",
	} {
		if !strings.Contains(promptView.Text, want) {
			t.Errorf("accept prompt missing %q:\n%s", want, promptView.Text)
		}
	}

	// 6. Built-in implement-concurrent flow: launches a single writable owner at t=0
	// with MaxChildren >= 6, worker role hint, and optional slice hints.
	concPrev, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow: "implement-concurrent",
		Task: "Deliver multi-subsystem feature",
		Roles: map[string]string{
			"impl":   "worker",
			"accept": "architect",
		},
		StepResources: map[string]FlowResources{
			"impl":   {CPU: 4, MemoryMiB: 8192},
			"accept": {CPU: 6, MemoryMiB: 12288},
		},
		Preview: true,
	})
	if err != nil {
		t.Fatalf("implement-concurrent preview: %v", err)
	}
	if len(concPrev.Tasks) != 1 || concPrev.Tasks[0].Stage != "accept" || concPrev.Tasks[0].ReadOnly || concPrev.Tasks[0].CPU != 6 {
		t.Fatalf("unexpected implement-concurrent preview: %+v", concPrev.Tasks)
	}
	concLaunch, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow: "implement-concurrent",
		Task: "Deliver multi-subsystem feature",
		Roles: map[string]string{
			"impl":   "worker",
			"accept": "architect",
		},
		StepResources: map[string]FlowResources{
			"impl": {CPU: 4, MemoryMiB: 8192},
		},
		Slices: []FlowSlice{
			{ID: "s1", Task: "Subsystem one", CPU: 2, MemoryMiB: 6144, TimeoutSeconds: 900},
			{ID: "s2", Task: "Subsystem two"},
		},
	})
	if err != nil {
		t.Fatalf("implement-concurrent launch: %v", err)
	}
	if len(concLaunch.Agents) != 1 {
		t.Fatalf("implement-concurrent launched %d agents, want 1", len(concLaunch.Agents))
	}
	concPrompt, err := lead.Inspect(e.ctx, InspectRequest{ID: concLaunch.Agents[0].ID, View: ViewPrompt})
	if err != nil {
		t.Fatalf("Inspect implement-concurrent prompt: %v", err)
	}
	for _, want := range []string{
		`swarm plan --file /tmp/children.json`,
		`"role": "worker"`,
		`"cpu": 4`,
		`"memory_mib": 8192`,
		"Subsystem one",
		"suggested resources: cpu=2, memory_mib=6144, timeout_seconds=900",
		"budget.effective_child_allowance",
		"Deliver multi-subsystem feature",
	} {
		if !strings.Contains(concPrompt.Text, want) {
			t.Errorf("implement-concurrent prompt missing %q:\n%s", want, concPrompt.Text)
		}
	}

	// 7. Opt-in cross-family writable finalize step on implement-concurrent
	// (only emitted when roles.finalize is set; owner skips auto-checks so final
	// verification runs once on finalize).
	finPrev, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow: "implement-concurrent",
		Task: "High-assurance multi-subsystem feature",
		Roles: map[string]string{
			"impl":     "worker",
			"accept":   "architect",
			"finalize": "architect",
		},
		StepResources: map[string]FlowResources{
			"accept":   {CPU: 4, MemoryMiB: 8192},
			"finalize": {CPU: 6, MemoryMiB: 12288},
		},
		Preview: true,
	})
	if err != nil {
		t.Fatalf("implement-concurrent finalize preview: %v", err)
	}
	if len(finPrev.Tasks) != 2 {
		t.Fatalf("implement-concurrent finalize preview tasks = %d, want 2: %+v", len(finPrev.Tasks), finPrev.Tasks)
	}
	own, fin := finPrev.Tasks[0], finPrev.Tasks[1]
	if own.Stage != "accept" || !own.SkipChecks || own.CPU != 4 {
		t.Fatalf("unexpected owner task with finalize: %+v", own)
	}
	if fin.Stage != "finalize" || fin.ReadOnly || fin.SkipChecks || fin.CPU != 6 || len(fin.From) != 1 || fin.From[0] != own.ID {
		t.Fatalf("unexpected finalize task: %+v", fin)
	}
}

func TestApplyRejectsConcurrentAttemptReplacementBeforeWritingCheckout(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	e.startNode("n1")
	lead := openWorktree(e, e.repo, "lead-a")

	// Produce a failed task with a partial patch so Lead A prepares a --force apply.
	seed, err := lead.Spawn(e.ctx, SpawnRequest{
		Task:    "FAKE_WRITE:app.txt:partial change\nFAKE_EXIT:1",
		Harness: "fake",
	})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{seed.ID}, TimeoutSeconds: 15})
	if err != nil || len(settled.Settled) != 1 || settled.Settled[0].Patch == nil {
		t.Fatalf("partial patch unavailable: %+v (%v)", settled, err)
	}
	sha := settled.Settled[0].Patch.SHA

	wtB := addWorktree(t, e.repo, "peer-b")
	peer := openWorktree(e, wtB, "peer-b")
	if _, err := peer.JoinRun(e.ctx, JoinRunRequest{Run: seed.Run}); err != nil {
		t.Fatal(err)
	}

	// Proxy intercepts the initial run lookup for peer and triggers lead.Retry
	// (creating attempt 2) right before peer enters withCheckoutLock.
	var lookups atomic.Int32
	handler := e.srv.Handler()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != api.RouteRun.Expand(seed.Run) || lookups.Add(1) != 1 {
			handler.ServeHTTP(w, r)
			return
		}
		old := httptest.NewRecorder()
		handler.ServeHTTP(old, r)
		if _, rerr := lead.Retry(e.ctx, RetryRequest{ID: seed.ID, Task: new("FAKE_SLEEP:30")}); rerr != nil {
			t.Errorf("concurrent retry: %v", rerr)
		}
		for k, vals := range old.Header() {
			w.Header()[k] = vals
		}
		w.WriteHeader(old.Code)
		_, _ = w.Write(old.Body.Bytes())
	}))
	t.Cleanup(proxy.Close)
	peer.api, err = api.New(proxy.URL, testToken)
	if err != nil {
		t.Fatal(err)
	}

	_, err = peer.Apply(e.ctx, ApplyRequest{ID: seed.ID, ExpectedSHA: sha, Force: true})
	if err == nil {
		t.Fatalf("expected apply to fail when attempt was superseded concurrently")
	}
	if got := readFile(t, filepath.Join(wtB, "app.txt")); got != "base\n" {
		t.Fatalf("checkout mutated despite superseded attempt: %q", got)
	}
}

func TestApplyUnrecordedErrorPreservesPathsAndIdempotentRecovery(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	e.startNode("n1")
	lead := openWorktree(e, e.repo, "lead-a")
	seed, err := lead.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:app.txt:clean change", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{seed.ID}, TimeoutSeconds: 15})
	if err != nil || len(settled.Settled) != 1 || settled.Settled[0].Patch == nil {
		t.Fatalf("patch unavailable: %+v (%v)", settled, err)
	}
	sha := settled.Settled[0].Patch.SHA

	// Inject a permanent 403 error on POST /applied to simulate receipt recording
	// failure after disk mutation.
	var blockApplied atomic.Bool
	blockApplied.Store(true)
	handler := e.srv.Handler()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockApplied.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/applied") {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(api.HeaderError, "1")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"forbidden","message":"simulated receipt refusal"}`))
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	origAPI := lead.api
	lead.api, err = api.New(proxy.URL, testToken)
	if err != nil {
		t.Fatal(err)
	}

	_, err = lead.Apply(e.ctx, ApplyRequest{ID: seed.ID, ExpectedSHA: sha})
	var ue *UnrecordedApplyError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *UnrecordedApplyError, got %T: %v", err, err)
	}
	if !slices.Equal(ue.Paths, []string{"app.txt"}) || ue.Run != seed.Run || !strings.Contains(ue.Error(), "app.txt") {
		t.Fatalf("UnrecordedApplyError missing context: %+v (%s)", ue, ue.Error())
	}

	writeFile(t, filepath.Join(e.repo, "app.txt"), "base\n")
	batch, err := lead.ApplyBatch(e.ctx, ApplyBatchRequest{Targets: []ApplyTarget{{ID: seed.ID, ExpectedSHA: sha}}})
	if batch == nil || len(batch.Applied) != 0 || batch.Failed == nil || batch.Failed.Written == nil || batch.Failed.Written.SHA != sha || !slices.Equal(batch.Failed.Written.Paths, []string{"app.txt"}) {
		t.Fatalf("receipt failure lost batch write details: %+v (%v)", batch, err)
	}
	if !errors.As(err, &ue) {
		t.Fatalf("batch lost receipt error: %v", err)
	}

	// Re-enabling receipt recording and re-running Apply records idempotently.
	blockApplied.Store(false)
	lead.api = origAPI
	res, err := lead.Apply(e.ctx, ApplyRequest{ID: seed.ID, ExpectedSHA: sha})
	if err != nil {
		t.Fatalf("idempotent recovery apply failed: %v", err)
	}
	if !strings.Contains(res.Note, "already in the checkout") {
		t.Fatalf("expected already-in-checkout note on recovery, got %+v", res)
	}
}

func TestStatusSurfacesStaleClientWarning(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	s, err := Open(e.ctx, Options{
		Dir:        e.repo,
		API:        e.api,
		State:      t.TempDir(),
		Config:     mustDefaultConfig(t),
		CheckStale: func() string { return "this swarm mcp process is running a replaced binary" },
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.Status(e.ctx, StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.Contains(w, "replaced binary") }) {
		t.Fatalf("expected stale binary warning in StatusResult, got %v", st.Warnings)
	}
}

func TestWaitAllBuffersWorkerNotesAndDeliversOnSettleAndTimeout(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	e.startNode("n1")
	lead := openWorktree(e, e.repo, "lead-wait")

	waitAttempt := func(rid model.RunID, tid model.TaskID) model.AttemptID {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			v, _ := e.api.Run(e.ctx, rid, 0, 0)
			if v != nil {
				if tk := v.Run.Tasks[tid]; tk != nil && len(tk.Attempts) > 0 && tk.Attempts[0].Phase == model.PhaseRunning {
					return tk.Attempts[0].ID
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("task %s did not enter running phase", tid)
		return ""
	}

	// 1. Spawn a worker sleeping 2s, post an informational worker MsgNote while
	// it runs, and verify wait --all does NOT wake prematurely, delivering the
	// buffered note together with settlement!
	w1, err := lead.Spawn(e.ctx, SpawnRequest{
		ID:      "note-worker",
		Harness: "fake",
		Task:    "FAKE_SLEEP:2\nFAKE_WRITE:app.txt:done",
	})
	if err != nil {
		t.Fatal(err)
	}
	aid1 := waitAttempt(model.RunID(w1.Run), model.TaskID(w1.ID))
	if _, err := e.api.WithAttempt(aid1).PostMessage(e.ctx, model.RunID(w1.Run), api.MessageRequest{
		To:   model.AddrLead,
		Kind: model.MsgNote,
		Body: "progress checkpoint 1",
	}); err != nil {
		t.Fatalf("PostMessage worker note: %v", err)
	}

	res, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{w1.ID}, All: true, TimeoutSeconds: 15})
	if err != nil {
		t.Fatalf("Wait --all: %v", err)
	}
	if len(res.Settled) != 1 || res.Settled[0].ID != w1.ID {
		t.Fatalf("wait --all woke prematurely before settlement: settled=%+v msgs=%+v", res.Settled, res.Messages)
	}
	if !slices.ContainsFunc(res.Messages, func(m Message) bool {
		return m.Kind == string(model.MsgNote) && strings.Contains(m.Body, "progress checkpoint 1")
	}) {
		t.Fatalf("buffered worker note lost on settle: %+v", res.Messages)
	}

	// 2. Timeout case: slow worker posts a note while wait --all runs with 1s
	// timeout -> returns TimedOut=true WITH the buffered note, and a follow-up
	// wait does NOT re-deliver it.
	w2, err := lead.Spawn(e.ctx, SpawnRequest{
		ID:      "slow-note",
		Harness: "fake",
		Task:    "FAKE_SLEEP:30",
	})
	if err != nil {
		t.Fatal(err)
	}
	aid2 := waitAttempt(model.RunID(w2.Run), model.TaskID(w2.ID))
	if _, err := e.api.WithAttempt(aid2).PostMessage(e.ctx, model.RunID(w2.Run), api.MessageRequest{
		To:   model.AddrLead,
		Kind: model.MsgNote,
		Body: "still compiling",
	}); err != nil {
		t.Fatalf("PostMessage slow worker note: %v", err)
	}

	timed, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{w2.ID}, All: true, TimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("Wait timeout: %v", err)
	}
	if !timed.TimedOut {
		t.Fatalf("expected TimedOut=true while worker still sleeps (must not wake early on worker note): %+v", timed)
	}
	if !slices.ContainsFunc(timed.Messages, func(m Message) bool { return strings.Contains(m.Body, "still compiling") }) {
		t.Fatalf("buffered worker note missing on timeout: %+v", timed.Messages)
	}

	// 3. Actionable worker MsgQuestion MUST still wake wait --all immediately!
	if _, err := e.api.WithAttempt(aid2).PostMessage(e.ctx, model.RunID(w2.Run), api.MessageRequest{
		To:   model.AddrLead,
		Kind: model.MsgQuestion,
		Body: "need decision now",
	}); err != nil {
		t.Fatalf("PostMessage worker question: %v", err)
	}
	qWake, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{w2.ID}, All: true, TimeoutSeconds: 10})
	if err != nil || qWake.TimedOut || !slices.ContainsFunc(qWake.Messages, func(m Message) bool {
		return m.Kind == string(model.MsgQuestion) && strings.Contains(m.Body, "need decision now")
	}) {
		t.Fatalf("wait --all failed to wake immediately on worker question: %+v (%v)", qWake, err)
	}

	// 4. Clean up slow-note via Cancel with explicit Run parity.
	if _, err := lead.Cancel(e.ctx, CancelRequest{ID: w2.ID, Run: w2.Run}); err != nil {
		t.Fatalf("Cancel with Run: %v", err)
	}
	if _, err := lead.Cancel(e.ctx, CancelRequest{ID: "other-run/" + w2.ID, Run: w2.Run}); err == nil || !strings.Contains(err.Error(), "belongs to run") {
		t.Fatalf("expected conflicting Run error, got: %v", err)
	}
}

func mustDefaultConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
