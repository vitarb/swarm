package client

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
)

// addWorktree creates a sibling git worktree off e.repo on a new branch.
func addWorktree(t *testing.T, repoDir, branch string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt-"+branch)
	cmd := exec.Command("git", "-C", repoDir, "worktree", "add", "-b", branch, wt)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add %s: %v\n%s", branch, err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("git", "-C", repoDir, "worktree", "remove", "--force", wt).Run()
	})
	return wt
}

func openWorktree(e *testEnv, dir, instance string) *Session {
	e.t.Helper()
	getenv := func(k string) string {
		if k == "CLAUDE_CODE_SESSION_ID" {
			return instance
		}
		return e.getenv(k)
	}
	cfg, err := config.Load(config.Options{Env: getenv, ProjectFile: config.FindProjectFile(dir)})
	if err != nil {
		e.t.Fatalf("config.Load(%s): %v", dir, err)
	}
	cfg.Defaults.Harness = "fake"
	s, err := Open(e.ctx, Options{Dir: dir, API: e.api, Config: cfg, Getenv: getenv, Hints: HintsMCP})
	if err != nil {
		e.t.Fatalf("Open(%s, %s): %v", dir, instance, err)
	}
	e.t.Cleanup(func() { s.Close() })
	return s
}

func TestDetectRepoKeyNormalization(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		remote bool
	}{
		{"https://github.com/Vitarb/swarm.git", "github.com/Vitarb/swarm", true},
		{"git@github.com:Vitarb/swarm.git", "github.com/Vitarb/swarm", true},
		{"ssh://git@github.com/Vitarb/swarm/", "github.com/Vitarb/swarm", true},
		{"https://user:secret@GitLab.com/org/proj.git", "gitlab.com/org/proj", true},
		{"file:///tmp/bare.git", "/tmp/bare.git", false},
		{"/tmp/bare.git", "/tmp/bare.git", false},
	}
	for _, tc := range cases {
		got, rem := NormalizeRepoURL(tc.in)
		if got != tc.want || rem != tc.remote {
			t.Errorf("NormalizeRepoURL(%q) = (%q, %v), want (%q, %v)", tc.in, got, rem, tc.want, tc.remote)
		}
	}
}

// TestV5CrossWorktreeJoinPinningAndClosedRunSafety covers P0 #1 and P0 #2:
// Worktree B already has an open run (runB) when it discovers and joins A's
// run (runA). While joined, every operation from B targets runA (never runB).
// When A closes runA, B fails cleanly with an actionable error instead of
// silently mutating or closing runB, and join_run(leave: true) unsticks B.
func TestV5ImplicitRepoAttachment(t *testing.T) {
	e := newEnv(t, map[string]string{
		"app.txt":    "base\n",
		"swarm.toml": fakeFlowProject("none"),
	})
	lead := openWorktree(e, e.repo, "lead-a")
	initial, err := lead.Spawn(e.ctx, SpawnRequest{
		ID: "first", Goal: "shared goal", MaxTasks: 30, Hold: true, Task: "lead's gate",
	})
	if err != nil {
		t.Fatal(err)
	}

	wt := addWorktree(t, e.repo, "peer-b")
	peer := openWorktree(e, wt, "peer-b")
	if err := os.WriteFile(filepath.Join(wt, "app.txt"), []byte("sibling checkpoint\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		req  SpawnRequest
		want string
	}{
		{SpawnRequest{Goal: "different goal", Task: "work"}, "already open (goal"},
		{SpawnRequest{MaxTasks: 31, Task: "work"}, "already open with max_tasks=30"},
	} {
		if _, err := peer.Spawn(e.ctx, tc.req); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("spawn with conflicting settings = %v, want %q", err, tc.want)
		}
	}
	if cur := peer.loadSessionCursors(); cur.JoinedRun != "" || len(cur.RunMembers) != 0 {
		t.Fatalf("conflicting spawn created membership: %+v", cur)
	}

	spawned, err := peer.Spawn(e.ctx, SpawnRequest{ID: "peer-gate", Task: "peer's gate", Hold: true})
	if err != nil || spawned.Run != initial.Run || spawned.By != "lead:peer-b" || spawned.ProposedBy != "lead:peer-b" {
		t.Fatalf("peer spawn = %+v (%v)", spawned, err)
	}
	checkAttachmentWarning(t, spawned.Warnings, initial.Run)
	rid := model.RunID(initial.Run)
	cur := peer.loadSessionCursors()
	if cur.JoinedRun != rid || cur.ActiveRun != rid || cur.RunMembers[rid].Status != model.MemberActive {
		t.Fatalf("peer cursors = %+v", cur)
	}

	view, err := e.api.Run(e.ctx, rid, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	task := view.Run.Task("peer-gate")
	if task.Spec.Base == nil || task.Spec.Base.Tree == view.Run.Base.Tree {
		t.Fatalf("missing sibling checkpoint: task=%+v run base=%+v", task.Spec, view.Run.Base)
	}
	got, err := e.objects.Has(e.ctx, task.Spec.Base.Commit)
	if err != nil || len(got) != 1 {
		t.Fatalf("checkpoint %s in server store = %v (%v)", task.Spec.Base.Commit, got, err)
	}
	wait, err := lead.Wait(e.ctx, WaitRequest{TimeoutSeconds: 3})
	if err != nil || len(wait.PeerUpdates) != 1 || wait.PeerUpdates[0].Member != "peer-b" ||
		wait.PeerUpdates[0].Action != "joined" || wait.PeerUpdates[0].Status != "active" {
		t.Fatalf("lead wait = %+v (%v)", wait, err)
	}
	if slices.ContainsFunc(wait.Gates, func(g Agent) bool { return g.ID == "peer-gate" }) {
		t.Fatalf("active peer's unrelated gate interrupted lead: %+v", wait.Gates)
	}

	batchPeer := openWorktree(e, addWorktree(t, e.repo, "batch-c"), "batch-c")
	batch, err := batchPeer.SpawnBatch(e.ctx, SpawnBatchRequest{Tasks: []BatchTaskSpec{
		{ID: "batch-gate", Hold: true, Task: "batch work"},
	}})
	if err != nil || batch.Run != initial.Run {
		t.Fatalf("peer batch = %+v (%v)", batch, err)
	}
	checkAttachmentWarning(t, batch.Warnings, initial.Run)

	flowPeer := openWorktree(e, addWorktree(t, e.repo, "flow-d"), "flow-d")
	flowReq := SpawnFlowRequest{Flow: "plan-review", Task: "design metrics", Preview: true}
	preview, err := flowPeer.SpawnFlow(e.ctx, flowReq)
	if err != nil || preview.Run != initial.Run || len(preview.Warnings) > 0 {
		t.Fatalf("peer flow preview = %+v (%v)", preview, err)
	}
	if cur := flowPeer.loadSessionCursors(); cur.JoinedRun != "" || len(cur.RunMembers) != 0 {
		t.Fatalf("flow preview created membership: %+v", cur)
	}
	flowReq.Preview = false
	flow, err := flowPeer.SpawnFlow(e.ctx, flowReq)
	if err != nil || flow.Run != initial.Run {
		t.Fatalf("peer flow = %+v (%v)", flow, err)
	}
	checkAttachmentWarning(t, flow.Warnings, initial.Run)
}

func checkAttachmentWarning(t *testing.T, warnings []string, run string) {
	t.Helper()
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return strings.Contains(w, "attached to existing repo run "+run) &&
			strings.Contains(w, "lead-a") && strings.Contains(w, "new_run: true")
	}) {
		t.Fatalf("attachment warning for %s missing: %v", run, warnings)
	}
	if joined := strings.Join(warnings, "\n"); !strings.Contains(joined, "scope overlap was unevaluated") || !strings.Contains(joined, "join_run(focus, scope)") {
		t.Fatalf("warning did not explain how to evaluate overlap: %v", warnings)
	}
}

