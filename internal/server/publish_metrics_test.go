package server

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestRunSummaryAgentWork(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(withCheck(testSpec(), "unit", true))
	if s := h.e.Runs("")[0]; !s.Updated.Equal(s.Created) || s.Agents != 0 || s.TokenReported {
		t.Fatalf("new run %+v", s)
	}
	h.advance(time.Second)
	h.declare(run, Caller{}, managerReq("manager", 1))
	a := n.assigned()[0]
	n.start(a)
	h.declare(run, Caller{Attempt: a}, agentReq("child"))
	if _, err := h.e.Cancel(run, Caller{}, "child", "no longer needed"); err != nil {
		t.Fatal(err)
	}
	last := h.clock.Now()
	h.advance(time.Second)
	in, out := int64(70), int64(30)
	report := n.held[a]
	report.Progress.Usage = model.Usage{InputTokens: &in, OutputTokens: &out}
	n.held[a] = report
	n.poll()
	s := h.e.Runs("")[0]
	if s.Agents != 2 || s.Tokens != 100 || !s.TokenReported || s.TokenPartial || !s.Updated.Equal(last) {
		t.Fatalf("live progress %+v", s)
	}
	h.advance(time.Second)
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeDone, Usage: model.Usage{OutputTokens: &in}, Patch: donePatch("manager")})
	s = h.e.Runs("")[0]
	if s.Agents != 2 || s.Tokens != 70 || !s.TokenReported || !s.TokenPartial ||
		!s.Updated.Equal(h.clock.Now()) || s.Priority() != api.RunChecking || s.ExecutingAgents() != 0 {
		t.Fatalf("result and check %+v", s)
	}
	h.advance(time.Second)
	h.restart()
	if got := h.e.Runs("")[0]; !got.Updated.Equal(s.Updated) || got.Tokens != 70 || !got.TokenPartial || got.Agents != 2 {
		t.Fatalf("replayed run %+v", got)
	}
}

func TestRunSummaryAttentionWithoutNewEvents(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	a := n.assigned()[0]
	n.start(a)
	h.advance(time.Second)
	q, err := h.e.Post(run, Caller{Attempt: a}, api.MessageRequest{To: "lead", Kind: model.MsgQuestion, Body: "Which format?"})
	if err != nil {
		t.Fatal(err)
	}
	before := h.e.Runs("")[0]
	if before.Attention != 1 || before.AttentionKind != model.AttnQuestion || !before.Updated.Equal(h.clock.Now()) {
		t.Fatalf("question %+v", before)
	}
	h.setDecider(func(*model.Run, *Cluster, time.Time) Decision { panic("fault") })
	h.tick(time.Second)
	h.setDecider(Decide)
	if got := h.e.Runs("")[0]; got.Attention != 2 || got.AttentionKind != "fault" || got.Fault == "" || !got.Updated.Equal(before.Updated) {
		t.Errorf("fault and question %+v", got)
	}
	if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "a", Kind: model.MsgAnswer, ReplyTo: q.ID, Body: "CSV"}); err != nil {
		t.Fatal(err)
	}
	if got := h.e.Runs("")[0]; got.Attention != 0 || got.AttentionKind != "" || got.Fault != "" || !got.Updated.Equal(h.clock.Now()) {
		t.Errorf("recovered %+v", got)
	}
}

func TestRunSummaryGoal(t *testing.T) {
	for _, tc := range []struct{ goal, want string }{
		{"", "Measure worker overlap"},
		{"  \t", "Measure worker overlap"},
		{"Use the whole cluster", "Use the whole cluster"},
	} {
		h := newHarness(t)
		spec := testSpec()
		spec.Goal = tc.goal
		run := h.run(spec)
		first, second := agentReq("worker"), agentReq("audit")
		first.Title, second.Title = "Measure worker overlap", "Check the result"
		h.declare(run, Caller{}, first, second)
		if got := h.e.Runs("")[0].Goal; got != tc.want {
			t.Errorf("summary goal for %q = %q, want %q", tc.goal, got, tc.want)
		}
		if got := h.view(run).Run.Spec.Goal; got != tc.goal {
			t.Errorf("saved goal changed from %q to %q", tc.goal, got)
		}
	}
}

