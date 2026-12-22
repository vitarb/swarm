package client

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestIndependentScratchIgnoresRepoJoin(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	lead := openWorktree(e, e.repo, "lead-a")
	repoAgent, err := lead.Spawn(e.ctx, SpawnRequest{Task: "repo gate", Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	peer := openWorktree(e, addWorktree(t, e.repo, "peer"), "peer")
	if _, err := peer.Spawn(e.ctx, SpawnRequest{Task: "attach", Hold: true}); err != nil {
		t.Fatal(err)
	}
	scratch, err := peer.Spawn(e.ctx, SpawnRequest{Task: "scratch gate", Workspace: "none", Hold: true})
	if err != nil || scratch.Run == repoAgent.Run {
		t.Fatalf("scratch spawn = %+v (%v)", scratch, err)
	}
	batch, err := peer.SpawnBatch(e.ctx, SpawnBatchRequest{
		Workspace: "none",
		Tasks: []BatchTaskSpec{
			{ID: "opt1", Task: "research option 1", Hold: true, Isolated: true},
			{ID: "opt2", Task: "research option 2", Hold: true, Isolated: true},
		},
	})
	if err != nil || batch.Run != scratch.Run {
		t.Fatalf("scratch batch = %+v (%v)", batch, err)
	}
	if _, err := peer.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "implement-accept", Task: "scratch flow", Workspace: "none", Preview: true}); err == nil {
		t.Fatalf("expected implement-accept to refuse scratch workspace")
	}
	_, err = peer.Spawn(e.ctx, SpawnRequest{Run: repoAgent.Run, Task: "invalid", Workspace: "none"})
	mustErr(t, err, "repository run", "scratch")
	_, err = peer.Spawn(e.ctx, SpawnRequest{Ref: []string{repoAgent.ID}, Task: "invalid", Workspace: "none"})
	mustErr(t, err, "repository run", "scratch")
	if cur := peer.loadSessionCursors(); cur.JoinedRun != model.RunID(repoAgent.Run) {
		t.Fatalf("scratch declarations lost the repository pin: %+v", cur)
	}
}