func TestV5ImplicitRepoAttachmentAmbiguityAndIsolation(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	leadA := openWorktree(e, e.repo, "lead-a")
	leadB := openWorktree(e, addWorktree(t, e.repo, "lead-b"), "lead-b")
	peer := openWorktree(e, addWorktree(t, e.repo, "peer-c"), "peer-c")
	a, err := leadA.Spawn(e.ctx, SpawnRequest{Goal: "first goal", Hold: true, Task: "A"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := leadB.Spawn(e.ctx, SpawnRequest{NewRun: true, Goal: "second goal", Hold: true, Task: "B"})
	if err != nil || b.Run == a.Run || len(b.Warnings) != 0 {
		t.Fatalf("new_run in unjoined sibling = %+v (%v)", b, err)
	}
	_, err = peer.Spawn(e.ctx, SpawnRequest{Hold: true, Task: "ambiguous work"})
	if err == nil {
		t.Fatal("implicit spawn with two repo runs succeeded")
	}
	for _, want := range []string{a.Run, b.Run, "lead-a", "lead-b", "first goal", "second goal", `run: "<id>"`, "join_run", "new_run: true"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ambiguity error %q is missing %q", err, want)
		}
	}
	if cur := peer.loadSessionCursors(); cur.JoinedRun != "" || len(cur.RunMembers) != 0 {
		t.Fatalf("ambiguous spawn created membership: %+v", cur)
	}
	_, err = leadA.Spawn(e.ctx, SpawnRequest{Hold: true, Task: "owner's ambiguous work"})
	mustErr(t, err, "multiple open repo runs", a.Run, b.Run)
	_, err = leadA.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "plan-review", Task: "ambiguous preview", Preview: true})
	mustErr(t, err, "multiple open repo runs", a.Run, b.Run)
	byDependency, err := leadA.Spawn(e.ctx, SpawnRequest{Task: "pinned by dependency", Ref: []string{a.ID}, Hold: true})
	if err != nil || byDependency.Run != a.Run {
		t.Fatalf("dependency pin with multiple repo runs: %+v (%v)", byDependency, err)
	}
	if _, err := leadA.JoinRun(e.ctx, JoinRunRequest{Run: a.Run}); err != nil {
		t.Fatal(err)
	}
	byJoin, err := leadA.Spawn(e.ctx, SpawnRequest{Task: "pinned by explicit join", Hold: true})
	if err != nil || byJoin.Run != a.Run {
		t.Fatalf("join pin with multiple repo runs: %+v (%v)", byJoin, err)
	}
	pinned, err := peer.Spawn(e.ctx, SpawnRequest{Run: a.Run, Hold: true, Task: "explicit work"})
	if err != nil || pinned.Run != a.Run || pinned.By != "lead:peer-c" {
		t.Fatalf("explicit run selection = %+v (%v)", pinned, err)
	}
}

