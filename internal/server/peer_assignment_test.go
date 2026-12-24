package server

import (
	"slices"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestMemberStatusAndPresence(t *testing.T) {
	h := newHarness(t)
	spec := testSpec()
	spec.Repo = "demo"
	spec.RepoKey = "github.com/org/demo"

	runID, err := h.e.CreateRun(api.CreateRunRequest{
		Spec: spec, Base: testBase(),
		Primary: &model.MemberJoined{ID: "main", ClientID: "cli-main", Status: model.MemberActive, Focus: "auth", Scope: []string{"internal/auth"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mainCaller := Caller{Member: "main", ClientID: "cli-main"}

	// Anonymous or mismatched-client mutations must be rejected once members exist.
	if _, err := h.e.Declare(runID, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("x")}}); errCode(err) != api.CodeForbidden {
		t.Fatalf("anonymous declare err = %v, want forbidden", err)
	}
	if _, err := h.e.Declare(runID, Caller{Member: "main", ClientID: "wrong"}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("x")}}); errCode(err) != api.CodeForbidden {
		t.Fatalf("wrong client declare err = %v, want forbidden", err)
	}
	if _, err := h.e.Declare(runID, Caller{Attempt: "a1", Member: "main", ClientID: "cli-main"}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("x")}}); errCode(err) != api.CodeForbidden {
		t.Fatalf("contradictory headers err = %v, want forbidden", err)
	}

	// Duplicate active name from another client must be refused without takeover.
	if _, err := h.e.JoinMember(runID, Caller{}, api.JoinMemberRequest{
		ID: "main", ClientID: "cli-intruder", Status: model.MemberPlanning,
	}); errCode(err) != api.CodeConflict {
		t.Fatalf("duplicate active name err = %v, want conflict", err)
	}

	joined, err := h.e.JoinMember(runID, Caller{}, api.JoinMemberRequest{
		ID: "metrics", ClientID: "cli-metrics", Status: model.MemberPlanning,
		Focus: "latency", Scope: []string{"internal/auth/oauth.go"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(joined.Overlaps) != 1 || joined.Overlaps[0].With != "lead:main" {
		t.Fatalf("overlaps = %+v, want overlap with lead:main", joined.Overlaps)
	}
	peer := Caller{Member: "metrics", ClientID: "cli-metrics"}
	updated, err := h.e.JoinMember(runID, peer, api.JoinMemberRequest{
		ID: "metrics", Focus: "revised scope", ExpectedRev: joined.Member.Rev,
	})
	if err != nil || updated.Member.Status != model.MemberPlanning {
		t.Fatalf("update without status = %+v (%v)", updated, err)
	}
	main := h.view(runID).Run.Members["main"]
	if _, err := h.e.LeaveMember(runID, peer, "main", api.LeaveMemberRequest{}); errCode(err) != api.CodeConflict {
		t.Fatalf("remove fresh member without expected_rev = %v, want conflict", err)
	}
	if _, err := h.e.LeaveMember(runID, Caller{Member: peer.Member, ClientID: "wrong"}, "main", api.LeaveMemberRequest{ExpectedRev: main.Rev}); errCode(err) != api.CodeForbidden {
		t.Fatalf("remove with wrong client = %v, want forbidden", err)
	}

	mgr := agentReq("mgr")
	mgr.ReadOnly, mgr.MaxChildren = new(true), new(2)
	held := agentReq("held")
	held.Hold = true
	if _, err := h.e.Declare(runID, peer, api.DeclareRequest{Tasks: []api.TaskRequest{mgr, agentReq("write"), held}}); err != nil {
		t.Fatalf("planning member declare: %v", err)
	}
	gate := h.view(runID).Run.Tasks["held"]
	if _, err := h.e.UpdateTask(runID, peer, "held", api.UpdateTaskRequest{ExpectedRev: gate.SpecRev, Hold: new(false)}); err != nil {
		t.Fatalf("planning member release: %v", err)
	}

	dep := agentReq("depends-on-write")
	dep.Ref = []model.TaskID{"write"}
	if _, err := h.e.Declare(runID, mainCaller, api.DeclareRequest{Tasks: []api.TaskRequest{dep}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []model.TaskID{"write", "mgr", "held"} {
		if _, err := h.e.Cancel(runID, peer, id, "done"); err != nil {
			t.Fatalf("planning member cancel %s: %v", id, err)
		}
	}
	if got := h.view(runID).Run.Tasks["depends-on-write"].State; got != model.StateCancelled {
		t.Fatalf("dependent state = %s, want cancelled", got)
	}
	if _, err := h.e.CloseRun(runID, peer, api.CloseRunRequest{}); errCode(err) != api.CodeConflict {
		t.Fatalf("close with recently active peer = %v, want conflict", err)
	}
	if _, err := h.e.LeaveMember(runID, peer, "main", api.LeaveMemberRequest{ExpectedRev: main.Rev}); err != nil {
		t.Fatalf("planning member remove with expected_rev: %v", err)
	}
	if got := h.view(runID).Run.Primary; got != peer.Member {
		t.Fatalf("Primary after removal = %s, want %s", got, peer.Member)
	}
	observer, err := h.e.JoinMember(runID, Caller{}, api.JoinMemberRequest{ID: "observer", ClientID: "cli-observer"})
	if err != nil || observer.Member.Status != model.MemberActive {
		t.Fatalf("default join = %+v (%v)", observer, err)
	}
	h.advance(16 * time.Minute)
	h.e.TouchMember(runID, peer)
	if _, err := h.e.CloseRun(runID, peer, api.CloseRunRequest{}); err != nil {
		t.Fatalf("planning member close after observer became stale: %v", err)
	}

}

func TestPeerMessagingAssignmentAndRunsFilter(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 16384, 4))
	spec := testSpec()
	spec.Repo = "swarm"
	spec.RepoKey = "github.com/vitarb/swarm"

	runID, err := h.e.CreateRun(api.CreateRunRequest{
		Spec: spec, Base: testBase(),
		Primary: &model.MemberJoined{ID: "main", ClientID: "c1", Status: model.MemberActive},
	})
	if err != nil {
		t.Fatal(err)
	}
	mainC := Caller{Member: "main", ClientID: "c1"}
	if _, err := h.e.JoinMember(runID, Caller{}, api.JoinMemberRequest{
		ID: "co", ClientID: "c2", Status: model.MemberActive,
	}); err != nil {
		t.Fatal(err)
	}
	coC := Caller{Member: "co", ClientID: "c2"}

	// Filtered runs listing by status + repo_key.
	got := h.e.RunsFiltered(api.RunsFilter{Status: model.StatusOpen, RepoKey: "github.com/vitarb/swarm"})
	if len(got) != 1 || got[0].ID != runID || got[0].Primary != "main" || len(got[0].Members) != 2 {
		t.Fatalf("RunsFiltered = %+v", got)
	}

	// Co-lead declares two sibling tasks in track="metrics", stage="build", plus one isolated task.
	w1, w2, iso := agentReq("w1"), agentReq("w2"), agentReq("iso")
	w1.Title, w1.Track, w1.Stage = "worker one", "metrics", "build"
	w2.Title, w2.Track, w2.Stage = "worker two", "metrics", "build"
	iso.Title, iso.Track, iso.Stage, iso.Isolated = "isolated", "metrics", "build", true
	if _, err := h.e.Declare(runID, coC, api.DeclareRequest{Tasks: []api.TaskRequest{w1, w2, iso}}); err != nil {
		t.Fatal(err)
	}
	byTask := map[model.TaskID]api.Assignment{}
	for _, asg := range n.poll().Assignments {
		byTask[asg.Task.ID] = asg
	}
	if byTask["w1"].PeerCount != 1 || len(byTask["w1"].Peers) != 1 || byTask["w1"].Peers[0].ID != "w2" {
		t.Fatalf("w1 peers = %+v (count %d), want [w2]", byTask["w1"].Peers, byTask["w1"].PeerCount)
	}
	if byTask["iso"].PeerCount != 0 || len(byTask["iso"].Peers) != 0 {
		t.Fatalf("isolated task must have 0 peers, got %+v", byTask["iso"].Peers)
	}

	// w1 broadcasts to "peers" -> reaches w2 only (not iso!).
	a1 := byTask["w1"].Attempt
	if _, err := h.e.Post(runID, Caller{Attempt: a1}, api.MessageRequest{
		To: model.AddrPeers, Kind: model.MsgNote, Body: "skip auth/",
	}); err != nil {
		t.Fatal(err)
	}
	// w1 asks "parent" -> routes to owning co-lead "lead:co"!
	qResp, err := h.e.Post(runID, Caller{Attempt: a1}, api.MessageRequest{
		To: model.AddrParent, Kind: model.MsgQuestion, Body: "ms or s?",
	})
	if err != nil {
		t.Fatal(err)
	}
	r := h.view(runID).Run
	lastMsg := r.Messages[len(r.Messages)-1]
	if !slices.Equal(lastMsg.Recipients, []string{"lead:co"}) {
		t.Fatalf("w1 question recipients = %v, want [lead:co]", lastMsg.Recipients)
	}

	// Main cannot answer question addressed to active co-lead "lead:co".
	if _, err := h.e.Post(runID, mainC, api.MessageRequest{
		To: "w1", Kind: model.MsgAnswer, ReplyTo: qResp.ID, Body: "ms",
	}); errCode(err) != api.CodeForbidden {
		t.Fatalf("main answering active co-lead question err = %v, want forbidden", err)
	}

	// Once co-lead leaves, primary ("lead:main") can answer the orphaned question!
	if _, err := h.e.LeaveMember(runID, coC, "co", api.LeaveMemberRequest{Reason: "bye"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Post(runID, mainC, api.MessageRequest{
		To: "w1", Kind: model.MsgAnswer, ReplyTo: qResp.ID, Body: "use ms",
	}); err != nil {
		t.Fatalf("primary takeover answer after co-lead left failed: %v", err)
	}
}

// TestV5AppliedDerivesPredecessorsUnconditionally verifies that when Attempt is
// supplied on AppliedRequest, the server always derives IntegrationApplied.Tasks
// from actual non-demoted merged predecessors + target, ignoring any bogus or
// demoted extra tasks sent by the client.
func TestV5AppliedDerivesPredecessorsUnconditionally(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 16384, 4))
	runID := h.run(testSpec())

	// Declare a1 (real predecessor), a2 (demoted on conflict), a3 (unrelated), and b (from a1, a2).
	a1, a2, a3, b := agentReq("a1"), agentReq("a2"), agentReq("a3"), agentReq("b")
	b.From = []model.TaskID{"a1", "a2"}
	if _, err := h.e.Declare(runID, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{a1, a2, a3, b}}); err != nil {
		t.Fatal(err)
	}
	for _, asg := range n.poll().Assignments {
		n.complete(asg.Attempt)
	}
	// b now places; start b with a2 demoted, then finish b.
	asgs := n.poll().Assignments
	if len(asgs) != 1 || asgs[0].Task.ID != "b" {
		t.Fatalf("expected b placement, got %+v", asgs)
	}
	bAtt := asgs[0].Attempt
	n.record(bAtt, api.Record{Started: &model.AttemptStarted{StartTree: gh("sb"), Demoted: []model.TaskID{"a2"}}})
	bPatch := donePatch(string(bAtt))
	n.finish(bAtt, model.AttemptFinished{Outcome: model.OutcomeDone, Patch: bPatch})

	// Client attempts to smuggle demoted a2 and unrelated a3 alongside b.
	if _, err := h.e.Applied(runID, Caller{}, api.AppliedRequest{
		Tasks:    []model.TaskID{"a1", "a2", "a3", "b"},
		Attempt:  bAtt,
		Patch:    bPatch.Digest,
		Checkout: "n1:/repo",
	}); err != nil {
		t.Fatalf("Applied: %v", err)
	}
	r := h.view(runID).Run
	if !r.Task("a1").Applied || !r.Task("b").Applied {
		t.Fatalf("expected a1 and b marked applied: a1=%v b=%v", r.Task("a1").Applied, r.Task("b").Applied)
	}
	if r.Task("a2").Applied || r.Task("a3").Applied {
		t.Fatalf("demoted a2 or unrelated a3 must NOT be marked applied: a2=%v a3=%v", r.Task("a2").Applied, r.Task("a3").Applied)
	}
}

// TestV5SkipChecksSkipsPostAgentCheckRule verifies that agent tasks declared
// with SkipChecks=true bypass automatic post-agent check task declaration
// while normal writable tasks still trigger checksRule.
func TestV5SkipChecksSkipsPostAgentCheckRule(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 16384, 4))
	runID := h.run(withCheck(testSpec(), "test", true))

	slice := agentReq("slice-a")
	slice.SkipChecks = true
	integrate := agentReq("integrate")
	integrate.From = []model.TaskID{"slice-a"}

	if _, err := h.e.Declare(runID, Caller{}, api.DeclareRequest{
		Tasks: []api.TaskRequest{slice, integrate},
	}); err != nil {
		t.Fatalf("Declare: %v", err)
	}

	// Complete slice-a; checksRule must NOT declare check.test.slice-a, and
	// integrate must place immediately without waiting for checks on slice-a.
	asgs := n.poll().Assignments
	if len(asgs) != 1 || asgs[0].Task.ID != "slice-a" {
		t.Fatalf("first poll = %+v, want [slice-a]", asgs)
	}
	n.complete(asgs[0].Attempt)

	r := h.view(runID).Run
	if _, ok := r.Tasks["check.test.slice-a"]; ok {
		t.Fatalf("checksRule unexpectedly declared check.test.slice-a for SkipChecks task")
	}

	asgs = n.poll().Assignments
	if len(asgs) != 1 || asgs[0].Task.ID != "integrate" {
		t.Fatalf("second poll = %+v, want [integrate]", asgs)
	}
	n.complete(asgs[0].Attempt)

	r = h.view(runID).Run
	if _, ok := r.Tasks["check.test.integrate"]; !ok {
		t.Fatalf("checksRule did not declare check.test.integrate for normal task; tasks=%v", r.Tasks)
	}
}