func TestRunSummaryTitlePreservesRecency(t *testing.T) {
	h, run, n := titleRun(t)
	before := h.e.Runs("")[0]
	h.advance(time.Second)
	n.titlePoll(idleModel, nil)
	h.requestTitle(run)
	job := n.titlePoll(idleModel, nil).Title
	if job == nil {
		t.Fatal("missing title offer")
	}
	n.titlePoll(idleModel, &api.TitleResult{ID: job.ID, Text: "Format report exports"})
	if s := h.e.Runs("")[0]; s.Title == nil || !s.Updated.Equal(before.Updated) {
		t.Errorf("generated title changed recency %+v", s)
	}
}

func TestRunSummaryQuestionWaits(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	a := n.assigned()[0]
	n.start(a)
	n.poll()
	check := func(want int, attention int) {
		t.Helper()
		s := h.e.Runs("")[0]
		if s.Priority() != want || s.Attention != attention ||
			(want == api.RunWaiting && (s.Waiting != 1 || s.ExecutingAgents() != 0)) ||
			(want == api.RunActive && (s.Waiting != 0 || s.ExecutingAgents() != 1)) {
			t.Fatalf("want priority %d and %d actions, got %+v", want, attention, s)
		}
	}
	var questions []string
	for _, body := range []string{"Which format?", "Which directory?"} {
		q, err := h.e.Post(run, Caller{Attempt: a}, api.MessageRequest{To: "lead", Kind: model.MsgQuestion, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		questions = append(questions, q.ID)
		check(api.RunWaiting, len(questions))
	}
	// Live progress can independently enter and leave a socket wait.
	for _, waiting := range []bool{true, false, true} {
		n.wait(a, waiting)
		h.advance(time.Second)
		n.poll()
		check(api.RunWaiting, 2)
	}
	for i, q := range questions {
		if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "a", Kind: model.MsgAnswer, ReplyTo: q, Body: "Answer"}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			check(api.RunWaiting, 1)
		}
	}
	check(api.RunWaiting, 0) // both answered, but the socket still reports a wait
	n.wait(a, false)
	h.advance(time.Second)
	n.poll()
	check(api.RunActive, 0)
}

func TestRunSummaryLostAndBlocked(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"), agentReq("b", "a"))
	a := n.assigned()[0]
	n.start(a)
	// The store accepts the loss but cannot write the replacement yet.
	h.st.fail, h.st.allow = errors.New("disk full"), 1
	h.tick(DefaultLease + DefaultLostTimeout + time.Second)
	h.st.fail = nil
	if s := h.e.Runs("")[0]; s.Lost != 1 || s.Waiting != 0 || s.ExecutingAgents() != 0 || s.Priority() != api.RunWaiting {
		t.Fatalf("lost attempt counted as active %+v", s)
	}
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeFailed})
	if s := h.e.Runs("")[0]; s.ExecutingAgents() != 0 || s.Priority() != api.RunIdle || s.Tasks[model.StateBlocked] != 1 {
		t.Errorf("blocked on failed input %+v", s)
	}
}