func TestV5CrossWorktreeJoinPinningAndClosedRunSafety(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	e.startNode("n1")
	wtB := addWorktree(t, e.repo, "feature-b")

	sessA := openWorktree(e, e.repo, "lead-a")
	sessB := openWorktree(e, wtB, "lead-b")

	if sessA.RepoKey() == "" || sessA.RepoKey() != sessB.RepoKey() {
		t.Fatalf("sibling worktrees RepoKey mismatch: A=%q B=%q", sessA.RepoKey(), sessB.RepoKey())
	}
	if sessA.ID() == sessB.ID() {
		t.Fatalf("sibling worktrees unexpectedly shared Session ID %q", sessA.ID())
	}
	if sessA.CheckoutID() == sessB.CheckoutID() {
		t.Fatalf("sibling worktrees unexpectedly shared CheckoutID %q", sessA.CheckoutID())
	}

	// B starts its own open run (runB) with an agent named "impl".
	agB, err := sessB.Spawn(e.ctx, SpawnRequest{
		ID:      "impl",
		Goal:    "B local track",
		Harness: "fake",
		Task:    "FAKE_WRITE:b_only.txt:from-b\nFAKE_RESULT:done-b",
	})
	if err != nil {
		t.Fatalf("B spawn: %v", err)
	}
	if _, err := sessB.Wait(e.ctx, WaitRequest{IDs: []string{"impl"}, TimeoutSeconds: 60}); err != nil {
		t.Fatal(err)
	}

	// A starts runA with an agent ALSO named "impl" (run-scoped IDs).
	agA, err := sessA.Spawn(e.ctx, SpawnRequest{
		ID:      "impl",
		Goal:    "A shared track",
		NewRun:  true,
		Harness: "fake",
		Task:    "FAKE_WRITE:a_shared.txt:from-a\nFAKE_RESULT:done-a",
	})
	if err != nil {
		t.Fatalf("A spawn: %v", err)
	}
	resA, err := sessA.Wait(e.ctx, WaitRequest{IDs: []string{"impl"}, TimeoutSeconds: 60})
	if err != nil || len(resA.Settled) != 1 || resA.Settled[0].Patch == nil {
		t.Fatalf("A wait impl: %+v (%v)", resA, err)
	}
	patchA := resA.Settled[0].Patch.SHA

	// B discovers BOTH runB and runA in Status.RepoRuns.
	stB0, err := sessB.Status(e.ctx, StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var repoRunIDs []string
	for _, rr := range stB0.RepoRuns {
		repoRunIDs = append(repoRunIDs, rr.ID)
	}
	if !slices.Contains(repoRunIDs, agA.Run) || !slices.Contains(repoRunIDs, agB.Run) {
		t.Fatalf("B RepoRuns = %v, want both %s and %s", repoRunIDs, agA.Run, agB.Run)
	}

	// B joins A's run as co-lead.
	jr, err := sessB.JoinRun(e.ctx, JoinRunRequest{
		Run:    agA.Run,
		Name:   "colead-b",
		Status: "active",
		Focus:  "assist track A",
		Scope:  []string{"a_shared.txt"},
	})
	if err != nil {
		t.Fatalf("B JoinRun: %v", err)
	}
	if jr.Run != agA.Run || jr.Member == nil || jr.Member.ID != "colead-b" || jr.Member.Status != "active" {
		t.Fatalf("JoinRun result = %+v", jr)
	}

	// Every operation from B now targets runA (NOT runB):
	// 1. Status focuses runA.
	stB1, err := sessB.Status(e.ctx, StatusRequest{})
	if err != nil || stB1.Run == nil || stB1.Run.ID != agA.Run {
		t.Fatalf("B Status after join: run=%+v err=%v, want %s", stB1.Run, err, agA.Run)
	}
	// 2. Inspect bare "impl" hits runA (not ambiguous with runB/impl!).
	inB, err := sessB.Inspect(e.ctx, InspectRequest{ID: "impl", View: ViewResult})
	if err != nil || !strings.Contains(inB.Text, "done-a") {
		t.Fatalf("B Inspect(impl) = %+v (%v), want done-a", inB, err)
	}
	// 3. Apply bare "impl" applies runA's patch into worktree B.
	apB, err := sessB.Apply(e.ctx, ApplyRequest{ID: "impl", ExpectedSHA: patchA})
	if err != nil || !slices.Contains(apB.Paths, "a_shared.txt") {
		t.Fatalf("B Apply(impl) = %+v (%v)", apB, err)
	}
	if data, err := os.ReadFile(filepath.Join(wtB, "a_shared.txt")); err != nil || strings.TrimSpace(string(data)) != "from-a" {
		t.Fatalf("wtB a_shared.txt = %q (%v)", data, err)
	}
	// 4. Spawn from B lands inside runA.
	spB, err := sessB.Spawn(e.ctx, SpawnRequest{
		ID:      "followup-b",
		Harness: "fake",
		Task:    "FAKE_RESULT:b-in-a",
	})
	if err != nil || spB.Run != agA.Run {
		t.Fatalf("B Spawn = %+v (%v), want run %s", spB, err, agA.Run)
	}
	// 5. Implicit Wait from B settles followup-b in runA.
	wB, err := sessB.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
	if err != nil || len(wB.Settled) != 1 || wB.Settled[0].Run != agA.Run || wB.Settled[0].ID != "followup-b" {
		t.Fatalf("B Wait = %+v (%v)", wB, err)
	}
	// 6. SpawnFlow preview from B targets runA.
	prevB, err := sessB.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "plan-review",
		Task:    "design follow-up",
		Preview: true,
	})
	if err != nil || !prevB.Preview || prevB.Run != agA.Run {
		t.Fatalf("B SpawnFlow preview = %+v (%v), want run %s", prevB, err, agA.Run)
	}

	// P0 #2: A force-closes runA while B is still joined.
	// First confirm bare close without force refuses while non-stale peer B is joined!
	if _, err := sessA.CloseRun(e.ctx, CloseRunRequest{}); err == nil {
		t.Fatal("A CloseRun without force succeeded while non-stale peer B was joined")
	}
	if _, err := sessA.CloseRun(e.ctx, CloseRunRequest{Force: true, Reason: "done"}); err != nil {
		t.Fatalf("A force CloseRun: %v", err)
	}

	// Now B's mutating calls MUST fail cleanly with actionable error and NEVER touch runB!
	if _, err := sessB.Spawn(e.ctx, SpawnRequest{Task: "FAKE_RESULT:should-fail", Harness: "fake"}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("B Spawn after joined run closed: err=%v, want closed error", err)
	}
	if _, err := sessB.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "plan-review", Task: "nope"}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("B SpawnFlow after joined run closed: err=%v, want closed error", err)
	}
	if _, err := sessB.CloseRun(e.ctx, CloseRunRequest{}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("B CloseRun after joined run closed: err=%v, want closed error", err)
	}

	// Verify runB is completely untouched and still open with only its 1 original agent!
	vB, err := e.api.Run(e.ctx, model.RunID(agB.Run), 0, 0)
	if err != nil || vB.Run.Status != model.StatusOpen || vB.Run.AgentTasks() != 1 {
		t.Fatalf("runB was unexpectedly mutated: status=%s agents=%d err=%v", vB.Run.Status, vB.Run.AgentTasks(), err)
	}

	// B leaves cleanly even though runA is closed.
	lv, err := sessB.JoinRun(e.ctx, JoinRunRequest{Leave: true})
	if err != nil || !lv.Left || lv.Run != agA.Run {
		t.Fatalf("B leave closed run = %+v (%v)", lv, err)
	}
}

func fakeFlowProject(deps string) string {
	if deps == "" {
		deps = "none"
	}
	return "[workspace]\ndeps = \"" + deps + "\"\n[defaults]\ntimeout_seconds = 120\nmemory_mib = 256\n"
}