func TestFirstCrossWorktreeDeclarationResolvesDependencies(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	lead := openWorktree(e, e.repo, "lead-a")
	seed, err := lead.Spawn(e.ctx, SpawnRequest{ID: "source", Task: "seed a dependency", Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	wt := addWorktree(t, e.repo, "dep-peers")
	for _, tc := range []struct {
		name, run string
		from, ref []string
	}{
		{"explicit", seed.Run, nil, []string{seed.ID}},
		{"qualified", "", []string{seed.Run + "/" + seed.ID}, nil},
		{"repo", "", nil, []string{seed.ID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := openWorktree(e, wt, tc.name)
			flow := SpawnFlowRequest{Flow: "implement-accept", Task: "design", Run: tc.run, From: tc.from, Ref: tc.ref, Preview: true}
			preview, err := peer.SpawnFlow(e.ctx, flow)
			if err != nil || preview.Run != seed.Run {
				t.Fatalf("flow preview with dependency = %+v (%v)", preview, err)
			}
			if cur := peer.loadSessionCursors(); len(cur.RunMembers) != 0 {
				t.Fatalf("preview attached membership: %+v", cur)
			}
			if tc.name == "explicit" {
				flow.Preview = false
				got, err := peer.SpawnFlow(e.ctx, flow)
				if err != nil || got.Run != seed.Run || len(got.Agents) != 2 {
					t.Fatalf("flow execution with dependency = %+v (%v)", got, err)
				}
				return
			}
			if tc.name == "qualified" {
				got, err := peer.Spawn(e.ctx, SpawnRequest{Task: "dependent work", From: tc.from, Hold: true})
				if err != nil || got.Run != seed.Run || !slices.Equal(got.From, []string{seed.ID}) {
					t.Fatalf("single spawn with dependency = %+v (%v)", got, err)
				}
				return
			}
			got, err := peer.SpawnBatch(e.ctx, SpawnBatchRequest{Run: tc.run, Tasks: []BatchTaskSpec{
				{Task: "dependent work", From: tc.from, Ref: tc.ref, Hold: true},
			}})
			if err != nil || got.Run != seed.Run || len(got.Agents) != 1 {
				t.Fatalf("batch with dependency = %+v (%v)", got, err)
			}
		})
	}
	other, err := lead.Spawn(e.ctx, SpawnRequest{NewRun: true, Task: "other run", Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	peer := openWorktree(e, wt, "cross-run")
	_, err = peer.Spawn(e.ctx, SpawnRequest{Run: seed.Run, Ref: []string{other.Run + "/" + other.ID}, Task: "cannot cross runs"})
	mustErr(t, err, seed.Run, other.Run, "same run")
}

func TestSpawnReportsScopeOverlapsForSingleAndBatch(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	lead := openWorktree(e, e.repo, "lead-a")
	seed, err := lead.Spawn(e.ctx, SpawnRequest{Task: "seed", Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lead.JoinRun(e.ctx, JoinRunRequest{Run: seed.Run, Scope: []string{"app.txt"}}); err != nil {
		t.Fatal(err)
	}
	peer := openWorktree(e, addWorktree(t, e.repo, "peer"), "peer")
	if _, err := peer.JoinRun(e.ctx, JoinRunRequest{Run: seed.Run, Scope: []string{"app.txt"}}); err != nil {
		t.Fatal(err)
	}
	single, err := peer.Spawn(e.ctx, SpawnRequest{Task: "single", Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	batch, err := peer.SpawnBatch(e.ctx, SpawnBatchRequest{Tasks: []BatchTaskSpec{{Task: "batch", Hold: true}}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(warnings []string) bool {
		return slices.ContainsFunc(warnings, func(w string) bool {
			return strings.Contains(w, "scope overlaps with lead:lead-a") && strings.Contains(w, "app.txt")
		})
	}
	if !check(single.Warnings) || !check(batch.Warnings) {
		t.Fatalf("missing overlap warnings: single=%v, batch=%v", single.Warnings, batch.Warnings)
	}
}

func TestSpawnRetriesUseDeclaredIDsAndScopeKeysByClient(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	lead := openWorktree(e, e.repo, "lead-a")
	single := SpawnRequest{Task: "a keyed single", Key: "single", Hold: true}
	initial, err := lead.Spawn(e.ctx, single)
	if err != nil {
		t.Fatal(err)
	}
	reopened := openWorktree(e, e.repo, "lead-a")
	again, err := reopened.Spawn(e.ctx, single)
	if err != nil || again.ID != initial.ID {
		t.Fatalf("single retry = %+v (%v), want %s", again, err, initial.ID)
	}
	peer := openWorktree(e, addWorktree(t, e.repo, "peer"), "peer")
	peerAgent, err := peer.Spawn(e.ctx, single)
	if err != nil || peerAgent.ID == initial.ID || peerAgent.Run != initial.Run || peerAgent.By != "lead:peer" {
		t.Fatalf("another caller's key unexpectedly reused %s: %+v (%v)", initial.ID, peerAgent, err)
	}
	batch := SpawnBatchRequest{Key: "batch", Tasks: []BatchTaskSpec{
		{Task: "generated", Hold: true, Ref: []string{"seed"}},
		{ID: "seed", Task: "declared first", Hold: true},
	}}
	first, err := peer.SpawnBatch(e.ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := peer.SpawnBatch(e.ctx, batch)
	if err != nil || len(retry.Agents) != 2 || retry.Agents[0].ID != first.Agents[0].ID || retry.Agents[1].ID != "seed" {
		t.Fatalf("batch retry = %+v (%v), want %+v", retry, err, first)
	}
	cur := peer.loadSessionCursors()
	if len(cur.Spawned) != 3 || !cur.Spawned[reportKey(model.RunID(first.Run), model.TaskID(first.Agents[0].ID))] {
		t.Fatalf("spawn cursors include unassigned IDs: %+v", cur.Spawned)
	}
}

func TestFailedAutomaticAttachmentLeavesNoPinOrActiveMember(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	lead := openWorktree(e, e.repo, "lead-a")
	a, err := lead.Spawn(e.ctx, SpawnRequest{ID: "seed", Task: "seed", Hold: true, MaxTasks: 1})
	if err != nil {
		t.Fatal(err)
	}
	peer := openWorktree(e, addWorktree(t, e.repo, "failed-peer"), "failed-peer")
	_, err = peer.Spawn(e.ctx, SpawnRequest{ID: a.ID, Task: "duplicate"})
	mustErr(t, err, "already has an agent")
	rid := model.RunID(a.Run)
	v, err := e.api.Run(e.ctx, rid, 0, 0)
	if err != nil || v.Run.Members["failed-peer"] != nil {
		t.Fatalf("duplicate validation joined a member: %+v (%v)", v, err)
	}
	_, err = peer.SpawnBatch(e.ctx, SpawnBatchRequest{Tasks: []BatchTaskSpec{{Task: "over budget"}}})
	mustErr(t, err, "over budget")
	v, err = e.api.Run(e.ctx, rid, 0, 0)
	if err != nil || v.Run.Members["failed-peer"].Active() {
		t.Fatalf("failed declaration left a peer active: %+v (%v)", v, err)
	}
	if cur := peer.loadSessionCursors(); cur.JoinedRun != "" || cur.ActiveRun != "" || len(cur.RunMembers) != 0 {
		t.Fatalf("failed declaration left session pinned: %+v", cur)
	}
}

func TestFlowPreviewChecksRepoCompatibilityAndBind(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n", "swarm.toml": fakeFlowProject("bind") + "\n[roles.reader]\nread_only = true\n"})
	lead := openWorktree(e, e.repo, "lead-a")
	a, err := lead.Spawn(e.ctx, SpawnRequest{Task: "seed", Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	wt := addWorktree(t, e.repo, "preview-peer")
	peer := openWorktree(e, wt, "peer")
	for _, preview := range []bool{true, false} {
		_, err = peer.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "implement-accept", Task: "write from sibling", Preview: preview})
		mustErr(t, err, "deps=bind", "cross-worktree writable execution")
	}
	writeFile(t, filepath.Join(wt, "swarm.toml"), fakeFlowProject("none"))
	peer = openWorktree(e, wt, "peer")
	_, err = peer.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "implement-accept", Task: "drift check", Preview: true})
	mustErr(t, err, "uses different run configuration")
	// On explicit frozen run, deps=bind still guards cross-worktree writable flows,
	// while a read-only spawn using a frozen read-only role succeeds cleanly!
	_, err = peer.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "implement-accept", Run: a.Run, Task: "explicit frozen run", Preview: true})
	mustErr(t, err, "deps=bind", "cross-worktree writable execution")

	if cur := peer.loadSessionCursors(); len(cur.RunMembers) != 0 || cur.JoinedRun != "" {
		t.Fatalf("preview and declined execution changed membership: %+v", cur)
	}
	if _, err := peer.Spawn(e.ctx, SpawnRequest{Run: a.Run, Role: "reader", Task: "use frozen read-only role", Hold: true}); err != nil {
		t.Fatalf("explicit spawn with frozen read-only role: %v", err)
	}
}

func TestSelfLeaveUnpinsWhenServerUnreachableAndReportsCursorErrors(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	lead := openWorktree(e, e.repo, "lead-a")
	a, err := lead.Spawn(e.ctx, SpawnRequest{Task: "seed", Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	peer := openWorktree(e, addWorktree(t, e.repo, "leave-peer"), "peer")
	if _, err := peer.JoinRun(e.ctx, JoinRunRequest{Run: a.Run}); err != nil {
		t.Fatal(err)
	}
	e.stopServer()
	_, err = peer.JoinRun(e.ctx, JoinRunRequest{Leave: true})
	mustErr(t, err, "remote leave", "could not be confirmed")
	if cur := peer.loadSessionCursors(); cur.JoinedRun != "" || cur.ActiveRun != "" {
		t.Fatalf("transport failure left session pinned: %+v", cur)
	}
	e.startServer()
	lock := peer.cursorFile() + ".lock"
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = peer.JoinRun(e.ctx, JoinRunRequest{Run: a.Run, Leave: true})
	mustErr(t, err, "clearing local pin", ".lock")
	v, err := e.api.Run(e.ctx, model.RunID(a.Run), 0, 0)
	if err != nil || v.Run.Members["peer"].Active() {
		t.Fatalf("remote cleanup did not complete: %+v (%v)", v, err)
	}
}

func TestApplyRejectsChangedBindingBeforeCheckoutWrites(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	e.startNode("n1")
	lead := openWorktree(e, e.repo, "lead-a")
	seed, err := lead.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:app.txt:worker change", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{seed.ID}, TimeoutSeconds: 15})
	if err != nil || len(settled.Settled) != 1 || settled.Settled[0].Patch == nil {
		t.Fatalf("test patch unavailable: %+v (%v)", settled, err)
	}
	request := ApplyRequest{ID: seed.ID, ExpectedSHA: settled.Settled[0].Patch.SHA}

	for _, change := range []string{"inactive", "taken over", "taken over after lookup"} {
		t.Run(change, func(t *testing.T) {
			name := model.NameFrom(change)
			wt := addWorktree(t, e.repo, name)
			peer := openWorktree(e, wt, name)
			joined, err := peer.JoinRun(e.ctx, JoinRunRequest{Run: seed.Run, Status: string(model.MemberPlanning)})
			if err != nil {
				t.Fatal(err)
			}
			rid := model.RunID(seed.Run)
			if change == "inactive" {
				b := peer.loadSessionCursors().RunMembers[rid]
				if _, err := e.api.WithMember(b.ID, b.ClientID).LeaveMember(e.ctx, rid, b.ID, api.LeaveMemberRequest{}); err != nil {
					t.Fatal(err)
				}
			} else {
				takeover := func() error {
					_, err := e.api.JoinMember(e.ctx, rid, api.JoinMemberRequest{
						ID: joined.Member.ID, ClientID: "new-owner", Takeover: true, ExpectedRev: joined.Member.Rev,
					})
					return err
				}
				if change == "taken over" {
					if err := takeover(); err != nil {
						t.Fatal(err)
					}
				} else {
					// Serve the old binding to the initial lookup, then replace
					// it before the caller can reach the checkout lock.
					var lookups atomic.Int32
					handler := e.srv.Handler()
					proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method != http.MethodGet || r.URL.Path != api.RouteRun.Expand(seed.Run) || lookups.Add(1) != 1 {
							handler.ServeHTTP(w, r)
							return
						}
						old := httptest.NewRecorder()
						handler.ServeHTTP(old, r)
						if err := takeover(); err != nil {
							t.Errorf("takeover: %v", err)
						}
						for k, values := range old.Header() {
							w.Header()[k] = values
						}
						w.WriteHeader(old.Code)
						_, _ = w.Write(old.Body.Bytes())
					}))
					t.Cleanup(proxy.Close)
					peer.api, err = api.New(proxy.URL, testToken)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			_, err = peer.Apply(e.ctx, request)
			if change == "inactive" {
				mustErr(t, err, "no longer active")
			} else {
				mustErr(t, err, "belongs to another session")
			}
			if got := readFile(t, filepath.Join(wt, "app.txt")); got != "base\n" {
				t.Fatalf("invalid binding changed disk: %q", got)
			}
			v, err := e.api.Run(e.ctx, rid, 0, 0)
			if err != nil || len(v.Run.Applied) != 0 {
				t.Fatalf("invalid apply produced receipt: %+v (%v)", v, err)
			}
		})
	}
}