func TestLeaseExpiryRefreshesSnapshotAndRetainsCumulativeMetrics(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	a := n.assigned()[0]
	n.start(a)
	in, out := int64(300), int64(50)
	rep := n.held[a]
	rep.Stage = api.StageRunning
	rep.Waiting = true
	rep.Progress = api.Progress{
		Phase: "tool", LastAction: "running tests", Turns: 3, ToolCalls: 7, PeakMemoryMiB: 256, CPUSeconds: 4.5,
		ActiveTool: "shell", ActiveToolSeconds: 47, ActiveToolCount: 2,
		Usage: model.Usage{InputTokens: &in, OutputTokens: &out},
	}
	n.held[a] = rep
	h.advance(time.Second)
	n.poll()

	before := h.view(run)
	if l := before.Live[a]; l.Stale || !l.Waiting || l.Stage != api.StageRunning || l.Progress.LastAction != "running tests" ||
		l.Progress.ActiveTool != "shell" || l.Progress.ActiveToolSeconds != 47 || l.Progress.ActiveToolCount != 2 {
		t.Fatalf("live before expiry: %+v", l)
	}
	if s := h.e.Runs("")[0]; s.Waiting != 1 || s.Tokens != 350 {
		t.Fatalf("summary before expiry: %+v", s)
	}

	// Expire the node lease without triggering LostTimeout yet: Tick must refresh
	// the published snapshot, clear stale ephemeral presence, and keep cumulative metrics.
	h.tick(DefaultLease + time.Second)
	expired := h.view(run)
	if expired.Version <= before.Version {
		t.Fatalf("snapshot did not refresh on lease expiry: version %d -> %d", before.Version, expired.Version)
	}
	if l := expired.Live[a]; !l.Stale || l.Waiting || l.Stage != "" || l.Progress.LastAction != "" || l.Progress.Phase != "" ||
		l.Progress.ActiveTool != "" || l.Progress.ActiveToolSeconds != 0 || l.Progress.ActiveToolCount != 0 ||
		l.Progress.Turns != 3 || l.Progress.ToolCalls != 7 || l.Progress.PeakMemoryMiB != 256 || l.Progress.CPUSeconds != 4.5 {
		t.Fatalf("live after expiry: %+v", l)
	}
	if len(expired.Waits) != 1 || !strings.Contains(expired.Waits[0].Text, "to reconnect") {
		t.Fatalf("expected reconnect wait on expiry, got %+v", expired.Waits)
	}
	if s := h.e.Runs("")[0]; s.Waiting != 1 || s.ExecutingAgents() != 0 || s.Tokens != 350 {
		t.Fatalf("summary after expiry: %+v", s)
	}

	// Reconnect with the exact same AttemptReport: snapshot must immediately refresh back to live.
	n.poll()
	reconnected := h.view(run)
	if reconnected.Version <= expired.Version {
		t.Fatalf("snapshot did not refresh on reconnect: version %d -> %d", expired.Version, reconnected.Version)
	}
	if l := reconnected.Live[a]; l.Stale || !l.Waiting || l.Stage != api.StageRunning || l.Progress.LastAction != "running tests" ||
		l.Progress.ActiveTool != "shell" || l.Progress.ActiveToolSeconds != 47 || l.Progress.ActiveToolCount != 2 {
		t.Fatalf("live after reconnect: %+v", l)
	}
}

func TestRetryUnderSettledAncestorRejectedAndPreservesDependents(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())

	mgrReq := agentReq("manager")
	maxKids := 2
	mgrReq.MaxChildren = &maxKids
	h.declare(run, Caller{}, mgrReq)
	mgrA := n.assigned()[0]
	n.start(mgrA)

	// Manager spawns child; join depends on child; publish depends on join.
	h.declare(run, Caller{Attempt: mgrA}, agentReq("child"))
	childA := n.assigned()[0]
	n.start(childA)
	joinReq := agentReq("join")
	joinReq.From = []model.TaskID{"child"}
	h.declare(run, Caller{}, joinReq)
	pubReq := agentReq("publish")
	pubReq.From = []model.TaskID{"join"}
	h.declare(run, Caller{}, pubReq)

	// Child fails, manager finishes done.
	n.finish(childA, model.AttemptFinished{Outcome: model.OutcomeFailed, Error: &model.Failure{Code: model.FailExit, Message: "boom"}})
	n.finish(mgrA, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("mgr done")})

	// Retrying child beneath settled manager must be rejected before creating an
	// attempt, leaving child failed and join/publish blocked (not cancelled).
	if _, err := h.e.Retry(run, Caller{}, "child", api.RetryRequest{}); err == nil {
		t.Fatal("expected Retry beneath settled manager to be rejected")
	}
	r := h.view(run).Run
	if r.Tasks["child"].State != model.StateFailed {
		t.Fatalf("child state = %s, want failed", r.Tasks["child"].State)
	}
	if r.Tasks["join"].State != model.StateBlocked || r.Tasks["publish"].State != model.StateBlocked {
		t.Fatalf("dependents cancelled unexpectedly: join=%s publish=%s", r.Tasks["join"].State, r.Tasks["publish"].State)
	}
	if dep, ok := r.DeadDependency(r.Tasks["join"]); !ok || dep.Retryable || !strings.Contains(dep.NoRetryReason, "ancestor manager is done") {
		t.Fatalf("DeadDependency(join) = (%+v, %v), want non-retryable ancestor manager is done", dep, ok)
	}
}

