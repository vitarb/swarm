package ui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/server/httpapi"
)

const testToken = "ui-test-token"

// TestMain keeps git and swarm away from the user's own configuration.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "ui-test-home-")
	if err != nil {
		panic(err)
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "SWARM_") || strings.HasPrefix(k, "XDG_") ||
			k == "CLAUDE_SESSION_ID" || k == "CODEX_THREAD_ID" {
			os.Unsetenv(k)
		}
	}
	for k, v := range map[string]string{
		"HOME": home, "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com",
		"SWARM_NO_AUTOSTART": "1",
	} {
		os.Setenv(k, v)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// env is a real server with the dashboard attached and no node: agents stay
// pending, which is all the routes need.
type env struct {
	t    *testing.T
	ctx  context.Context
	url  string
	api  *api.Client
	lead *client.Session
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := t.Context()
	objects, err := repo.Open(ctx, filepath.Join(t.TempDir(), "objects.git"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := httpapi.Open(ctx, httpapi.Options{Dir: t.TempDir(), Objects: objects, Token: testToken, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); srv.Close() })
	c, err := api.New(ts.URL, testToken, api.WithTimeout(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	srv.SetUI(Handler(c, Options{Version: "test"}))

	checkout := t.TempDir()
	git(t, checkout, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(checkout, "main.go"), []byte("package main\n"), 0o644)
	os.WriteFile(filepath.Join(checkout, "swarm.toml"), []byte("[workspace]\ndeps = \"none\"\n"), 0o644)
	git(t, checkout, "add", "-A")
	git(t, checkout, "commit", "-q", "-m", "init")
	home := t.TempDir()
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return home
		case "XDG_CACHE_HOME":
			return filepath.Join(home, ".cache")
		case "XDG_STATE_HOME":
			return filepath.Join(home, ".state")
		case "XDG_CONFIG_HOME":
			return filepath.Join(home, ".config")
		}
		return ""
	}
	s, err := client.Open(ctx, client.Options{Dir: checkout, Session: "s1", API: c, Getenv: getenv})
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, ctx: ctx, url: ts.URL, api: c, lead: s}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (e *env) spawn(task string) *client.Agent {
	e.t.Helper()
	a, err := e.lead.Spawn(e.ctx, client.SpawnRequest{Task: task, Harness: "fake"})
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

// get fetches path from the server the way a local browser does.
func (e *env) get(path string, hdr ...string) (*http.Response, []byte) {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(e.ctx, "GET", e.url+path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, body
}

func decode[T any](t *testing.T, body []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return v
}

func TestRoutes(t *testing.T) {
	e := newEnv(t)

	resp, body := e.get("/ui/runs")
	if resp.StatusCode != 200 || len(decode[[]Card](t, body)) != 0 {
		t.Fatalf("empty rail: %d %s", resp.StatusCode, body)
	}

	a1 := e.spawn("first task\nwith details")
	_, body = e.get("/ui/runs")
	cards := decode[[]Card](t, body)
	if len(cards) != 1 || cards[0].ID != a1.Run || cards[0].Title != "first task" || !cards[0].Active ||
		cards[0].Agents["pending"] != 1 || cards[0].AgentCount != 1 || cards[0].Activity != "queued" ||
		cards[0].Executing != 0 || cards[0].Updated.IsZero() || cards[0].TokenReported || cards[0].Session != "s1" {
		t.Fatalf("rail %+v", cards)
	}

	_, body = e.get("/ui/runs/" + a1.Run)
	p := decode[Page](t, body)
	if p.Run.ID != a1.Run || len(p.Agents) != 1 || p.Agents[0].ID != a1.ID || p.DefaultAgent != a1.ID ||
		p.Agents[0].Why == "" || p.Version == 0 {
		t.Fatalf("page %+v", p)
	}

	// A long-poll returns when the run changes.
	type result struct {
		p    Page
		took time.Duration
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		_, body := e.get("/ui/runs/" + a1.Run + "?after=" + strconv.FormatUint(p.Version, 10) + "&wait=20")
		var q Page
		json.Unmarshal(body, &q)
		done <- result{q, time.Since(start)}
	}()
	time.Sleep(200 * time.Millisecond)
	e.spawn("second task")
	select {
	case r := <-done:
		if r.p.Version <= p.Version || len(r.p.Agents) != 2 {
			t.Errorf("long-poll answered version %d with %d agents", r.p.Version, len(r.p.Agents))
		}
		_, body = e.get("/ui/runs")
		next := decode[[]Card](t, body)
		if len(next) != 1 || next[0].AgentCount != len(r.p.Agents) || next[0].Updated.Before(cards[0].Updated) ||
			next[0].Title != r.p.Run.Title || next[0].Tokens != r.p.Run.Totals.Tokens || next[0].Attention != len(r.p.Attention) {
			t.Fatalf("updated rail disagrees with open run: %+v", next)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("long-poll did not return after a change")
	}

	for path, status := range map[string]int{
		"/ui/runs/Bad%20Id":               400,
		"/ui/runs/r-000000-000000-none":   404,
		"/ui/runs/" + a1.Run + "?after=x": 400,
		"/ui/nothing":                     404,
	} {
		if resp, body := e.get(path); resp.StatusCode != status {
			t.Errorf("%s: %d %s, want %d", path, resp.StatusCode, body, status)
		}
	}
	// The server's access rule stands in front of the dashboard.
	if resp, _ := e.get("/ui/runs", "Origin", "http://evil.example"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site rail: %d", resp.StatusCode)
	}
}

func TestRailRefreshesOnFaultWithoutEvent(t *testing.T) {
	// Waiting wins over a newer queue but never over executing work.
	// Heartbeats and generated labels change independently of seq.
	working := api.RunSummary{ID: "working", Status: model.StatusOpen, Seq: 12, Created: t0, Updated: tNow,
		Tasks: map[model.TaskState]int{model.StateRunning: 2, model.StateDone: 3}, Agents: 2, AgentStates: map[model.TaskState]int{model.StateRunning: 1, model.StateDone: 1}, ActiveChecks: 1, TokenReported: true, Tokens: 12}
	waiting := working
	waiting.ID, waiting.Created, waiting.Waiting, waiting.ActiveChecks = "waiting", t0.Add(time.Minute), 2, 0
	waiting.AgentStates = map[model.TaskState]int{model.StateRunning: 2}
	waiting.Attention, waiting.AttentionKind = 1, AttnQuestion
	var current atomic.Pointer[api.RunSummary]
	var requests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc(api.RouteRuns.Pattern(), func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		reply(w, []api.RunSummary{*current.Load(), working})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected per-run read %s", r.URL.Path)
		w.WriteHeader(404)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, err := api.New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(c, Options{})
	check := func(want api.RunSummary, kind string) {
		t.Helper()
		current.Store(&want)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/ui/runs", nil))
		cards := decode[[]Card](t, w.Body.Bytes())
		if len(cards) != 2 || cards[0].ID != "working" || cards[0].Executing != 1 || cards[0].AgentCount != 2 ||
			cards[1].AttentionKind != kind || cards[1].Tokens != want.Tokens || cards[1].Attention != want.Attention ||
			cards[1].Activity != "waiting" || cards[1].Executing != 0 || !cards[1].Updated.Equal(tNow) ||
			cards[1].TokenPartial != want.TokenPartial || (cards[1].Generated != nil) != (want.Title != nil) {
			t.Errorf("want %s, got %+v", kind, cards)
		}
	}
	check(waiting, AttnQuestion)
	faulted := waiting
	faulted.Fault, faulted.Attention, faulted.AttentionKind = "reconciler stopped", 2, AttnFault
	faulted.Tokens, faulted.TokenPartial = 101, true
	faulted.Title = &api.RunTitle{Text: "Review report"}
	check(faulted, AttnFault)
	waiting.Tokens = 200
	check(waiting, AttnQuestion)
	if requests.Load() != 3 {
		t.Fatal("expected one read per rail update")
	}
}

func TestPageSelfContained(t *testing.T) {
	e := newEnv(t)
	resp, body := e.get("/")
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "connect-src 'self'", "script-src 'sha256-", "style-src 'sha256-", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	page := string(body)
	// Every inline block must be the one the policy names, or the browser
	// refuses it.
	for _, tag := range []string{"script", "style"} {
		m := regexp.MustCompile(`(?s)<`+tag+`>(.*?)</`+tag+`>`).FindAllStringSubmatch(page, -1)
		if len(m) != 1 {
			t.Fatalf("%d inline <%s> blocks, want 1", len(m), tag)
		}
		if !strings.Contains(csp, hash(m[0][1])) {
			t.Errorf("the inline <%s> does not match its hash in the CSP", tag)
		}
	}
	// Nothing is loaded from anywhere else. (SVG's namespace URI is a name,
	// not a fetch.)
	bad := regexp.MustCompile(`(?i)(src|href|action)\s*=\s*["']?\s*(https?:)?//|url\(\s*["']?\s*(https?:)?//|@import|fetch\(\s*["'` + "`" + `]https?:`)
	if loc := bad.FindStringIndex(page); loc != nil {
		t.Errorf("external reference: %q", page[max(0, loc[0]-40):min(len(page), loc[1]+40)])
	}
	if strings.Contains(page, "{{version}}") || strings.Contains(page, markCSS) || strings.Contains(page, markJS) {
		t.Error("a template marker was left in the page")
	}
	for _, h := range []string{"X-Content-Type-Options", "Referrer-Policy"} {
		if resp.Header.Get(h) == "" {
			t.Errorf("no %s header", h)
		}
	}
}

// TestScriptParses runs node's syntax check on the embedded script.
func TestScriptParses(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	js := []byte(script())
	f := filepath.Join(t.TempDir(), "app.js")
	if err := os.WriteFile(f, js, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, "--check", f).CombinedOutput(); err != nil {
		t.Fatalf("node --check: %v\n%s", err, out)
	}
}