func TestV5PlanningPeerGateAttributionAndRevisionSafety(t *testing.T) {
	e := newEnv(t, map[string]string{
		"internal/api/metrics.go": "package api\n",
		"README.md":               "base\n",
		"swarm.toml":              fakeFlowProject("none"),
	})
	e.startNode("n1")
	wtB := addWorktree(t, e.repo, "planner-b")

	sessA := openWorktree(e, e.repo, "lead-a")
	sessB := openWorktree(e, wtB, "planner-b")

	// A starts runA, claims scope internal/api, and finishes a writable agent.
	agA, err := sessA.Spawn(e.ctx, SpawnRequest{
		ID:      "base-impl",
		Goal:    "api refactor",
		Harness: "fake",
		Task:    "FAKE_WRITE:README.md:updated-by-a\nFAKE_RESULT:ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	resA0, err := sessA.Wait(e.ctx, WaitRequest{IDs: []string{"base-impl"}, TimeoutSeconds: 60})
	if err != nil || len(resA0.Settled) != 1 || resA0.Settled[0].Patch == nil {
		t.Fatalf("A wait base-impl: %+v (%v)", resA0, err)
	}
	patchSHA := resA0.Settled[0].Patch.SHA

	if _, err := sessA.JoinRun(e.ctx, JoinRunRequest{
		Run:   agA.Run,
		Focus: "api endpoints",
		Scope: []string{"internal/api"},
	}); err != nil {
		t.Fatalf("A update focus/scope: %v", err)
	}

	// B declares planning status and an overlapping scope before spawning.
	jrB, err := sessB.JoinRun(e.ctx, JoinRunRequest{
		Run:    agA.Run,
		Name:   "metrics",
		Status: "planning",
		Focus:  "add prometheus metrics",
		Scope:  []string{"internal/api/metrics.go"},
	})
	if err != nil {
		t.Fatalf("B JoinRun: %v", err)
	}
	if jrB.Member == nil || jrB.Member.Status != "planning" {
		t.Fatalf("member = %+v, want planning status", jrB.Member)
	}
	if len(jrB.Overlaps) == 0 {
		t.Fatalf("expected overlap detected on join, got none")
	}

	// P0 #3 part 1: A's Wait wakes immediately with peer_updates carrying scope + overlaps!
	wA1, err := sessA.Wait(e.ctx, WaitRequest{TimeoutSeconds: 5})
	if err != nil || len(wA1.PeerUpdates) == 0 {
		t.Fatalf("A Wait did not surface planner join peer_update: %+v (%v)", wA1, err)
	}
	pu := wA1.PeerUpdates[len(wA1.PeerUpdates)-1]
	if pu.Member != "metrics" || pu.Action != "joined" || pu.Status != "planning" || len(pu.Overlaps) == 0 {
		t.Fatalf("unexpected peer_update: %+v", pu)
	}

	// P1 #12: Joined planner with 0 tasks calls Wait(wait_messages: true) and wakes on A's note.
	msgCh := make(chan *WaitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		r, err := sessB.Wait(e.ctx, WaitRequest{WaitMessages: true, TimeoutSeconds: 15})
		if err != nil {
			errCh <- err
			return
		}
		msgCh <- r
	}()
	time.Sleep(150 * time.Millisecond)
	if _, err := sessA.Message(e.ctx, MessageRequest{To: "lead:metrics", Text: "hold off on metrics.go until wave 2"}); err != nil {
		t.Fatalf("A message lead:metrics: %v", err)
	}
	select {
	case err := <-errCh:
		t.Fatalf("B WaitMessages error: %v", err)
	case wB := <-msgCh:
		if len(wB.Messages) != 1 || wB.Messages[0].Run != agA.Run || !strings.Contains(wB.Messages[0].Body, "wave 2") {
			t.Fatalf("B WaitMessages result = %+v", wB)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("B WaitMessages timed out")
	}

	if applied, err := sessB.Apply(e.ctx, ApplyRequest{ID: "base-impl", ExpectedSHA: patchSHA}); err != nil || !slices.Contains(applied.Paths, "README.md") {
		t.Fatalf("planning member apply = %+v (%v)", applied, err)
	}

	// Planning status leaves the standard flow defaults in place.
	fl, err := sessB.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "implement-review",
		Prefix:  "met",
		Task:    "FAKE_WRITE:metrics.txt:added\nFAKE_RESULT:metrics added",
		Preview: true,
	})
	if err != nil {
		t.Fatalf("planning member flow preview: %v", err)
	}
	for _, step := range fl.Tasks {
		if step.Hold != (step.ID == "met-fix") {
			t.Fatalf("unexpected flow hold: %+v", step)
		}
	}

	gate, err := sessB.Spawn(e.ctx, SpawnRequest{
		ID: "met-impl", Harness: "fake", Hold: true, Task: "FAKE_WRITE:metrics.txt:added",
	})
	if err != nil || gate.ProposedBy != "lead:metrics" {
		t.Fatalf("planning member's gate = %+v (%v)", gate, err)
	}

	wA2, err := sessA.Wait(e.ctx, WaitRequest{TimeoutSeconds: 10})
	if err != nil {
		t.Fatalf("A wait proposed gate: %v", err)
	}
	var proposed *Agent
	for i := range wA2.Gates {
		if wA2.Gates[i].ID == "met-impl" {
			proposed = &wA2.Gates[i]
			break
		}
	}
	if proposed == nil || proposed.ProposedBy != "lead:metrics" || !proposed.ReadyGate {
		t.Fatalf("A Wait did not bubble up planner proposed gate: gates=%+v", wA2.Gates)
	}

	// A inspects the proposed gate's stored prompt via ViewPrompt.
	pr, err := sessA.Inspect(e.ctx, InspectRequest{ID: "met-impl", View: ViewPrompt})
	if err != nil || !strings.Contains(pr.Text, "metrics.txt") {
		t.Fatalf("Inspect(met-impl, prompt) = %+v (%v)", pr, err)
	}

	// P0 #10: Releasing another member's gate without expected_rev refuses;
	// releasing with stale expected_rev after planner edits conflicts cleanly!
	release := false
	if _, err := sessA.Update(e.ctx, UpdateRequest{ID: "met-impl", Hold: &release}); err == nil || !strings.Contains(err.Error(), "expected_rev") {
		t.Fatalf("cross-member gate release without expected_rev: err=%v", err)
	}
	oldRev := proposed.SpecRev
	// Planner edits its own held gate, bumping SpecRev.
	updB, err := sessB.Update(e.ctx, UpdateRequest{ID: "met-impl", PromptAppend: "\nFAKE_RESULT:revised"})
	if err != nil || updB.SpecRev <= oldRev {
		t.Fatalf("planner edit held gate = %+v (%v)", updB, err)
	}
	// A tries releasing with stale oldRev -> server conflict!
	if _, err := sessA.Update(e.ctx, UpdateRequest{ID: "met-impl", Hold: &release, ExpectedRev: oldRev}); err == nil {
		t.Fatal("stale expected_rev release unexpectedly succeeded")
	}
	// A edits B's gate, becoming the last author without changing who proposed it.
	updA, err := sessA.Update(e.ctx, UpdateRequest{ID: "met-impl", PromptAppend: "\nFAKE_RESULT:reviewed", ExpectedRev: updB.SpecRev})
	if err != nil || updA.ProposedBy != "lead:metrics" {
		t.Fatalf("A edit of B's gate = %+v (%v)", updA, err)
	}
	if _, err := sessB.Update(e.ctx, UpdateRequest{ID: "met-impl", Hold: &release}); err == nil || !strings.Contains(err.Error(), "expected_rev") {
		t.Fatalf("original proposer releasing after another member edited: %v", err)
	}
	relB, err := sessB.Update(e.ctx, UpdateRequest{ID: "met-impl", Hold: &release, ExpectedRev: updA.SpecRev})
	if err != nil || relB.Hold {
		t.Fatalf("release with current rev failed: %+v (%v)", relB, err)
	}

}

// TestV5IndependentCheckoutReceiptsAndCheckoutLock covers P0 #5, P0 #6, and P0 #7:
// - Worktree A and Worktree B apply the same patch and record independent receipts.
// - Two sessions sharing one checkout with distinct XDG_CACHE_HOME serialize under .git/swarm-checkout.lock.
// - A stale attempt receipt racing with Retry is rejected server-side.
func TestV5IndependentCheckoutReceiptsAndCheckoutLock(t *testing.T) {
	e := newEnv(t, map[string]string{"shared.txt": "v0\n"})
	e.startNode("n1")
	wtB := addWorktree(t, e.repo, "wt-receipt-b")

	sessA := openWorktree(e, e.repo, "lead-a")
	sessB := openWorktree(e, wtB, "lead-b")

	ag, err := sessA.Spawn(e.ctx, SpawnRequest{
		ID:      "work",
		Harness: "fake",
		Task:    "FAKE_WRITE:shared.txt:v1\nFAKE_RESULT:ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	wA, err := sessA.Wait(e.ctx, WaitRequest{IDs: []string{"work"}, TimeoutSeconds: 60})
	if err != nil || len(wA.Settled) != 1 || wA.Settled[0].Patch == nil {
		t.Fatalf("wait work: %+v (%v)", wA, err)
	}
	sha := wA.Settled[0].Patch.SHA

	if _, err := sessB.JoinRun(e.ctx, JoinRunRequest{Run: ag.Run, Name: "b-lead", Status: "active"}); err != nil {
		t.Fatal(err)
	}

	// Both worktrees apply the same patch independently!
	if _, err := sessA.Apply(e.ctx, ApplyRequest{ID: "work", ExpectedSHA: sha}); err != nil {
		t.Fatalf("A apply: %v", err)
	}
	if _, err := sessB.Apply(e.ctx, ApplyRequest{ID: "work", ExpectedSHA: sha}); err != nil {
		t.Fatalf("B apply: %v", err)
	}
	// Repeating apply in the same checkout is refused.
	if _, err := sessA.Apply(e.ctx, ApplyRequest{ID: "work", ExpectedSHA: sha}); err == nil || !strings.Contains(err.Error(), "already applied") {
		t.Fatalf("repeat apply in A: err=%v", err)
	}

	// Inspect shows AppliedHere=true and 2 distinct checkout receipts in AppliedIn.
	inA, err := sessA.Inspect(e.ctx, InspectRequest{ID: "work", View: ViewStatus})
	if err != nil || !inA.Agent.AppliedHere || len(inA.Agent.AppliedIn) != 2 {
		t.Fatalf("inspect after dual apply: %+v (%v)", inA.Agent, err)
	}

	// P0 #6: Two sessions sharing e.repo with distinct Cache dirs contend on the
	// same canonical <gitDir>/swarm-checkout.lock!
	s1, err := Open(e.ctx, Options{Dir: e.repo, Cache: t.TempDir(), API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Open(e.ctx, Options{Dir: e.repo, Cache: t.TempDir(), API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}
	if s1.gitDir == "" || s1.gitDir != s2.gitDir {
		t.Fatalf("expected shared gitDir, got s1=%q s2=%q", s1.gitDir, s2.gitDir)
	}
	locked := make(chan struct{})
	releaseLock := make(chan struct{})
	s2Acquired := make(chan struct{})
	go func() {
		_ = s1.withCheckoutLock(e.ctx, func() error {
			close(locked)
			<-releaseLock
			return nil
		})
	}()
	<-locked
	go func() {
		_ = s2.withCheckoutLock(e.ctx, func() error {
			close(s2Acquired)
			return nil
		})
	}()
	select {
	case <-s2Acquired:
		t.Fatal("s2 acquired checkout lock while s1 still held it!")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseLock)
	select {
	case <-s2Acquired:
	case <-time.After(3 * time.Second):
		t.Fatal("s2 did not acquire checkout lock after s1 released it")
	}

	// P0 #7: Stale attempt receipt rejected server-side after a co-lead retries.
	agF, err := sessA.Spawn(e.ctx, SpawnRequest{
		ID:      "flaky",
		Harness: "fake",
		Task:    "FAKE_WRITE:flaky.txt:partial\nFAKE_EXIT:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	var flakySettled *Agent
	for range 4 {
		wF, err := sessA.Wait(e.ctx, WaitRequest{IDs: []string{"flaky"}, TimeoutSeconds: 60})
		if err != nil {
			t.Fatalf("wait flaky: %v", err)
		}
		if len(wF.Settled) == 1 {
			flakySettled = &wF.Settled[0]
			break
		}
	}
	if flakySettled == nil || flakySettled.Patch == nil {
		t.Fatalf("flaky did not settle with patch: %+v", flakySettled)
	}
	vF, err := e.api.Run(e.ctx, model.RunID(agF.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	staleAttempt := vF.Run.Deciding(vF.Run.Tasks["flaky"]).ID
	stalePatch := vF.Run.Deciding(vF.Run.Tasks["flaky"]).Result.Patch.Digest

	// B retries flaky with a fixed task -> attempt 2 replaces attempt 1!
	fixed := "FAKE_WRITE:flaky.txt:good\nFAKE_RESULT:ok"
	if _, err := sessB.Retry(e.ctx, RetryRequest{ID: "flaky", Task: &fixed}); err != nil {
		t.Fatalf("B retry flaky: %v", err)
	}
	if _, err := sessB.Wait(e.ctx, WaitRequest{IDs: []string{"flaky"}, TimeoutSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	// Submitting a receipt referencing staleAttempt MUST fail server-side!
	opA, err := sessA.memberOpContext(e.ctx, vF, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = opA.api.Applied(e.ctx, model.RunID(agF.Run), api.AppliedRequest{
		Attempt:  staleAttempt,
		Tasks:    []model.TaskID{"flaky"},
		Patch:    stalePatch,
		Checkout: sessA.CheckoutID(),
	})
	if err == nil {
		t.Fatal("server accepted stale attempt receipt after retry!")
	}
}

// TestV5ConcurrentSessionMCPSafety covers P0 #9: concurrent Wait, JoinRun,
// Status, and Message calls on one shared Session run cleanly under -race.
func TestV5ConcurrentSessionMCPSafety(t *testing.T) {
	e := newEnv(t, map[string]string{"f.txt": "x\n"})
	e.startNode("n1")
	s := openWorktree(e, e.repo, "shared-mcp")

	ag, err := s.Spawn(e.ctx, SpawnRequest{
		ID:      "long",
		Harness: "fake",
		Task:    "FAKE_SLEEP:1\nFAKE_RESULT:done",
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	wg.Go(func() {
		_, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"long"}, TimeoutSeconds: 30})
		if err != nil {
			errs <- err
		}
	})
	wg.Go(func() {
		for range 5 {
			if _, err := s.Status(e.ctx, StatusRequest{}); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Go(func() {
		for i := range 3 {
			if _, err := s.JoinRun(e.ctx, JoinRunRequest{
				Run:   ag.Run,
				Focus: strings.Repeat("x", i+1),
				Scope: []string{"f.txt"},
			}); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Session error: %v", err)
	}
}

// TestV5DepsBindCrossWorktreePolicy covers P1 #14: read-only tasks from a
// sibling worktree succeed on a deps=bind run, while writable tasks are refused.
func TestV5DepsBindCrossWorktreePolicy(t *testing.T) {
	e := newEnv(t, map[string]string{
		"a.txt":      "base\n",
		"swarm.toml": fakeFlowProject("bind"),
	})
	wtB := addWorktree(t, e.repo, "bind-b")

	sessA := openWorktree(e, e.repo, "lead-a")
	e.startNode(string(sessA.NodeID()))
	sessB := openWorktree(e, wtB, "lead-b")

	agA, err := sessA.Spawn(e.ctx, SpawnRequest{
		ID:      "origin-task",
		Harness: "fake",
		Task:    "FAKE_RESULT:ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessB.JoinRun(e.ctx, JoinRunRequest{Run: agA.Run, Name: "b-co", Status: "active"}); err != nil {
		t.Fatal(err)
	}

	// Read-only task from worktree B is allowed on deps=bind.
	if _, err := sessB.Spawn(e.ctx, SpawnRequest{
		ID:       "ro-from-b",
		Harness:  "fake",
		ReadOnly: new(true),
		Task:     "FAKE_RESULT:mapped",
	}); err != nil {
		t.Fatalf("read-only cross-worktree spawn on deps=bind failed: %v", err)
	}

	// Writable task from worktree B is refused cleanly.
	if _, err := sessB.Spawn(e.ctx, SpawnRequest{
		ID:      "rw-from-b",
		Harness: "fake",
		Task:    "FAKE_WRITE:a.txt:bad",
	}); err == nil || !strings.Contains(err.Error(), "deps=bind") {
		t.Fatalf("expected deps=bind refusal for cross-worktree writable spawn, got %v", err)
	}
}

// TestV5FlowsScoutBuildPreviewAndCompareJudgeIsolation covers P1 #15, P1 #16,
// and P1 #17:
// - implement-review preview creates zero runs/snapshots and wires top-level from onto builders.
// - compare-judge marks options Isolated: true so options cannot cross-message via peers.
// - Reviewer finishing without /publish/review.md leaves upstream impl patch visible in LeadAttention.
func TestV5FlowsImplementReviewPreviewAndCompareJudgeIsolation(t *testing.T) {
	e := newEnv(t, map[string]string{
		"main.go":    "package main\n",
		"swarm.toml": fakeFlowProject("none"),
	})
	e.startNode("n1")
	s := openWorktree(e, e.repo, "flow-lead")

	// Preview BEFORE any run exists must be 100% side-effect-free (no runs created!).
	prev, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "implement-review",
		Prefix:  "feat",
		Task:    "add feature",
		Preview: true,
		Slices: []FlowSlice{
			{ID: "api", Task: "build api"},
			{ID: "cli", Task: "build cli"},
		},
	})
	if err != nil {
		t.Fatalf("preview implement-review: %v", err)
	}
	if !prev.Preview || prev.TaskCount != 5 || prev.Run != "" {
		t.Fatalf("unexpected preview: %+v", prev)
	}
	runsAfterPreview, err := e.api.Runs(e.ctx, s.ID())
	if err != nil || len(runsAfterPreview) != 0 {
		t.Fatalf("preview created side-effect runs: %+v (%v)", runsAfterPreview, err)
	}

	// Spawn an upstream base task x, then preview implement-review with top-level from: [x].
	x, err := s.Spawn(e.ctx, SpawnRequest{
		ID:      "x",
		Harness: "fake",
		Task:    "FAKE_WRITE:x.txt:base\nFAKE_RESULT:x done",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"x"}, TimeoutSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	prevFrom, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "implement-review",
		Prefix:  "ir",
		Task:    "extend x",
		From:    []string{"x"},
		Preview: true,
		Slices: []FlowSlice{
			{ID: "a", Task: "slice a"},
			{ID: "b", Task: "slice b"},
		},
	})
	if err != nil {
		t.Fatalf("preview implement-review with from: %v", err)
	}
	for _, tk := range prevFrom.Tasks {
		if tk.ID == "ir-a" || tk.ID == "ir-b" {
			if !slices.Contains(tk.From, "x") {
				t.Errorf("builder %s missing propagated from=[x]: %+v", tk.ID, tk)
			}
		}
		if tk.ID == "ir-fix" && !tk.Hold {
			t.Errorf("implement-review fix %s should default to hold=true", tk.ID)
		}
	}

	// Compare-judge in scratch run (workspace: "none") marks options Isolated: true.
	scratchDir := t.TempDir()
	scratchCfg, err := config.Load(config.Options{Env: e.getenv})
	if err != nil {
		t.Fatal(err)
	}
	scratchCfg.Defaults.Harness = "fake"
	scratchSess, err := Open(e.ctx, Options{Dir: scratchDir, API: e.api, Config: scratchCfg, Getenv: e.getenv, Hints: HintsMCP})
	if err != nil {
		t.Fatal(err)
	}
	cmpRes, err := scratchSess.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:      "compare-judge",
		Prefix:    "cj",
		Workspace: "none",
		Task:      "pick storage format",
		Slices: []FlowSlice{
			{ID: "opt1", Harness: "fake", Task: "FAKE_PUBLISH:proposal.md:opt1\nFAKE_RESULT:opt1"},
			{ID: "opt2", Harness: "fake", Task: "FAKE_PUBLISH:proposal.md:opt2\nFAKE_RESULT:opt2"},
		},
	})
	if err != nil {
		t.Fatalf("compare-judge scratch: %v", err)
	}
	vCmp, err := e.api.Run(e.ctx, model.RunID(cmpRes.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !vCmp.Run.Tasks["cj-opt1"].Spec.Isolated || !vCmp.Run.Tasks["cj-opt2"].Spec.Isolated {
		t.Fatalf("compare-judge options not marked Isolated: true")
	}
	if peers := vCmp.Run.EligiblePeers("cj-opt1", false); len(peers) != 0 {
		t.Fatalf("isolated compare-judge option saw peers: %+v", peers)
	}

	// P1 #16: implement-review where reviewer finishes without /publish/review.md
	// still surfaces upstream impl unapplied patch in LeadAttention even though fix is held!
	ir, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:   "implement-review",
		Prefix: "ir",
		Run:    x.Run,
		Task:   "FAKE_WRITE:ir.txt:done\nFAKE_RESULT:done",
	})
	if err != nil {
		t.Fatalf("spawn implement-review: %v", err)
	}
	// Replace prompt overrides or wait for fake harness: fake harness ignores prose lines
	// and executes FAKE_WRITE/FAKE_RESULT directives embedded in Task!
	resIR, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"ir-impl", "ir-review"}, All: true, TimeoutSeconds: 60})
	if err != nil || resIR.TimedOut {
		t.Fatalf("wait ir-impl + ir-review: %+v (%v)", resIR, err)
	}
	vIR, err := e.api.Run(e.ctx, model.RunID(ir.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	hasUnappliedImpl := false
	for _, attn := range vIR.Run.LeadAttention() {
		if attn.Agent == "ir-impl" && attn.Kind == model.AttnUnapplied {
			hasUnappliedImpl = true
		}
	}
	if !hasUnappliedImpl {
		t.Fatalf("held ir-fix suppressed LeadAttention for unapplied ir-impl: %+v", vIR.Run.LeadAttention())
	}
	_ = context.Background()
}

// TestV5ReviewFixes covers regression scenarios for the v5 review findings:
//  1. join_run(remove_member, expected_rev) forwards expected_rev to remove a non-stale member.
//  2. join_run(leave: true) cleanly clears local JoinedRun even after another co-lead
//     removed or took over the member slot (never trapping the caller on 409/403).
//  3. Cross-member gate release checks LastAuthor (Task.UpdatedBy), so if A creates a
//     held gate and B edits its prompt, A must inspect and pass expected_rev to release it.
//  4. CleanupEphemeral departs all joined runs and removes the ephemeral cursor file.
func TestV5ReviewFixes(t *testing.T) {
	e := newEnv(t, map[string]string{"a.txt": "hello\n"})
	dirA := e.repo
	dirB := addWorktree(t, e.repo, "wt-review-fixes")

	sessA := openWorktree(e, dirA, "lead-a")
	sessB := openWorktree(e, dirB, "lead-b")

	// 1. A starts a run with a held gate g1; B joins as co-lead.
	g1, err := sessA.Spawn(e.ctx, SpawnRequest{
		ID: "g1", Task: "FAKE_RESULT:original", Hold: true,
	})
	if err != nil {
		t.Fatalf("A spawn g1: %v", err)
	}
	joinB, err := sessB.JoinRun(e.ctx, JoinRunRequest{
		Run: g1.Run, Name: "beta", Status: string(model.MemberActive), Focus: "edits",
	})
	if err != nil {
		t.Fatalf("B join: %v", err)
	}

	// 2. B edits g1's prompt -> Task.UpdatedBy becomes "lead:beta".
	editedPrompt := "FAKE_RESULT:edited-by-beta"
	updB, err := sessB.Update(e.ctx, UpdateRequest{
		ID: "g1", Task: &editedPrompt,
	})
	if err != nil {
		t.Fatalf("B update g1: %v", err)
	}

	// Now A (original creator!) tries to release g1 WITHOUT expected_rev -> MUST FAIL!
	holdFalse := false
	if _, err := sessA.Update(e.ctx, UpdateRequest{ID: "g1", Hold: &holdFalse}); err == nil || !strings.Contains(err.Error(), "lead:beta") {
		t.Fatalf("A releasing gate edited by B without expected_rev should fail naming lead:beta, got %v", err)
	}
	// Passing expected_rev matching B's edit succeeds cleanly!
	if _, err := sessA.Update(e.ctx, UpdateRequest{ID: "g1", Hold: &holdFalse, ExpectedRev: updB.SpecRev}); err != nil {
		t.Fatalf("A releasing gate with expected_rev failed: %v", err)
	}

	// 3. A removes non-stale member "beta": fails without expected_rev, succeeds WITH expected_rev!
	if _, err := sessA.JoinRun(e.ctx, JoinRunRequest{Run: g1.Run, RemoveMember: "beta"}); err == nil {
		t.Fatalf("removing non-stale member without expected_rev should fail")
	}
	if rem, err := sessA.JoinRun(e.ctx, JoinRunRequest{
		Run: g1.Run, RemoveMember: "beta", ExpectedRev: joinB.Member.Rev,
	}); err != nil || rem.Removed != "beta" {
		t.Fatalf("removing non-stale member with expected_rev failed: %+v (%v)", rem, err)
	}

	// 4. B was already removed by A; B calling JoinRun{Leave: true} must NOT error
	//    on 409 Conflict and must clear its local JoinedRun!
	if lr, err := sessB.JoinRun(e.ctx, JoinRunRequest{Leave: true}); err != nil || !lr.Left {
		t.Fatalf("B leaving after already removed by A failed: %+v (%v)", lr, err)
	}
	if curB := sessB.loadSessionCursors(); curB.JoinedRun != "" {
		t.Fatalf("B still pinned to JoinedRun=%q after leave", curB.JoinedRun)
	}

	// 5. Same check for takeover: C joins as "gamma", D takes over "gamma" with expected_rev,
	//    and C calling JoinRun{Leave: true} must NOT fail on 403 Forbidden and must clear JoinedRun!
	sessC := openWorktree(e, dirB, "lead-c")
	sessD := openWorktree(e, dirB, "lead-d")
	joinC, err := sessC.JoinRun(e.ctx, JoinRunRequest{Run: g1.Run, Name: "gamma", Status: string(model.MemberPlanning)})
	if err != nil {
		t.Fatalf("C join: %v", err)
	}
	if _, err := sessD.JoinRun(e.ctx, JoinRunRequest{
		Run: g1.Run, Name: "gamma", Status: string(model.MemberActive),
		Takeover: true, ExpectedRev: joinC.Member.Rev,
	}); err != nil {
		t.Fatalf("D takeover gamma: %v", err)
	}
	if lr, err := sessC.JoinRun(e.ctx, JoinRunRequest{Leave: true}); err != nil || !lr.Left {
		t.Fatalf("C leaving after takeover failed: %+v (%v)", lr, err)
	}
	if curC := sessC.loadSessionCursors(); curC.JoinedRun != "" {
		t.Fatalf("C still pinned to JoinedRun=%q after leave", curC.JoinedRun)
	}

	// 6. CleanupEphemeral departs D from the run and removes D's cursor file.
	cPath := sessD.cursorFile()
	if _, err := os.Stat(cPath); err != nil {
		t.Fatalf("expected D cursor file %s to exist: %v", cPath, err)
	}
	sessD.CleanupEphemeral(e.ctx)
	if _, err := os.Stat(cPath); !os.IsNotExist(err) {
		t.Fatalf("CleanupEphemeral did not remove cursor file %s", cPath)
	}
	vAfter, err := e.api.Run(e.ctx, model.RunID(g1.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if vAfter.Run.Members["gamma"].Active() {
		t.Fatalf("CleanupEphemeral left gamma active on server")
	}
}

// TestV5SkipChecksFlowAndApplyGuard verifies that:
//  1. implement-review with parallel Slices marks intermediate slices SkipChecks=true
//     while leaving the downstream integrate task checked (SkipChecks=false).
//  2. Directly applying a SkipChecks=true task on a run with required checks fails
//     without Force=true and succeeds with Force=true reporting BypassedChecks.
func TestV5SkipChecksFlowAndApplyGuard(t *testing.T) {
	projectWithCheck := fakeFlowProject("none") + "\n[checks.test]\ncommand = \"true\"\nrequired = true\n"
	e := newEnv(t, map[string]string{
		"a.txt":      "base\n",
		"swarm.toml": projectWithCheck,
	})
	e.startNode("n1")
	s := openWorktree(e, e.repo, "skip-checks-lead")

	prev, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "implement-review",
		Prefix:  "sc",
		Task:    "parallel feature",
		Preview: true,
		Slices: []FlowSlice{
			{ID: "s1", Task: "slice 1"},
			{ID: "s2", Task: "slice 2"},
		},
	})
	if err != nil {
		t.Fatalf("preview implement-review: %v", err)
	}
	byID := map[string]FlowTaskPreview{}
	for _, tk := range prev.Tasks {
		byID[tk.ID] = tk
	}
	if !byID["sc-s1"].SkipChecks || !byID["sc-s2"].SkipChecks {
		t.Fatalf("parallel slices must have SkipChecks=true: s1=%+v s2=%+v", byID["sc-s1"], byID["sc-s2"])
	}
	if byID["sc-integrate"].SkipChecks || byID["sc-fix"].SkipChecks {
		t.Fatalf("integrate and fix must run checks (SkipChecks=false): integrate=%+v fix=%+v", byID["sc-integrate"], byID["sc-fix"])
	}

	// Spawn a single SkipChecks=true writable task on a run with required check "test".
	ag, err := s.Spawn(e.ctx, SpawnRequest{
		ID:         "unchecked-slice",
		Harness:    "fake",
		SkipChecks: true,
		Task:       "FAKE_WRITE:a.txt:edited\nFAKE_RESULT:slice done",
	})
	if err != nil {
		t.Fatalf("spawn skip_checks task: %v", err)
	}
	w, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"unchecked-slice"}, TimeoutSeconds: 60})
	if err != nil || len(w.Settled) != 1 || w.Settled[0].Patch == nil {
		t.Fatalf("wait unchecked-slice: %+v (%v)", w, err)
	}
	if len(w.Settled[0].Checks) != 0 {
		t.Fatalf("SkipChecks task should have 0 checks, got %+v", w.Settled[0].Checks)
	}
	sha := w.Settled[0].Patch.SHA

	// Direct apply without Force MUST refuse because required check "test" was skipped.
	if _, err := s.Apply(e.ctx, ApplyRequest{ID: ag.ID, ExpectedSHA: sha}); err == nil || !strings.Contains(err.Error(), "skipped") {
		t.Fatalf("expected apply guard error for SkipChecks task, got %v", err)
	}
	// Apply with Force succeeds and reports "test" in BypassedChecks.
	res, err := s.Apply(e.ctx, ApplyRequest{ID: ag.ID, ExpectedSHA: sha, Force: true})
	if err != nil {
		t.Fatalf("forced apply of SkipChecks task failed: %v", err)
	}
	if !slices.Equal(res.BypassedChecks, []string{"test"}) {
		t.Fatalf("BypassedChecks = %v, want [test]", res.BypassedChecks)
	}
}

// TestV5ReadOnlyCrossSessionRun covers read-only cross-session inspection:
// from an unrelated checkout another operator session may read a foreign run
// with Status(Run), Inspect(Run, ID) and Inspect(ID: "<run>/<task>") — the
// same access `swarm top --run` and `swarm ui` already have — while mutating
// commands keep refusing the foreign run until it is joined.
func TestV5ReadOnlyCrossSessionRun(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	e.startNode("n1")
	lead := e.session("lead")
	gate, err := lead.Spawn(e.ctx, SpawnRequest{ID: "gate", Task: "a gate", Hold: true, Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	runA := model.RunID(gate.Run)
	a1, err := lead.Spawn(e.ctx, SpawnRequest{ID: "a1", Task: "FAKE_RESULT:done", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if a1.Run != gate.Run {
		t.Fatalf("a1 landed in run %s, not %s", a1.Run, gate.Run)
	}
	if _, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{"a1"}, TimeoutSeconds: 60}); err != nil {
		t.Fatal(err)
	}

	// An unrelated checkout: another session and another repository.
	otherRepo := gitRepo(t, map[string]string{"x.txt": "x\n"})
	other, err := Open(e.ctx, Options{Dir: otherRepo, Session: "outsider", API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}

	// Read-only Status on the foreign run works and leaves cursors and
	// membership untouched.
	st, err := other.Status(e.ctx, StatusRequest{Run: string(runA)})
	if err != nil || st.Run == nil || st.Run.ID != string(runA) {
		t.Fatalf("Status(Run: foreign) = %+v, %v", st, err)
	}
	if cur := other.loadSessionCursors(); cur.JoinedRun != "" || cur.ActiveRun != "" || len(cur.RunMembers) != 0 || len(cur.Reported) != 0 {
		t.Fatalf("read-only status changed the outsider's cursors: %+v", cur)
	}

	// Inspect finds the agent by Run + bare id and by "<run>/<task>".
	in, err := other.Inspect(e.ctx, InspectRequest{Run: string(runA), ID: "a1"})
	if err != nil || in.Agent == nil || in.Agent.ID != "a1" {
		t.Fatalf("Inspect(Run, ID) = %+v, %v", in, err)
	}
	in, err = other.Inspect(e.ctx, InspectRequest{ID: string(runA) + "/a1"})
	if err != nil || in.Agent == nil || in.Agent.ID != "a1" {
		t.Fatalf("Inspect(qualified) = %+v, %v", in, err)
	}

	// A qualified id naming a different run than --run is a clear refusal.
	if _, err := other.Inspect(e.ctx, InspectRequest{Run: "r-conflict", ID: string(runA) + "/a1"}); err == nil ||
		!strings.Contains(err.Error(), "belongs to run") || !strings.Contains(err.Error(), "r-conflict") {
		t.Fatalf("Inspect with conflicting --run = %v", err)
	}

	// A read-only wait on the foreign run reports its settled agents without
	// recording them in the outsider's cursors.
	wres, err := other.Wait(e.ctx, WaitRequest{Run: string(runA), TimeoutSeconds: 30})
	if err != nil {
		t.Fatalf("Wait(Run: foreign): %v", err)
	}
	if len(wres.Settled) != 1 || wres.Settled[0].ID != "a1" {
		t.Fatalf("Wait(Run: foreign) settled = %+v", wres.Settled)
	}
	if cur := other.loadSessionCursors(); len(cur.Reported) != 0 || len(cur.ReportedState) != 0 {
		t.Fatalf("read-only wait recorded foreign settlements: %+v", cur)
	}

	// Mutating commands still refuse the foreign run.
	if _, err := other.Spawn(e.ctx, SpawnRequest{Run: string(runA), Task: "nope", Harness: "fake"}); err == nil ||
		!strings.Contains(err.Error(), "belongs to session") {
		t.Fatalf("cross-session Spawn = %v", err)
	}
	if _, err := other.CloseRun(e.ctx, CloseRunRequest{Run: string(runA)}); err == nil ||
		!strings.Contains(err.Error(), "belongs to session") {
		t.Fatalf("cross-session CloseRun = %v", err)
	}
}

// TestV5AttemptCannotReadForeignRun confirms attempt-mode isolation: an agent
// reads only its own run, whether a foreign run arrives via Run, a qualified
// "<run>/<task>" id, or Wait.
func TestV5AttemptCannotReadForeignRun(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	lead := e.session("lead")
	gate, err := lead.Spawn(e.ctx, SpawnRequest{ID: "gate", Task: "a gate", Hold: true, Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	runA := model.RunID(gate.Run)
	other, err := lead.Spawn(e.ctx, SpawnRequest{Workspace: "none", Goal: "another run", Task: "far gate", Hold: true, Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	runB := model.RunID(other.Run)
	if runA == runB {
		t.Fatal("expected two distinct runs")
	}

	getenv := func(k string) string {
		switch k {
		case envSocket:
			return "/dev/null"
		case envRun:
			return string(runA)
		case envTask:
			return "gate"
		case envAttempt:
			return "gate-1"
		case "HOME":
			return t.TempDir()
		}
		return ""
	}
	att, err := Open(e.ctx, Options{API: e.api, Getenv: getenv})
	if err != nil {
		t.Fatal(err)
	}
	if att.attempt == nil {
		t.Fatal("session did not open in attempt mode")
	}

	if _, err := att.Inspect(e.ctx, InspectRequest{Run: string(runB), ID: "far gate"}); err == nil {
		t.Fatal("attempt inspected a foreign run via Run")
	}
	if _, err := att.Inspect(e.ctx, InspectRequest{ID: string(runB) + "/far-gate"}); err == nil {
		t.Fatal("attempt inspected a foreign run via a qualified id")
	}
	if _, err := att.Status(e.ctx, StatusRequest{Run: string(runB)}); err == nil {
		t.Fatal("attempt statused a foreign run")
	}
	if _, err := att.Wait(e.ctx, WaitRequest{Run: string(runB), TimeoutSeconds: 5}); err == nil {
		t.Fatal("attempt waited on a foreign run")
	}
	// Its own run stays readable.
	if st, err := att.Status(e.ctx, StatusRequest{}); err != nil || st.Run == nil || st.Run.ID != string(runA) {
		t.Fatalf("attempt statusing its own run: %+v, %v", st, err)
	}
}