func TestReconnectDoesNotExceedMaxTasksBeforeFreshPoll(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 4, 8192, 1) // max_tasks = 1
	n := h.node("worker", info)
	run := h.run(testSpec())

	h.declare(run, Caller{}, agentReq("first"))
	a1 := n.assigned()[0]
	n.start(a1)
	rep := n.held[a1]
	rep.Stage = api.StageRunning
	rep.Waiting = true
	n.held[a1] = rep
	n.poll()

	// Lease expires while first had Waiting=true.
	h.tick(DefaultLease + time.Second)

	// Declare a second task while worker is offline, then re-register at the
	// SAME epoch without polling fresh telemetry yet.
	h.declare(run, Caller{}, agentReq("second"))
	if _, err := h.e.Register("worker", info); err != nil {
		t.Fatalf("same-epoch re-register: %v", err)
	}
	// Scheduler must NOT place second onto worker until a fresh poll confirms a1 is still waiting.
	r := h.view(run).Run
	if r.Tasks["second"].State != model.StatePending {
		t.Fatalf("second placed prematurely on reconnect (exceeded max_tasks=1): state=%s", r.Tasks["second"].State)
	}
	// Also a1 stays stale/reconnecting until worker polls again.
	if v := h.view(run); !v.Live[a1].Stale {
		t.Fatalf("a1 should remain stale/reconnecting before fresh poll: %+v", v.Live[a1])
	}
}

func TestExhaustedLostAttemptPreservesPartialMetrics(t *testing.T) {
	h := newHarness(t)
	spec := testSpec()
	spec.Policy.MaxAttempts = 1
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(spec)
	h.declare(run, Caller{}, agentReq("a"))
	a := n.assigned()[0]
	n.start(a)

	in, out := int64(300), int64(50)
	rep := n.held[a]
	rep.Stage = api.StageRunning
	rep.Progress = api.Progress{
		Turns: 2, ToolCalls: 6, ToolErrors: 1, PeakMemoryMiB: 192, CPUSeconds: 3.2,
		Usage: model.Usage{InputTokens: &in, OutputTokens: &out},
	}
	n.held[a] = rep
	n.poll()

	// Node stops reporting; after Lease+LostTimeout, attempt is marked lost and
	// immediately finished by exhaustedRule (MaxAttempts=1).
	h.tick(DefaultLease + DefaultLostTimeout + time.Second)
	v := h.view(run)
	tk := v.Run.Tasks["a"]
	if tk.State != model.StateFailed {
		t.Fatalf("state = %s, want failed", tk.State)
	}
	res := tk.Current().Result
	if res == nil || !res.Usage.Partial || !res.Metrics.Partial {
		t.Fatalf("expected persisted partial usage & metrics on exhausted lost attempt: %+v", res)
	}
	if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 300 || res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 50 {
		t.Fatalf("lost usage erased: %+v", res.Usage)
	}
	if res.Metrics.Turns != 2 || res.Metrics.ToolCalls != 6 || res.Metrics.ToolErrors != 1 {
		t.Fatalf("lost metrics erased: %+v", res.Metrics)
	}
	if sum := h.e.Runs("")[0]; sum.Tokens != 350 || !sum.TokenReported || !sum.TokenPartial {
		t.Fatalf("run summary lost partial tokens: %+v", sum)
	}
}

