package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// crossEnv starts a server and node, with a lead session holding a gated run
// A (so run A exists without settling) and a foreign run B whose agent "same"
// has settled. It returns both run ids and the lead session.
func crossEnv(t *testing.T) (*testEnv, *Session, model.RunID, model.RunID) {
	t.Helper()
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	e.startNode("n1")
	lead := e.session("lead")
	gate, err := lead.Spawn(e.ctx, SpawnRequest{ID: "gate", Task: "a gate", Hold: true, Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	runA := model.RunID(gate.Run)
	b1, err := lead.Spawn(e.ctx, SpawnRequest{Workspace: "none", Goal: "run b", ID: "same", Task: "FAKE_RESULT:done-b", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	runB := model.RunID(b1.Run)
	if runA == runB {
		t.Fatal("expected two distinct runs")
	}
	if _, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{"same"}, TimeoutSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	return e, lead, runA, runB
}

// TestForeignFollowReadOnly: a foreign follow succeeds over a qualified id
// without caching the foreign run view; an attempt-mode follow with a REAL
// foreign task id is refused plainly and never fetches the foreign run
// endpoint (a request counter proves it).
func TestForeignFollowReadOnly(t *testing.T) {
	e, _, runA, runB := crossEnv(t)

	// Count requests to run B's endpoints from here on.
	var bHits atomic.Int32
	e.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, string(runB)) {
				bHits.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	}
	e.restartServer()

	otherRepo := gitRepo(t, map[string]string{"x.txt": "x\n"})
	other, err := Open(e.ctx, Options{Dir: otherRepo, Session: "outsider", API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}

	// A qualified foreign id follows successfully, streaming the agent's log...
	var out strings.Builder
	if err := other.FollowLog(e.ctx, string(runB)+"/same", &out); err != nil {
		t.Fatalf("foreign FollowLog: %v", err)
	}
	if strings.TrimSpace(out.String()) == "" {
		t.Error("foreign follow streamed nothing")
	}
	// ...and leaves the foreign run's view out of the outsider's session.
	if other.view(runB) != nil {
		t.Error("foreign follow cached the foreign run view")
	}
	hitsAfterSuccess := bHits.Load()
	if hitsAfterSuccess == 0 {
		t.Fatal("sanity: the successful follow did not fetch the foreign run at all")
	}

	// Attempt mode refuses a real foreign task id WITHOUT fetching the run.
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
	err = att.FollowLog(e.ctx, string(runB)+"/same", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "only its own run") {
		t.Fatalf("attempt FollowLog on a foreign task = %v, want a plain refusal", err)
	}
	if got := bHits.Load(); got != hitsAfterSuccess {
		t.Fatalf("attempt-mode follow fetched the foreign run endpoint %d time(s)", got-hitsAfterSuccess)
	}
}

// TestWaitForeignQualificationAndCursorFile covers the wait fixes: a foreign
// wait qualifies positional ids against --run (conflicting B/agent --run A is
// a usage error, a bare id resolves within A alone), a foreign-only wait never
// creates a cursor file, and foreign wait views stay out of the session.
func TestWaitForeignQualificationAndCursorFile(t *testing.T) {
	e, _, runA, runB := crossEnv(t)

	// A second run with an agent under the SAME bare id, so the old
	// session-wide resolution would call a bare id ambiguous.
	c1, err := e.session("lead").Spawn(e.ctx, SpawnRequest{ID: "same", Task: "FAKE_RESULT:done-a", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if model.RunID(c1.Run) != runA {
		t.Fatalf("c1 landed in run %s, not %s", c1.Run, runA)
	}

	otherRepo := gitRepo(t, map[string]string{"x.txt": "x\n"})
	other, err := Open(e.ctx, Options{Dir: otherRepo, Session: "outsider", API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}

	// A qualified id of the OTHER run with --run A is a usage error.
	if _, err := other.Wait(e.ctx, WaitRequest{Run: string(runA), IDs: []string{string(runB) + "/same"}, TimeoutSeconds: 10}); err == nil ||
		!strings.Contains(err.Error(), "belongs to run") {
		t.Fatalf("Wait(--run A, B/same) = %v, want a run-qualification refusal", err)
	}

	// A bare id present in both runs resolves strictly within --run A.
	wres, err := other.Wait(e.ctx, WaitRequest{Run: string(runA), IDs: []string{"same"}, TimeoutSeconds: 30})
	if err != nil {
		t.Fatalf("Wait(--run A, same): %v", err)
	}
	if len(wres.Settled) != 1 || wres.Settled[0].ID != "same" || wres.Settled[0].Run != string(runA) {
		t.Fatalf("Wait(--run A, same) settled = %+v, want exactly run A's agent", wres.Settled)
	}
	// The read-only wait recorded nothing in the outsider's cursors.
	if cur := other.loadSessionCursors(); len(cur.Reported) != 0 {
		t.Fatalf("wait recorded foreign settlements: %+v", cur)
	}

	// A foreign-only wait in a fresh session creates NO cursor file at all.
	freshRepo := gitRepo(t, map[string]string{"y.txt": "y\n"})
	fresh, err := Open(e.ctx, Options{Dir: freshRepo, Session: "waiter", API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Wait(e.ctx, WaitRequest{Run: string(runB), TimeoutSeconds: 10}); err != nil {
		t.Fatalf("foreign-only Wait: %v", err)
	}
	if fresh.state != "" {
		if _, err := os.Stat(filepath.Join(fresh.state, "waiter.json")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("foreign-only wait created a cursor file: %v", err)
		}
	}
}

// TestQualifiedReadsOutsideGitRepo: explicit <run>/<task> ids and --run reads
// work from a directory outside any git checkout instead of failing with the
// no-checkout error.
func TestQualifiedReadsOutsideGitRepo(t *testing.T) {
	e, _, _, runB := crossEnv(t)

	nonGit := t.TempDir()
	outside, err := Open(e.ctx, Options{Dir: nonGit, Session: "outside", API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}

	in, err := outside.Inspect(e.ctx, InspectRequest{ID: string(runB) + "/same"})
	if err != nil || in.Agent == nil || in.Agent.ID != "same" {
		t.Fatalf("Inspect outside a repo = %+v, %v", in, err)
	}
	var out strings.Builder
	if err := outside.FollowLog(e.ctx, string(runB)+"/same", &out); err != nil {
		t.Fatalf("FollowLog outside a repo: %v", err)
	}
	if strings.TrimSpace(out.String()) == "" {
		t.Error("follow outside a repo streamed nothing")
	}
	wres, err := outside.Wait(e.ctx, WaitRequest{Run: string(runB), TimeoutSeconds: 10})
	if err != nil {
		t.Fatalf("Wait --run outside a repo: %v", err)
	}
	_ = wres
	// A positional QUALIFIED id with no --run resolves across sessions too,
	// even outside a git checkout, and never writes the foreign settlement
	// into the outsider's cursors.
	qres, err := outside.Wait(e.ctx, WaitRequest{IDs: []string{string(runB) + "/same"}, TimeoutSeconds: 10})
	if err != nil {
		t.Fatalf("Wait with qualified foreign id outside a repo: %v", err)
	}
	if len(qres.Settled) != 1 || qres.Settled[0].ID != "same" || qres.Settled[0].Run != string(runB) {
		t.Fatalf("Wait(B/same) settled = %+v, want exactly run B's agent", qres.Settled)
	}
	if cur := outside.loadSessionCursors(); len(cur.Reported) != 0 {
		t.Fatalf("qualified foreign wait recorded settlements: %+v", cur)
	}
	if st, err := outside.Status(e.ctx, StatusRequest{Run: string(runB)}); err != nil || st.Run == nil {
		t.Fatalf("Status --run outside a repo = %+v, %v", st, err)
	}
}

// TestAgentsInRunIgnoresUnrelatedRunFailure: watching one run (status
// --watch --run A) fetches run A directly, so a persistent 503 on an unrelated
// session run never blocks it.
func TestAgentsInRunIgnoresUnrelatedRunFailure(t *testing.T) {
	e, lead, runA, runB := crossEnv(t)
	e.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, string(runB)) {
				w.Header().Set(api.HeaderError, "1")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				json.NewEncoder(w).Encode(api.Error{Code: api.CodeInternal, Message: "unrelated run is unhappy"})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	e.restartServer()

	// The session still lists both runs, so any poll that refreshed the
	// session-wide views first would hit run B's 503 and fail.
	if _, err := lead.Agents(e.ctx); err == nil {
		t.Fatal("sanity: the session-wide refresh should hit run B's 503 now")
	}
	agents, err := lead.AgentsInRun(e.ctx, runA)
	if err != nil {
		t.Fatalf("AgentsInRun with an unrelated 503 run: %v", err)
	}
	if len(agents) != 1 || agents[0].ID != "gate" {
		t.Fatalf("AgentsInRun(%s) = %+v, want exactly run A's agent", runA, agents)
	}
}

// TestNonAuthoritative404Preserved: an intermediary's 404 (no Swarm error
// header) for an explicitly named run stays a proxy error instead of being
// reported as an unknown agent or "no such run".
func TestNonAuthoritative404Preserved(t *testing.T) {
	e, _, _, runB := crossEnv(t)
	e.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, string(runB)) {
				w.WriteHeader(http.StatusNotFound) // no HeaderError: a proxy's plain 404
				fmt.Fprint(w, "proxy says no")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	e.restartServer()

	nonGit := t.TempDir()
	outside, err := Open(e.ctx, Options{Dir: nonGit, Session: "outside", API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}
	_, err = outside.Inspect(e.ctx, InspectRequest{ID: string(runB) + "/same"})
	if err == nil || errors.Is(err, ErrUnknownAgent) || !strings.Contains(err.Error(), "404") {
		t.Fatalf("Inspect through a non-authoritative 404 = %v, want the proxy error preserved", err)
	}
	if _, err := outside.Wait(e.ctx, WaitRequest{Run: string(runB), TimeoutSeconds: 5}); err == nil || errors.Is(err, ErrUnknownAgent) {
		t.Fatalf("Wait --run through a non-authoritative 404 = %v, want the proxy error preserved", err)
	}
}

// TestFollowLogLiveRefreshOwnership: a live FollowLog refresh updates the
// run's cached view only when the session actually owns the run. A formerly
// joined run whose cached view outlived the join stays read-local: the
// foreign refresh must not touch the cache.
func TestFollowLogLiveRefreshOwnership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session string // the run's owning session
		repoKey string // optional matching repo key on an unjoined foreign run
		wantVer uint64 // cached version after the follow
	}{
		{"foreign", "someone-else", "", 1},                   // formerly joined: cached view stays untouched
		{"same_repo_unjoined", "someone-else", "repo-k1", 1}, // unjoined same-repo run: cached view stays untouched
		{"owned", "test", "", 4},                             // the session's own run: cache refreshes to the newest view
	} {
		t.Run(tc.name, func(t *testing.T) {
			views := map[model.RunID]*api.RunView{}
			pre := followTestView(model.StateRunning, model.PhaseRunning)
			pre.Run.Spec.Session = tc.session
			pre.Run.Spec.RepoKey = tc.repoKey
			pre.Version = 1
			views[pre.Run.ID] = &pre

			var runCalls atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc(api.RouteRuns.Path, func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `[]`) // the run is not listed for this session
			})
			mux.HandleFunc(api.RouteRun.Path, func(w http.ResponseWriter, _ *http.Request) {
				i := runCalls.Add(1)
				v := followTestView(model.StateRunning, model.PhaseRunning)
				v.Run.Spec.Session = tc.session
				v.Run.Spec.RepoKey = tc.repoKey
				v.Version = uint64(i + 1)
				if i == 3 { // settled after two live refreshes
					v = followTestView(model.StateFailed, model.PhaseFinished)
					v.Run.Spec.Session = tc.session
					v.Run.Spec.RepoKey = tc.repoKey
					v.Version = uint64(i + 1)
				}
				if err := json.NewEncoder(w).Encode(v); err != nil {
					t.Error(err)
				}
			})
			mux.HandleFunc(api.RouteLogGet.Path, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get(api.ParamWait) != "0" {
					w.Header().Set(api.HeaderLogSize, "0") // no log bytes: exercise the live refresh path
				}
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			c, err := api.New(server.URL, "", api.WithTimeout(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			s := &Session{id: "test", repoKey: tc.repoKey, api: c, views: views}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := s.FollowLog(ctx, "r1/a1", io.Discard); err != nil {
				t.Fatal(err)
			}
			if got := s.view("r1"); got == nil || got.Version != tc.wantVer {
				t.Fatalf("after a %s follow the cached view version = %v, want %d", tc.name, got, tc.wantVer)
			}
		})
	}
}

// TestMessageRunConflictBeforeLookup: message B/agent --run A is refused as a
// conflict before any lookup, so the write can never land on run B.
func TestMessageRunConflictBeforeLookup(t *testing.T) {
	e, _, _, runB := crossEnv(t)

	otherRepo := gitRepo(t, map[string]string{"x.txt": "x\n"})
	other, err := Open(e.ctx, Options{Dir: otherRepo, Session: "outsider", API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}
	_, err = other.Message(e.ctx, MessageRequest{To: string(runB) + "/same", Run: "r-conflict", Text: "hello"})
	if err == nil || !strings.Contains(err.Error(), "belongs to run") {
		t.Fatalf("Message(B/same --run A) = %v, want a run-qualification refusal", err)
	}
}

// TestWaitRejectsConflictBeforeForeignFetch: Wait(Run: A, IDs: ["B/agent"])
// must report the conflicting run selector BEFORE probing B, so a 503 on B
// never displaces the selector validation error.
func TestWaitRejectsConflictBeforeForeignFetch(t *testing.T) {
	var bHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc(api.RouteRuns.Path, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[]`)
	})
	mux.HandleFunc("/v1/runs/r-bad", func(w http.ResponseWriter, _ *http.Request) {
		bHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := api.New(srv.URL, "", api.WithTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{id: "test", api: c, views: map[model.RunID]*api.RunView{}}
	_, err = s.Wait(t.Context(), WaitRequest{Run: "r-good", IDs: []string{"r-bad/a1"}})
	if err == nil || !strings.Contains(err.Error(), "belongs to run") {
		t.Fatalf("Wait(Run: r-good, IDs: [r-bad/a1]) = %v, want belongs to run error", err)
	}
	if bHits.Load() != 0 {
		t.Fatalf("Wait fetched conflicting run r-bad %d times before validating selector", bHits.Load())
	}
}

// TestAgentsInRunForwardsMemberHeaders: direct --watch --run polling forwards
// established Swarm-Member and Swarm-Client headers so member presence keeps
// refreshing on owned/joined runs.
func TestAgentsInRunForwardsMemberHeaders(t *testing.T) {
	var gotMember, gotClient string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/runs/r1", func(w http.ResponseWriter, r *http.Request) {
		gotMember = r.Header.Get(api.HeaderMember)
		gotClient = r.Header.Get(api.HeaderClient)
		v := followTestView(model.StateRunning, model.PhaseRunning)
		json.NewEncoder(w).Encode(v)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := api.New(srv.URL, "", api.WithTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	s := &Session{id: "test", state: stateDir, api: c, now: time.Now, views: map[model.RunID]*api.RunView{}}
	if err := s.updateSessionCursors(func(sc *cursors) {
		if sc.RunMembers == nil {
			sc.RunMembers = map[model.RunID]MemberBinding{}
		}
		sc.RunMembers["r1"] = MemberBinding{ID: "lead-main", ClientID: "cli-42"}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AgentsInRun(t.Context(), "r1"); err != nil {
		t.Fatal(err)
	}
	if gotMember != "lead-main" || gotClient != "cli-42" {
		t.Fatalf("AgentsInRun sent member=%q client=%q, want lead-main / cli-42", gotMember, gotClient)
	}
}
