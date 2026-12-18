package client

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/config"
)

// instance opens a session on the checkout as a Lead instance would: the
// session detected from the checkout, the instance from the harness's
// variable ("" = a plain terminal).
func (e *testEnv) instance(id string) *Session {
	e.t.Helper()
	getenv := func(k string) string {
		if k == "CLAUDE_CODE_SESSION_ID" {
			return id
		}
		return e.getenv(k)
	}
	s, err := Open(e.ctx, Options{Dir: e.repo, API: e.api, Getenv: getenv})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { s.Close() })
	return s
}

func settledIDs(res *WaitResult) []string {
	var ids []string
	for _, ag := range res.Settled {
		ids = append(ids, ag.ID)
	}
	slices.Sort(ids)
	return ids
}

// TestInstancesShareTheCheckout: a terminal sees, inspects and applies what a
// Lead started in the same checkout, while each instance's wait reports only
// its own agents, each once.
func TestInstancesShareTheCheckout(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	e.startNode("n1")
	lead, other, term := e.instance("claude-1"), e.instance("claude-2"), e.instance("")
	if lead.ID() != term.ID() || lead.ID() != other.ID() || !strings.HasPrefix(lead.ID(), "dir-") {
		t.Fatalf("sessions %s %s %s: one checkout is one session", lead.ID(), other.ID(), term.ID())
	}

	if _, err := lead.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:out.txt:hi", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Spawn(e.ctx, SpawnRequest{Task: "FAKE_RESULT:other", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	if _, err := term.Spawn(e.ctx, SpawnRequest{Task: "FAKE_RESULT:term", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}

	for s, want := range map[*Session]string{lead: "a1", other: "a2", term: "a3"} {
		var got []string
		for range 4 {
			res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
			if err != nil || res.TimedOut {
				t.Fatalf("instance %q wait failed: %+v (%v)", s.instance, res, err)
			}
			got = append(got, settledIDs(res)...)
			if len(res.Running) == 0 && len(got) > 0 {
				break
			}
		}
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Fatalf("instance %q waits for %v, want only its own %s", s.instance, got, want)
		}
		res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 1})
		if err != nil || res.TimedOut || len(res.Settled)+len(res.Running) != 0 {
			t.Fatalf("instance %q is told twice: %+v %v", s.instance, res, err)
		}
	}

	// The terminal works on the Lead's agent by name.
	agents, err := term.Agents(e.ctx)
	if err != nil || len(agents) != 3 {
		t.Fatalf("the terminal sees %+v %v", agents, err)
	}
	res, err := term.Wait(e.ctx, WaitRequest{IDs: []string{"a1"}})
	if err != nil || len(res.Settled) != 1 || res.Settled[0].Patch == nil {
		t.Fatalf("a wait naming another instance's agent: %+v %v", res, err)
	}
	if in, err := term.Inspect(e.ctx, InspectRequest{ID: "a1", View: ViewDiff}); err != nil || !strings.Contains(in.Text, "+hi") {
		t.Fatalf("inspect from the terminal: %+v %v", in, err)
	}
	if _, err := term.Apply(e.ctx, ApplyRequest{ID: "a1", ExpectedSHA: res.Settled[0].Patch.SHA}); err != nil {
		t.Fatalf("apply from the terminal: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(e.repo, "out.txt")); string(b) != "hi\n" {
		t.Errorf("out.txt = %q", b)
	}
	// The terminal's look at a1 did not use up the Lead's report: there was
	// none left, and there is still none.
	if res, err := lead.Wait(e.ctx, WaitRequest{TimeoutSeconds: 1}); err != nil || len(res.Settled) != 0 {
		t.Errorf("the lead after the terminal's wait: %+v %v", res, err)
	}
}

// TestCancelIsNotNews: an agent the Lead cancelled is not reported by its
// next wait; named explicitly, it still is.
func TestCancelIsNotNews(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	s := e.instance("claude-1")
	for range 2 {
		if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "x", Harness: "fake"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Cancel(e.ctx, CancelRequest{ID: "a1"}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 1})
	if err != nil || len(res.Settled) != 0 || len(res.Running) != 1 || res.Running[0].ID != "a2" {
		t.Fatalf("wait after cancelling a1: %+v %v", res, err)
	}
	res, err = s.Wait(e.ctx, WaitRequest{IDs: []string{"a1"}})
	if err != nil || len(res.Settled) != 1 || res.Settled[0].State != "cancelled" {
		t.Fatalf("wait a1: %+v %v", res, err)
	}
	// Another instance did not cancel it; to it a1 is not its own either.
	if res, err := e.instance("claude-2").Wait(e.ctx, WaitRequest{TimeoutSeconds: 1}); err != nil || len(res.Settled)+len(res.Running) != 0 {
		t.Fatalf("another instance: %+v %v", res, err)
	}
}