func TestPeerQuestionExcludesAgentFromExecuting(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("peer"))
	h.declare(run, Caller{}, agentReq("asker"))
	for _, a := range n.assigned() {
		n.start(a)
	}
	askerA := h.view(run).Run.Tasks["asker"].Current().ID
	if _, err := h.e.Post(run, Caller{Attempt: askerA}, api.MessageRequest{
		To: "peer", Kind: model.MsgQuestion, Body: "Need schema?",
	}); err != nil {
		t.Fatal(err)
	}
	v := h.view(run)
	if cls := api.ClassifyActive(v.Run, v.Run.Tasks["asker"], v.Live); cls != api.ActivityWaiting {
		t.Fatalf("ClassifyActive(asker) = %q, want waiting", cls)
	}
	if sum := h.e.Runs("")[0]; sum.Waiting != 1 || sum.ExecutingAgents() != 1 {
		t.Fatalf("summary mismatch for peer question: %+v", sum)
	}
}

func TestNodeUpdatingSoftDrainsAndFlagsOutdated(t *testing.T) {
	h := newHarness(t)
	h.cfg.ServerVersion = "v2"
	h.cfg.ServerBinary = func(goos, goarch string) *api.BinaryInfo {
		if goos == "linux" && goarch == "amd64" {
			return &api.BinaryInfo{Version: "v2", SHA256: "sha-v2", OS: "linux", Arch: "amd64"}
		}
		return nil
	}
	h.restart()

	info1 := nodeInfo(1, 4, 8192, 4)
	info1.OS, info1.Arch, info1.Version, info1.BinarySHA = "linux", "amd64", "v1", "sha-v1"
	n1 := h.node("n1", info1)

	info2 := nodeInfo(1, 4, 8192, 4)
	info2.OS, info2.Arch, info2.Version, info2.BinarySHA = "linux", "amd64", "v2", "sha-v2"
	n2 := h.node("n2", info2)

	// n1 is outdated; n2 matches.
	var v1, v2 api.NodeView
	for _, nv := range h.e.Nodes() {
		if nv.ID == "n1" {
			v1 = nv
		}
		if nv.ID == "n2" {
			v2 = nv
		}
	}
	if !v1.Outdated || v2.Outdated {
		t.Fatalf("outdated flags: n1=%v n2=%v, want true/false", v1.Outdated, v2.Outdated)
	}

	// Mark n1 as updating via poll -> scheduler must soft-drain n1 and place new work on n2.
	if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{Epoch: n1.info.Epoch, Updating: true}); err != nil {
		t.Fatal(err)
	}
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a1"))
	p1, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{Epoch: n1.info.Epoch, Updating: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p1.Assignments) != 0 {
		t.Fatalf("updating node n1 received new assignment: %v", p1.Assignments)
	}
	if as := n2.assigned(); len(as) != 1 {
		t.Fatalf("ready node n2 assignments = %v, want 1", as)
	}
	for _, nv := range h.e.Nodes() {
		if nv.ID == "n1" && (!nv.Updating || nv.State != api.NodeReady) {
			t.Fatalf("expected n1 updating=true state=ready, got %+v", nv)
		}
	}
}

