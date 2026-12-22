package client

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
)

func TestWaitBuffersRoutinePeerUpdatesAndWakesOnLiveCallerOverlap(t *testing.T) {
	e := newEnv(t, map[string]string{
		"app.txt":    "base\n",
		"swarm.toml": fakeFlowProject("none"),
	})
	e.startNode("n1")
	leadA := openWorktree(e, e.repo, "lead-a")
	wtB := addWorktree(t, e.repo, "peer-b")
	peerB := openWorktree(e, wtB, "peer-b")
	wtC := addWorktree(t, e.repo, "peer-c")
	peerC := openWorktree(e, wtC, "peer-c")

	// Start a slow task under leadA so Wait genuinely blocks while peers join/leave.
	w1, err := leadA.Spawn(e.ctx, SpawnRequest{
		ID: "w1", Task: "FAKE_SLEEP:1.5", Goal: "wait buffering test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leadA.JoinRun(e.ctx, JoinRunRequest{
		Run: w1.Run, Focus: "core", Scope: []string{"internal/core"},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Explicit ID wait with All: true buffers routine peer join + non-overlapping update + leave
	//    until w1 settles, then delivers them together and commits peerSeq.
	waitDone := make(chan *WaitResult, 1)
	waitErr := make(chan error, 1)
	go func() {
		res, err := leadA.Wait(e.ctx, WaitRequest{IDs: []string{"w1"}, All: true, TimeoutSeconds: 15})
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- res
	}()

	time.Sleep(150 * time.Millisecond)
	if _, err := peerB.JoinRun(e.ctx, JoinRunRequest{
		Run: w1.Run, Focus: "docs", Scope: []string{"docs/"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := peerB.JoinRun(e.ctx, JoinRunRequest{
		Run: w1.Run, Focus: "docs-2", Scope: []string{"README.md"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := peerB.JoinRun(e.ctx, JoinRunRequest{
		Run: w1.Run, Leave: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Must NOT have woken before w1 settles.
	select {
	case res := <-waitDone:
		if len(res.Settled) == 0 {
			t.Fatalf("explicit wait --all woke early on routine peer updates: %+v", res)
		}
	case err := <-waitErr:
		t.Fatal(err)
	case <-time.After(350 * time.Millisecond):
		// Expected: still blocking while w1 runs.
	}

	select {
	case err := <-waitErr:
		t.Fatal(err)
	case res := <-waitDone:
		if len(res.Settled) != 1 || res.Settled[0].ID != "w1" {
			t.Fatalf("settled = %+v, want [w1]", res.Settled)
		}
		if len(res.PeerUpdates) < 2 {
			t.Fatalf("expected buffered peer updates delivered on settlement, got %+v", res.PeerUpdates)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for w1 settlement")
	}

	// 2. Explicit ID wait WITHOUT --all also buffers routine peer updates.
	w2, err := leadA.Spawn(e.ctx, SpawnRequest{ID: "w2", Task: "FAKE_SLEEP:1.2"})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		res, err := leadA.Wait(e.ctx, WaitRequest{IDs: []string{w2.ID}, All: false, TimeoutSeconds: 15})
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- res
	}()
	time.Sleep(150 * time.Millisecond)
	if _, err := peerC.JoinRun(e.ctx, JoinRunRequest{
		Run: w1.Run, Focus: "unrelated", Scope: []string{"scripts/"},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-waitDone:
		if len(res.Settled) == 0 {
			t.Fatalf("explicit ID wait woke early on routine peer join: %+v", res)
		}
	case err := <-waitErr:
		t.Fatal(err)
	case <-time.After(300 * time.Millisecond):
	}
	select {
	case err := <-waitErr:
		t.Fatal(err)
	case res := <-waitDone:
		if len(res.Settled) != 1 || res.Settled[0].ID != "w2" || len(res.PeerUpdates) == 0 {
			t.Fatalf("expected w2 settled + buffered peer update, got settled=%+v updates=%+v", res.Settled, res.PeerUpdates)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for w2")
	}

	// 3. Live caller-relevant scope overlap wakes explicit wait --all immediately!
	w3, err := leadA.Spawn(e.ctx, SpawnRequest{ID: "w3", Task: "FAKE_SLEEP:3"})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		res, err := leadA.Wait(e.ctx, WaitRequest{IDs: []string{w3.ID}, All: true, TimeoutSeconds: 15})
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- res
	}()
	time.Sleep(150 * time.Millisecond)
	if _, err := peerC.JoinRun(e.ctx, JoinRunRequest{
		Run: w1.Run, Focus: "touching core", Scope: []string{"internal/core/engine.go"},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waitErr:
		t.Fatal(err)
	case res := <-waitDone:
		if len(res.Settled) != 0 {
			t.Fatalf("expected immediate overlap wake before w3 settled, got settled=%+v", res.Settled)
		}
		if len(res.PeerUpdates) == 0 || len(res.PeerUpdates[0].Overlaps) == 0 {
			t.Fatalf("expected live overlap in peer updates, got %+v", res.PeerUpdates)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("explicit wait --all did not wake on live caller-relevant scope overlap")
	}
	// Cancel w3 so cleanup is fast.
	if _, err := leadA.Cancel(e.ctx, CancelRequest{ID: "w3", Reason: "done"}); err != nil {
		t.Fatal(err)
	}

	// 4. WaitMessages: true still wakes immediately on routine peer join even with explicit IDs.
	w4, err := leadA.Spawn(e.ctx, SpawnRequest{ID: "w4", Task: "FAKE_SLEEP:3"})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		res, err := leadA.Wait(e.ctx, WaitRequest{IDs: []string{w4.ID}, All: true, WaitMessages: true, TimeoutSeconds: 15})
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- res
	}()
	time.Sleep(150 * time.Millisecond)
	if _, err := peerB.JoinRun(e.ctx, JoinRunRequest{
		Run: w1.Run, Focus: "routine-with-wait-messages", Scope: []string{"docs/"},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waitErr:
		t.Fatal(err)
	case res := <-waitDone:
		if len(res.Settled) != 0 || len(res.PeerUpdates) == 0 {
			t.Fatalf("expected wait_messages to wake immediately on routine peer join, got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait_messages did not wake on routine peer join")
	}

	// 5. Local timeout returns buffered peer updates and commits peerSeq; parent cancel does not commit.
	if _, err := peerB.JoinRun(e.ctx, JoinRunRequest{
		Run: w1.Run, Focus: "during-cancel", Scope: []string{"docs/a.md"},
	}); err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithTimeout(e.ctx, 150*time.Millisecond)
	_, err = leadA.Wait(cancelCtx, WaitRequest{IDs: []string{w4.ID}, All: true, TimeoutSeconds: 10})
	cancel()
	if err == nil {
		t.Fatal("expected parent context cancellation error")
	}
	// Because parent cancel did not commit, a subsequent local-timeout wait still receives "during-cancel" and commits it.
	res, err := leadA.Wait(e.ctx, WaitRequest{IDs: []string{w4.ID}, All: true, TimeoutSeconds: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || len(res.PeerUpdates) == 0 {
		t.Fatalf("expected timed_out=true with buffered peer updates after uncommitted cancel, got %+v", res)
	}
	// Second local timeout should have zero re-delivered peer updates because commit() ran.
	res2, err := leadA.Wait(e.ctx, WaitRequest{IDs: []string{w4.ID}, All: true, TimeoutSeconds: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !res2.TimedOut || len(res2.PeerUpdates) != 0 {
		t.Fatalf("expected peer updates committed on prior timeout, got %+v", res2.PeerUpdates)
	}
	if _, err := leadA.Cancel(e.ctx, CancelRequest{ID: "w4", Reason: "done"}); err != nil {
		t.Fatal(err)
	}
}

func TestWaitIgnoresThirdPartyPatchAndSupersededOverlap(t *testing.T) {
	// Unit test on peerUpdatesFor + peerHasLiveOverlap for third-party patches,
	// departed peers, and superseded historical scopes.
	now := time.Now()
	run := &model.Run{
		ID:      "r-overlap",
		Primary: "leadA",
		Members: map[string]*model.Member{
			"leadA": {ID: "leadA", Status: model.MemberActive, Scope: []string{"internal/a"}},
			"leadB": {ID: "leadB", Status: model.MemberActive, Scope: []string{"internal/b"}},
			"leadC": {ID: "leadC", Status: model.MemberActive, Scope: []string{"docs/"}},
			"gone":  {ID: "gone", Status: model.MemberActive, Scope: []string{"internal/a"}, Left: &now},
		},
		Order: []model.TaskID{"tB", "tA"},
		Tasks: map[model.TaskID]*model.Task{
			"tB": {
				Spec:  model.TaskSpec{ID: "tB", Kind: model.KindAgent, Title: "B's patch"},
				By:    model.ActorMember("leadB"),
				State: model.StateDone,
				Attempts: []*model.Attempt{{
					ID:     "att-b",
					Phase:  model.PhaseFinished,
					Result: &model.AttemptFinished{Outcome: model.OutcomeDone, Patch: &model.Patch{Paths: []string{"internal/c/x.go"}}},
				}},
			},
			"tA": {
				Spec:  model.TaskSpec{ID: "tA", Kind: model.KindAgent, Title: "A's patch"},
				By:    model.ActorMember("leadA"),
				State: model.StateDone,
				Attempts: []*model.Attempt{{
					ID:     "att-a",
					Phase:  model.PhaseFinished,
					Result: &model.AttemptFinished{Outcome: model.OutcomeDone, Patch: &model.Patch{Paths: []string{"internal/owned/y.go"}}},
				}},
			},
		},
		PeerUpdates: []model.PeerUpdate{
			// leadC initially claimed internal/c (overlapping B's patch, NOT A's!),
			// and earlier claimed internal/a (later narrowed to docs/).
			{Seq: 1, Member: "leadC", Action: "joined", Scope: []string{"internal/c/x.go"}, Time: now},
			{Seq: 2, Member: "leadC", Action: "updated", Scope: []string{"internal/a/foo.go"}, Time: now},
			{Seq: 3, Member: "leadC", Action: "updated", Scope: []string{"docs/"}, Time: now},
			{Seq: 4, Member: "gone", Action: "joined", Scope: []string{"internal/a/bar.go"}, Time: now},
			{Seq: 5, Member: "gone", Action: "left", Time: now},
		},
	}

	updates, maxSeq := peerUpdatesFor(run, "leadA", 0)
	if maxSeq != 5 || len(updates) != 5 {
		t.Fatalf("peerUpdatesFor = (%d updates, seq=%d), want (5, 5)", len(updates), maxSeq)
	}
	// Seq 1 overlaps leadB's patch only — must NOT appear as an overlap for leadA.
	if len(updates[0].Overlaps) != 0 {
		t.Fatalf("third-party patch falsely attributed to leadA: %+v", updates[0].Overlaps)
	}
	// Seq 2 historically overlapped leadA's scope, but leadC narrowed to docs/ -> live overlap must be false.
	if len(updates[1].Overlaps) == 0 {
		t.Fatalf("expected historical overlap recorded on seq 2")
	}
	if peerHasLiveOverlap(run, "leadA", "leadC") {
		t.Fatalf("superseded scope for leadC should not report live overlap")
	}
	// Departed member "gone" must not report live overlap.
	if peerHasLiveOverlap(run, "leadA", "gone") {
		t.Fatalf("departed member should not report live overlap")
	}
	// If leadB updates its live scope to touch leadA's unapplied patch internal/owned/y.go, live overlap is true!
	run.Members["leadB"].Scope = []string{"internal/owned/"}
	if !peerHasLiveOverlap(run, "leadA", "leadB") {
		t.Fatalf("expected live overlap against leadA's unapplied patch")
	}
}

func TestMaxParallelOverrideAndBidirectionalInheritance(t *testing.T) {
	e := newEnv(t, map[string]string{
		"app.txt":    "base\n",
		"swarm.toml": fakeFlowProject("none"),
	})
	lead := openWorktree(e, e.repo, "lead-mp")
	wtPeer := addWorktree(t, e.repo, "peer-mp")
	peer := openWorktree(e, wtPeer, "peer-mp")

	// 1. Explicit <= 0 rejected on Spawn, SpawnBatch, and SpawnFlow (including Preview).
	for _, bad := range []int{0, -3} {
		v := bad
		if _, err := lead.Spawn(e.ctx, SpawnRequest{Task: "hi", MaxParallel: &v}); err == nil || !strings.Contains(err.Error(), "max_parallel must be >= 1") {
			t.Fatalf("Spawn(max_parallel=%d) = %v, want validation error", bad, err)
		}
		if _, err := lead.SpawnBatch(e.ctx, SpawnBatchRequest{MaxParallel: &v, Tasks: []BatchTaskSpec{{Task: "hi"}}}); err == nil || !strings.Contains(err.Error(), "max_parallel must be >= 1") {
			t.Fatalf("SpawnBatch(max_parallel=%d) = %v, want validation error", bad, err)
		}
		if _, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "implement-accept", Task: "hi", Preview: true, MaxParallel: &v}); err == nil || !strings.Contains(err.Error(), "max_parallel must be >= 1") {
			t.Fatalf("SpawnFlow preview(max_parallel=%d) = %v, want validation error", bad, err)
		}
	}

	// 2. Higher max_parallel=14 created via SpawnBatch -> RunInfo.MaxParallel == 14;
	//    follow-up Spawn and sibling auto-attach omitting MaxParallel stay on the same run.
	mp14 := 14
	batch, err := lead.SpawnBatch(e.ctx, SpawnBatchRequest{
		Goal:        "high parallel run",
		MaxParallel: &mp14,
		Tasks:       []BatchTaskSpec{{ID: "b1", Task: "slice 1", Hold: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := lead.Status(e.ctx, StatusRequest{Run: batch.Run})
	if err != nil {
		t.Fatal(err)
	}
	if st.Run == nil || st.Run.MaxParallel != 14 {
		t.Fatalf("RunInfo.MaxParallel = %+v, want 14", st.Run)
	}

	// Conflicting explicit max_parallel on peer must fail BEFORE membership side effects.
	mp8 := 8
	if _, err := peer.Spawn(e.ctx, SpawnRequest{Task: "conflict", MaxParallel: &mp8}); err == nil || !strings.Contains(err.Error(), "already open with max_parallel=14") {
		t.Fatalf("conflicting max_parallel = %v, want conflict error", err)
	}
	if cur := peer.loadSessionCursors(); cur.JoinedRun != "" || len(cur.RunMembers) != 0 {
		t.Fatalf("conflicting max_parallel created membership: %+v", cur)
	}

	// Follow-up spawn from lead and peer omitting MaxParallel inherits frozen 14 without fragmenting.
	ag2, err := lead.Spawn(e.ctx, SpawnRequest{ID: "b2", Task: "follow-up", Hold: true})
	if err != nil || ag2.Run != batch.Run {
		t.Fatalf("lead follow-up fragmented: got run=%q want %q (err=%v)", ag2.Run, batch.Run, err)
	}
	if err := os.WriteFile(filepath.Join(wtPeer, "app.txt"), []byte("peer edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ag3, err := peer.Spawn(e.ctx, SpawnRequest{ID: "b3", Task: "peer follow-up", Hold: true})
	if err != nil || ag3.Run != batch.Run {
		t.Fatalf("peer auto-attach fragmented: got run=%q want %q (err=%v)", ag3.Run, batch.Run, err)
	}

	// 3. Lower max_parallel=2 via SpawnFlow (new_run) -> follow-up omitting MaxParallel inherits 2 cleanly!
	mp2 := 2
	fl, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:        "implement-accept",
		Task:        "narrow parallel run",
		NewRun:      true,
		MaxParallel: &mp2,
	})
	if err != nil {
		t.Fatal(err)
	}
	st2, err := lead.Status(e.ctx, StatusRequest{Run: fl.Run})
	if err != nil {
		t.Fatal(err)
	}
	if st2.Run == nil || st2.Run.MaxParallel != 2 {
		t.Fatalf("flow RunInfo.MaxParallel = %+v, want 2", st2.Run)
	}
	// Join run 2 and verify follow-up omitting max_parallel inherits lower 2 without conflict.
	if _, err := lead.JoinRun(e.ctx, JoinRunRequest{Run: fl.Run}); err != nil {
		t.Fatal(err)
	}
	ag4, err := lead.Spawn(e.ctx, SpawnRequest{ID: "f-extra", Task: "extra", Hold: true})
	if err != nil || ag4.Run != fl.Run {
		t.Fatalf("lower max_parallel follow-up = %+v (%v)", ag4, err)
	}

	// 4. runCoalesceKey differentiates distinct MaxParallel values.
	cfg, err := config.Load(config.Options{Env: e.getenv, ProjectFile: config.FindProjectFile(e.repo)})
	if err != nil {
		t.Fatal(err)
	}
	specA := cfg.RunSpec()
	specB := cfg.RunSpec()
	specA.Session, specB.Session = "s", "s"
	specA.Policy.MaxParallel = 4
	specB.Policy.MaxParallel = 14
	if runCoalesceKey(specA) == runCoalesceKey(specB) {
		t.Fatal("runCoalesceKey ignored Policy.MaxParallel")
	}
	specB.Policy.MaxParallel = 4
	if runCoalesceKey(specA) != runCoalesceKey(specB) {
		t.Fatal("runCoalesceKey differed for identical Policy.MaxParallel")
	}
}

func TestRetryTitleClientFlow(t *testing.T) {
	e := newEnv(t, map[string]string{
		"app.txt":    "base\n",
		"swarm.toml": fakeFlowProject("none"),
	})
	e.startNode("n1")
	lead := openWorktree(e, e.repo, "lead-rt")
	ag, err := lead.Spawn(e.ctx, SpawnRequest{
		ID:      "r1",
		Title:   "stale-model-label",
		Harness: "fake",
		Task:    "FAKE_EXIT:1\nFAKE_RESULT:boom",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{ag.ID}, All: true, TimeoutSeconds: 15}); err != nil {
		t.Fatal(err)
	}
	newTitle := "fresh-retry-label"
	fixedTask := "ok"
	retried, err := lead.Retry(e.ctx, RetryRequest{
		ID:    ag.ID,
		Title: &newTitle,
		Task:  &fixedTask,
	})
	if err != nil {
		t.Fatal(err)
	}
	if retried.Title != newTitle {
		t.Fatalf("retried title = %q, want %q", retried.Title, newTitle)
	}
	res, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{ag.ID}, All: true, TimeoutSeconds: 15})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Settled) != 1 || res.Settled[0].State != "done" || res.Settled[0].Title != newTitle {
		t.Fatalf("unexpected settled retried agent: %+v", res.Settled)
	}
}