// TestConcurrentInstancesGetDistinctIDs: Leads in one checkout share the id
// space; spawning at once, they never get the same generated id.
func TestConcurrentInstancesGetDistinctIDs(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	const n = 8
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := range n {
		s := e.instance(fmt.Sprintf("lead-%d", i))
		wg.Go(func() {
			ag, err := s.Spawn(e.ctx, SpawnRequest{Task: "go", Harness: "fake"})
			if errs[i] = err; err == nil {
				ids[i] = ag.ID
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(ids)
	if len(slices.Compact(slices.Clone(ids))) != n {
		t.Errorf("ids %v", ids)
	}
	// An id chosen explicitly is not changed behind the Lead's back.
	_, err := e.instance("x").Spawn(e.ctx, SpawnRequest{ID: ids[0], Task: "go", Harness: "fake"})
	mustErr(t, err, "already has an agent "+ids[0])
}

// TestOpenPrunesOldCursors: Open removes cursor files of Leads long gone,
// never its own.
func TestOpenPrunesOldCursors(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	s := e.instance("me")
	dir := filepath.Dir(s.cursorFile())
	old := time.Now().Add(-31 * 24 * time.Hour)
	for _, name := range []string{filepath.Base(s.cursorFile()), "gone~lead.json"} {
		writeFile(t, filepath.Join(dir, name), "{}")
		os.Chtimes(filepath.Join(dir, name), old, old)
	}
	e.instance("me")
	if _, err := os.Stat(s.cursorFile()); err != nil {
		t.Errorf("the current cursor file went: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "gone~lead.json")); err == nil {
		t.Error("a 31-day-old cursor file stayed")
	}
}

// TestNoTokenOnThisMachine: against a server on this machine a session needs
// no token file; for another machine the error says where the token is.
func TestNoTokenOnThisMachine(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	writeFile(t, config.MachineFile(e.getenv), fmt.Sprintf("[client]\nserver = %q\n", e.url))
	s, err := Open(e.ctx, Options{Dir: e.repo, Getenv: e.getenv})
	if err != nil {
		t.Fatalf("open without a token file: %v", err)
	}
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "x", Harness: "fake"}); err != nil {
		t.Fatalf("spawn without a token: %v", err)
	}

	writeFile(t, config.MachineFile(e.getenv), "[client]\nserver = \"http://192.0.2.1:8742\"\n")
	cfg, err := config.Load(config.Options{Env: e.getenv})
	if err != nil {
		t.Fatal(err)
	}
	_, err = readToken(cfg, e.getenv)
	mustErr(t, err, cfg.TokenFile(), "state directory", "`token`", "[client] token_file", config.MachineFile(e.getenv))
}

// TestNeverStartedIsReportedOnce: an agent that settles without ever having
// had an attempt (here cancelled while blocked on its input) is reported by
// one wait, and not again after a spawn rewrites the cursor file.
func TestNeverStartedIsReportedOnce(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	s := e.instance("claude-1")
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "x", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "y", Harness: "fake", From: []string{"a1"}}); err != nil {
		t.Fatal(err)
	}
	// Cancelling a1 cascades to a2, which never got an attempt.
	if _, err := s.Cancel(e.ctx, CancelRequest{ID: "a1"}); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for i := range 4 {
		if i == 2 {
			if _, err := e.instance("claude-1").Spawn(e.ctx, SpawnRequest{Task: "z", Harness: "fake"}); err != nil {
				t.Fatal(err)
			}
		}
		res, err := e.instance("claude-1").Wait(e.ctx, WaitRequest{TimeoutSeconds: 1})
		if err != nil {
			t.Fatal(err)
		}
		for _, ag := range res.Settled {
			if ag.ID != "a2" || ag.State != "cancelled" || ag.Attempts != 0 {
				t.Errorf("wait %d reported %+v", i, ag)
			}
			seen++
		}
	}
	if seen != 1 {
		t.Errorf("a2 was reported %d times; want once", seen)
	}
}

// TestOutsideACheckout: a Lead command about the checkout's session, made
// outside any checkout, says so in the syntax of its surface instead of
// naming an internal session.
func TestOutsideACheckout(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	for _, h := range []Hints{HintsCLI, HintsMCP} {
		s, err := Open(e.ctx, Options{Dir: t.TempDir(), API: e.api, Getenv: e.getenv, Hints: h})
		if err != nil {
			t.Fatal(err)
		}
		want := "pass --dir"
		if h == HintsMCP {
			want = "swarm mcp --dir DIR"
		}
		_, err = s.Agents(e.ctx)
		mustErr(t, err, "not inside a git repository", want)
		_, err = s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 1})
		mustErr(t, err, "not inside a git repository", want)
		_, err = s.Inspect(e.ctx, InspectRequest{ID: "a1"})
		mustErr(t, err, "not inside a git repository", want)
		if err := s.NeedCheckout(); err == nil || strings.Contains(err.Error(), "dir-") {
			t.Errorf("NeedCheckout: %v", err)
		}
	}
	// A named session needs no checkout.
	s, err := Open(e.ctx, Options{Dir: t.TempDir(), Session: "named", API: e.api, Getenv: e.getenv})
	if err != nil {
		t.Fatal(err)
	}
	if agents, err := s.Agents(e.ctx); err != nil || len(agents) != 0 {
		t.Errorf("a named session outside a checkout: %v %v", agents, err)
	}
}