// TestOutdatedAutoUpdatingNodeNotPlacedOnRegister verifies that a queued task
// declared BEFORE an outdated auto-updating node registers is NOT placed onto
// that node during Register (eliminating the pre-poll update race).
func TestOutdatedAutoUpdatingNodeNotPlacedOnRegister(t *testing.T) {
	h := newHarness(t)
	h.cfg.ServerVersion = "v2"
	h.cfg.ServerBinary = func(goos, goarch string) *api.BinaryInfo {
		return &api.BinaryInfo{Version: "v2", SHA256: "sha-v2", OS: goos, Arch: goarch}
	}
	h.restart()

	// Declare task before the outdated node registers.
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("queued-first"))

	info := nodeInfo(1, 4, 8192, 4)
	info.OS, info.Arch, info.Version, info.BinarySHA, info.AutoUpdate = "linux", "amd64", "v1", "sha-v1", true
	n1 := h.node("n1", info)

	// Registration itself must mark n1 Updating=true before commit, so no
	// assignment is placed on n1 before it finishes updating.
	p, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{Epoch: n1.info.Epoch, Updating: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Assignments) != 0 {
		t.Fatalf("outdated auto-updating node received assignment on register: %+v", p.Assignments)
	}
	if st := h.view(run).Run.Tasks["queued-first"].State; st != model.StatePending {
		t.Fatalf("queued-first state = %s, want pending while n1 updates", st)
	}
	// Once n1 restarts on the matching v2 SHA, queued-first is placed immediately.
	info.Epoch, info.Version, info.BinarySHA = 2, "v2", "sha-v2"
	n1 = h.node("n1", info)
	if as := n1.assigned(); len(as) != 1 || h.view(run).Run.Tasks["queued-first"].Current().ID != as[0] {
		t.Fatalf("updated n1 assignments = %+v, want queued-first", as)
	}
}

// TestUpdatingSingleNodeDoesNotStarveQueuedTasks verifies that a single
// compatible worker soft-draining for an update while finishing an active task
// does NOT starve/fail queued tasks across the pending timeout.
func TestUpdatingSingleNodeDoesNotStarveQueuedTasks(t *testing.T) {
	h := newHarness(t)
	h.cfg.ServerVersion = "v2"
	h.cfg.ServerBinary = func(goos, goarch string) *api.BinaryInfo {
		return &api.BinaryInfo{Version: "v2", SHA256: "sha-v2", OS: goos, Arch: goarch}
	}
	h.restart()

	info := nodeInfo(1, 4, 8192, 1)
	info.OS, info.Arch, info.Version, info.BinarySHA, info.AutoUpdate = "linux", "amd64", "v2", "sha-v2", true
	n1 := h.node("n1", info)

	spec := testSpec()
	spec.Policy.PendingTimeoutSeconds = 30
	run := h.run(spec)
	h.declare(run, Caller{}, agentReq("t1"), agentReq("t2"))
	a1 := n1.assigned()[0]
	n1.start(a1)

	// n1 enters soft-drain (Updating: true) while finishing t1.
	if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{
		Epoch:    n1.info.Epoch,
		Updating: true,
		Attempts: []api.AttemptReport{{Attempt: a1}},
	}); err != nil {
		t.Fatal(err)
	}
	// EligibleNodes (used by swarm doctor) must reflect updating status cleanly.
	if names, why := EligibleNodes(spec, h.e.Nodes()); names != "" || !strings.Contains(why, "waiting for n1 to finish updating") {
		t.Fatalf("EligibleNodes while sole node updating = (%q, %q)", names, why)
	}

	// Advance clock well past PendingTimeoutSeconds while t1 runs & n1 updates
	// (keeping n1's lease fresh): t2 MUST stay pending, never fail unschedulable!
	for range 4 {
		h.advance(15 * time.Second)
		if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{
			Epoch:    n1.info.Epoch,
			Updating: true,
			Attempts: []api.AttemptReport{{Attempt: a1}},
		}); err != nil {
			t.Fatal(err)
		}
		h.e.Tick()
	}
	if st := h.view(run).Run.Tasks["t2"].State; st != model.StatePending {
		t.Fatalf("t2 starved while sole node updated: state=%s", st)
	}

	// t1 completes and n1 finishes updating -> t2 is placed immediately!
	n1.done(a1)
	if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{Epoch: n1.info.Epoch, Updating: false}); err != nil {
		t.Fatal(err)
	}
	if as := n1.assigned(); len(as) != 1 || h.view(run).Run.Tasks["t2"].Current().ID != as[0] {
		t.Fatalf("t2 not placed after update finished: %+v", as)
	}
}

// TestDelayedPollCannotClearUpdateDrain verifies that an out-of-order delayed
// Updating=false poll with an older Seq cannot clear an acknowledged Updating
// drain and cause premature placement onto a downloading worker.
func TestDelayedPollCannotClearUpdateDrain(t *testing.T) {
	h := newHarness(t)
	h.cfg.ServerVersion = "v2"
	h.cfg.ServerBinary = func(goos, goarch string) *api.BinaryInfo {
		return &api.BinaryInfo{Version: "v2", SHA256: "sha-v2", OS: goos, Arch: goarch}
	}
	h.restart()

	info := nodeInfo(1, 4, 8192, 4)
	info.OS, info.Arch, info.Version, info.BinarySHA, info.AutoUpdate, info.PollSeq = "linux", "amd64", "v1", "sha-v1", true, 2
	n1 := h.node("n1", info)

	// Acknowledge update drain at Seq 3.
	if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{Epoch: n1.info.Epoch, Seq: 3, Updating: true}); err != nil {
		t.Fatal(err)
	}
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("queued"))

	// Delayed earlier poll (Seq 1, Updating: false) arrives late: MUST be ignored!
	p, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{Epoch: n1.info.Epoch, Seq: 1, Updating: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Assignments) != 0 {
		t.Fatalf("delayed poll triggered placement: %+v", p.Assignments)
	}
	if st := h.view(run).Run.Tasks["queued"].State; st != model.StatePending {
		t.Fatalf("queued task state = %s, want pending while drain remains latched", st)
	}
	for _, nv := range h.e.Nodes() {
		if nv.ID == "n1" && !nv.Updating {
			t.Fatalf("delayed poll cleared Updating on n1: %+v", nv)
		}
	}
}

// TestUpdatingSingleNodeWaitingParentStarves verifies that if the sole
// compatible updating node holds ONLY a waiting parent (0 executing slots),
// its pending child IS considered starved and times out at PendingTimeoutSeconds
// instead of deadlocking forever.
func TestUpdatingSingleNodeWaitingParentStarves(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 4, 8192, 2)
	n1 := h.node("n1", info)

	spec := testSpec()
	spec.Policy.PendingTimeoutSeconds = 30
	run := h.run(spec)
	parentReq := agentReq("mgr")
	two := 2
	parentReq.MaxChildren = &two
	h.declare(run, Caller{}, parentReq)
	pa := n1.assigned()[0]
	n1.start(pa)

	// n1 enters Updating=true while mgr is active, THEN mgr declares child and waits.
	if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{
		Epoch:    n1.info.Epoch,
		Updating: true,
		Attempts: []api.AttemptReport{{Attempt: pa, Waiting: true}},
	}); err != nil {
		t.Fatal(err)
	}
	h.declare(run, Caller{Attempt: pa}, agentReq("child"))
	for range 4 {
		h.advance(15 * time.Second)
		if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{
			Epoch:    n1.info.Epoch,
			Updating: true,
			Attempts: []api.AttemptReport{{Attempt: pa, Waiting: true}},
		}); err != nil {
			t.Fatal(err)
		}
		h.e.Tick()
	}
	child := h.view(run).Run.Tasks["child"]
	if child.State != model.StateFailed || child.Current().Result == nil || child.Current().Result.Error == nil || child.Current().Result.Error.Code != model.FailUnschedulable {
		t.Fatalf("waiting-parent child on sole updating node = state %s result %+v, want failed/unschedulable", child.State, child.Current().Result)
	}
}

// TestStalledIdleUpdatingNodeEventuallyStarves verifies that an idle node
// stuck reporting Updating=true past updateGrace (3m) stops suppressing the
// pending timeout so queued tasks cannot hang indefinitely.
func TestStalledIdleUpdatingNodeEventuallyStarves(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 2))
	if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{Epoch: n1.info.Epoch, Updating: true}); err != nil {
		t.Fatal(err)
	}
	spec := testSpec()
	spec.Policy.PendingTimeoutSeconds = 30
	run := h.run(spec)
	h.declare(run, Caller{}, agentReq("t1"))

	// Within the 3-minute updateGrace window, t1 remains pending (not starved).
	for range 3 {
		h.advance(30 * time.Second)
		if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{Epoch: n1.info.Epoch, Updating: true}); err != nil {
			t.Fatal(err)
		}
		h.e.Tick()
	}
	if st := h.view(run).Run.Tasks["t1"].State; st != model.StatePending {
		t.Fatalf("t1 failed prematurely inside updateGrace: %s", st)
	}

	// Past updateGrace (3m) + PendingTimeoutSeconds (30s): t1 MUST fail unschedulable!
	for range 6 {
		h.advance(30 * time.Second)
		if _, err := h.e.Poll(t.Context(), n1.id, api.PollRequest{Epoch: n1.info.Epoch, Updating: true}); err != nil {
			t.Fatal(err)
		}
		h.e.Tick()
	}
	tk := h.view(run).Run.Tasks["t1"]
	if tk.State != model.StateFailed || tk.Current().Result == nil || tk.Current().Result.Error == nil || tk.Current().Result.Error.Code != model.FailUnschedulable {
		t.Fatalf("stalled updating node task = state %s result %+v, want failed/unschedulable", tk.State, tk.Current().Result)
	}
}

func TestWorkerRestartKeepsOnlyCumulativeProgress(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	a := n.assigned()[0]
	n.start(a)
	rep := n.held[a]
	rep.Waiting = true
	rep.Progress = api.Progress{
		Phase: "tool", LastAction: "old", MemoryMiB: 72,
		Turns: 3, ToolCalls: 2, PeakMemoryMiB: 96, CPUSeconds: 5,
		Usage: model.Usage{InputTokens: new(int64(300)), OutputTokens: new(int64(50)), Partial: true},
	}
	n.held[a] = rep
	h.advance(time.Second)
	n.poll()

	// A worker can restart before its old lease expires. While it recovers
	// its spool we must not infer that its attempts resumed execution.
	n.info.Epoch++
	n.register()
	if l := h.view(run).Live[a]; !l.Stale || l.Waiting || l.Stage != "" || l.Progress.Turns != 3 || l.Progress.MemoryMiB != 0 {
		t.Errorf("restart leaked live data or dropped progress %+v", l)
	}
	if s := h.e.Runs("")[0]; s.Waiting != 1 || s.ExecutingAgents() != 0 || s.Tokens != 350 || !s.TokenPartial {
		t.Errorf("restart summary %+v", s)
	}
	rep.Waiting = false
	rep.Progress = api.Progress{Phase: "thinking", MemoryMiB: 45}
	n.held[a] = rep
	n.poll()
	p := h.view(run).Live[a]
	if p.Stale || p.Waiting || p.Progress.Phase != "thinking" || p.Progress.LastAction != "" || p.Progress.MemoryMiB != 45 ||
		p.Progress.Turns != 3 || p.Progress.ToolCalls != 2 || p.Progress.PeakMemoryMiB != 96 || p.Progress.CPUSeconds != 5 {
		t.Errorf("sparse report %+v", p)
	}
	if s := h.e.Runs("")[0]; s.Tokens != 350 || !s.TokenPartial || s.ExecutingAgents() != 1 {
		t.Errorf("sparse report summary %+v", s)
	}
	rep.Progress.Usage = model.Usage{InputTokens: new(int64(320)), OutputTokens: new(int64(55))}
	n.held[a] = rep
	h.advance(time.Second)
	n.poll()
	if s := h.e.Runs("")[0]; s.Tokens != 375 || s.TokenPartial {
		t.Errorf("fresh summary %+v", s)
	}
}
