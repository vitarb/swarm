package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/config"
)

// TestMCPSmoke runs `swarm mcp` through the command table against a real
// `swarm server`, both in temporary directories: handshake, tools/list and
// one call that reaches the server.
func TestMCPSmoke(t *testing.T) {
	home := t.TempDir()
	vars := map[string]string{
		"HOME":               home,
		"XDG_STATE_HOME":     filepath.Join(home, "state"),
		"XDG_CONFIG_HOME":    filepath.Join(home, "config"),
		"XDG_CACHE_HOME":     filepath.Join(home, "cache"),
		"SWARM_CONFIG":       filepath.Join(home, "machine.toml"),
		"SWARM_NO_AUTOSTART": "1",
		"SWARM_AGENT_SOCKET": "off",
	}
	for k, v := range vars {
		t.Setenv(k, v) // git reads the process environment
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	env := func(k string) string { return vars[k] }

	// The server, on a free port.
	pr, pw := io.Pipe()
	serverExit := make(chan int, 1)
	go func() {
		serverExit <- run([]string{"server", "--listen", "127.0.0.1:0", "--no-node"}, io.Discard, pw, env, home)
		pw.Close()
	}()
	lines := bufio.NewScanner(pr)
	var url []string
	for url == nil && lines.Scan() {
		url = regexp.MustCompile(`url=(http://\S+)`).FindStringSubmatch(lines.Text())
	}
	go io.Copy(io.Discard, pr)
	if url == nil {
		t.Fatal("the server did not say where it listens")
	}
	defer func() {
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
		<-serverExit
	}()
	if err := os.WriteFile(vars["SWARM_CONFIG"], fmt.Appendf(nil, "[client]\nserver = %q\n", url[1]), 0o600); err != nil {
		t.Fatal(err)
	}

	// swarm mcp, scripted over pipes.
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	mcpStdin = inR
	defer func() { mcpStdin = os.Stdin }()
	var stderr strings.Builder
	exit := make(chan int, 1)
	go func() {
		exit <- run([]string{"mcp", "--dir", home, "--session", "smoke"}, outW, &stderr, env, home)
		outW.Close()
	}()
	out := bufio.NewScanner(outR)
	out.Buffer(nil, 1<<20)
	ask := func(id int, method string, params any) map[string]json.RawMessage {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write: %v (stderr: %s)", err, stderr.String())
		}
		if !out.Scan() {
			t.Fatalf("no answer to %s (stderr: %s)", method, stderr.String())
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(out.Bytes(), &m); err != nil || m["error"] != nil {
			t.Fatalf("%s: %s %v", method, out.Text(), err)
		}
		return m
	}

	m := ask(1, "initialize", map[string]any{"protocolVersion": "2025-11-25"})
	if !strings.Contains(string(m["result"]), `"name":"swarm"`) {
		t.Errorf("initialize: %s", m["result"])
	}
	m = ask(2, "tools/list", nil)
	for _, name := range []string{
		"swarm_status", "spawn_agent", "spawn_agents", "wait_agents", "message_agent", "inspect_agent",
		"update_agent", "retry_agent", "accept_agent", "cancel_agent", "apply_patch", "close_run",
	} {
		if !strings.Contains(string(m["result"]), `"name":"`+name+`"`) {
			t.Errorf("tools/list lacks %s", name)
		}
	}
	m = ask(3, "tools/call", map[string]any{"name": "inspect_agent", "arguments": map[string]any{"id": "nope"}})
	var r struct {
		Content []struct{ Text string }
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(m["result"], &r); err != nil || !r.IsError || len(r.Content) != 1 {
		t.Errorf("inspecting an unknown agent: %s", m["result"])
	}
	t.Logf("inspect_agent nope: %s", r.Content[0].Text)

	// F1: MCP server started in a non-git dir accepts per-call dir pointing to a git checkout.
	repo := filepath.Join(home, "subrepo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, gargs := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@test"},
		{"config", "user.name", "t"},
		{"add", "f.txt"},
		{"commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", gargs...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", gargs, err, out)
		}
	}
	m = ask(4, "tools/call", map[string]any{
		"name":      "wait_agents",
		"arguments": map[string]any{"dir": repo, "session": "other", "timeout_seconds": 1},
	})
	var wr struct {
		Content []struct{ Text string }
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(m["result"], &wr); err != nil || wr.IsError || len(wr.Content) != 1 ||
		!strings.Contains(wr.Content[0].Text, "nothing to wait for") {
		t.Errorf("wait_agents with explicit dir: %s", m["result"])
	}

	inW.Close()
	if code := <-exit; code != exitOK {
		t.Errorf("swarm mcp exit %d (stderr: %s)", code, stderr.String())
	}
}

// TestMCPStartsWithoutServer: a harness starts every registered MCP server
// with every session, wherever it is. With no server to reach and none to
// start, `swarm mcp` must still come up and list its tools; only a tool call
// reports the trouble, as a tool error.
func TestMCPStartsWithoutServer(t *testing.T) {
	home := t.TempDir()
	vars := map[string]string{
		"HOME":               home,
		"XDG_STATE_HOME":     filepath.Join(home, "state"),
		"XDG_CONFIG_HOME":    filepath.Join(home, "config"),
		"XDG_CACHE_HOME":     filepath.Join(home, "cache"),
		"SWARM_CONFIG":       filepath.Join(home, "machine.toml"),
		"SWARM_NO_AUTOSTART": "1",
		"SWARM_AGENT_SOCKET": "off",
	}
	env := func(k string) string { return vars[k] }
	// A port nothing listens on: bind one, note it, release it.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	if err := os.WriteFile(vars["SWARM_CONFIG"], fmt.Appendf(nil, "[client]\nserver = %q\n", "http://"+addr), 0o600); err != nil {
		t.Fatal(err)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	mcpStdin = inR
	defer func() { mcpStdin = os.Stdin }()
	var stderr strings.Builder
	exit := make(chan int, 1)
	go func() {
		exit <- run([]string{"mcp", "--dir", home, "--lead-harness", "opencode"}, outW, &stderr, env, home)
		outW.Close()
	}()
	out := bufio.NewScanner(outR)
	out.Buffer(nil, 1<<20)
	ask := func(id int, method string, params any) map[string]json.RawMessage {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write: %v (stderr: %s)", err, stderr.String())
		}
		if !out.Scan() {
			t.Fatalf("no answer to %s (stderr: %s)", method, stderr.String())
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(out.Bytes(), &m); err != nil || m["error"] != nil {
			t.Fatalf("%s: %s %v", method, out.Text(), err)
		}
		return m
	}
	ask(1, "initialize", map[string]any{"protocolVersion": "2025-11-25"})
	if m := ask(2, "tools/list", nil); !strings.Contains(string(m["result"]), `"name":"spawn_agent"`) {
		t.Errorf("tools/list: %s", m["result"])
	}
	m := ask(3, "tools/call", map[string]any{"name": "spawn_agent", "arguments": map[string]any{"task": "x"}})
	var r struct {
		Content []struct{ Text string }
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(m["result"], &r); err != nil || !r.IsError || len(r.Content) != 1 ||
		!strings.Contains(r.Content[0].Text, "does not answer") {
		t.Errorf("a call with no server: %s", m["result"])
	}
	inW.Close()
	if code := <-exit; code != exitOK {
		t.Errorf("swarm mcp exit %d (stderr: %s)", code, stderr.String())
	}
}

func TestMCPUnknownLeadHarness(t *testing.T) {
	var stderr strings.Builder
	code := run([]string{"mcp", "--lead-harness", "unknown"}, io.Discard, &stderr, func(string) string { return "" }, t.TempDir())
	if code != exitUsage || !strings.Contains(stderr.String(), `unknown lead harness "unknown"`) {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

// TestMCPRefreshesRotatedToken verifies that a long-running lazyLead session
// automatically drops its cached client and re-reads the token file after
// local token rotation instead of remaining stuck on 401 Unauthorized.
func TestMCPRefreshesRotatedToken(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, "state")
	tokPath := filepath.Join(state, config.AppName, "token")
	if err := os.MkdirAll(filepath.Dir(tokPath), 0o700); err != nil {
		t.Fatal(err)
	}
	var currentTok atomic.Value
	currentTok.Store("tok-v1")
	if err := os.WriteFile(tokPath, []byte("tok-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == api.RouteHealth.Path {
			json.NewEncoder(w).Encode(api.Health{OK: true, Protocol: api.ProtocolVersion, Version: version})
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+currentTok.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(api.Error{Code: api.CodeUnauthorized, Message: "invalid token"})
			return
		}
		switch r.URL.Path {
		case api.RouteRuns.Path, api.RouteNodes.Path:
			w.Write([]byte("[]"))
		default:
			w.Write([]byte("{}"))
		}
	}))
	defer hs.Close()

	cfgPath := filepath.Join(home, "machine.toml")
	if err := os.WriteFile(cfgPath, fmt.Appendf(nil, "[client]\nserver = %q\n", hs.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"HOME":               home,
		"XDG_STATE_HOME":     state,
		"XDG_CONFIG_HOME":    filepath.Join(home, "config"),
		"XDG_CACHE_HOME":     filepath.Join(home, "cache"),
		"SWARM_CONFIG":       cfgPath,
		"SWARM_NO_AUTOSTART": "1",
		"SWARM_AGENT_SOCKET": "off",
	}
	lead := &lazyLead{opts: client.Options{
		Dir: home, Session: "rot", Getenv: func(k string) string { return vars[k] },
		Version: version, Stderr: io.Discard, Hints: client.HintsMCP,
	}}
	defer lead.close()

	ctx := context.Background()
	if _, err := lead.Status(ctx, client.StatusRequest{}); err != nil {
		t.Fatalf("initial Status with tok-v1: %v", err)
	}
	// Rotate server token and update token file on disk.
	currentTok.Store("tok-v2")
	if err := os.WriteFile(tokPath, []byte("tok-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := lead.Status(ctx, client.StatusRequest{}); err != nil {
		t.Fatalf("Status after token rotation failed instead of refreshing: %v", err)
	}
}

// TestMCPEphemeralExitCleansMemberAndAllowsCloseRun verifies P0 #2:
// when `swarm mcp` runs without a harness instance env var (generating an
// ephemeral `mcp-<hex>` identity), exiting the MCP process cleanly leaves all
// open runs it joined and deletes its ephemeral cursor file, so a subsequent
// MCP session can immediately call close_run without hitting 409 Conflict.
func TestMCPEphemeralExitCleansMemberAndAllowsCloseRun(t *testing.T) {
	home := t.TempDir()
	stateRoot := filepath.Join(home, "state")
	vars := map[string]string{
		"HOME":               home,
		"XDG_STATE_HOME":     stateRoot,
		"XDG_CONFIG_HOME":    filepath.Join(home, "config"),
		"XDG_CACHE_HOME":     filepath.Join(home, "cache"),
		"SWARM_CONFIG":       filepath.Join(home, "machine.toml"),
		"SWARM_NO_AUTOSTART": "1",
		"SWARM_AGENT_SOCKET": "off",
	}
	for k, v := range vars {
		t.Setenv(k, v)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	env := func(k string) string { return vars[k] }

	// Start a real in-process server on a loopback port.
	pr, pw := io.Pipe()
	serverExit := make(chan int, 1)
	go func() {
		serverExit <- run([]string{"server", "--listen", "127.0.0.1:0", "--no-node"}, io.Discard, pw, env, home)
		pw.Close()
	}()
	lines := bufio.NewScanner(pr)
	var url []string
	for url == nil && lines.Scan() {
		url = regexp.MustCompile(`url=(http://\S+)`).FindStringSubmatch(lines.Text())
	}
	go io.Copy(io.Discard, pr)
	if url == nil {
		t.Fatal("server did not report listen URL")
	}
	defer func() {
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
		<-serverExit
	}()
	if err := os.WriteFile(vars["SWARM_CONFIG"], fmt.Appendf(nil, "[client]\nserver = %q\n", url[1]), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create a minimal git repo for the shared run.
	repoDir := filepath.Join(home, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, gargs := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", gargs...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", gargs, err, out)
		}
	}

	// Helper to run one ephemeral MCP session (no instance env vars) over pipes.
	runMCPSession := func(fn func(ask func(id int, method string, params any) map[string]json.RawMessage)) {
		t.Helper()
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		mcpStdin = inR
		defer func() { mcpStdin = os.Stdin }()
		var stderr strings.Builder
		exit := make(chan int, 1)
		go func() {
			exit <- run([]string{"mcp", "--dir", repoDir}, outW, &stderr, env, repoDir)
			outW.Close()
		}()
		out := bufio.NewScanner(outR)
		out.Buffer(nil, 1<<20)
		ask := func(id int, method string, params any) map[string]json.RawMessage {
			t.Helper()
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
			if _, err := inW.Write(append(b, '\n')); err != nil {
				t.Fatalf("write: %v (stderr: %s)", err, stderr.String())
			}
			if !out.Scan() {
				t.Fatalf("no answer to %s (stderr: %s)", method, stderr.String())
			}
			var m map[string]json.RawMessage
			if err := json.Unmarshal(out.Bytes(), &m); err != nil || m["error"] != nil {
				t.Fatalf("%s: %s %v", method, out.Text(), err)
			}
			return m
		}
		ask(1, "initialize", map[string]any{"protocolVersion": "2025-11-25"})
		fn(ask)
		inW.Close()
		if code := <-exit; code != exitOK {
			t.Fatalf("swarm mcp exit %d (stderr: %s)", code, stderr.String())
		}
	}

	// Session 1 (ephemeral mcp-<hex>): start a held task, cancel it so the run is
	// settled, then disconnect cleanly without calling join_run(leave: true).
	var runID string
	runMCPSession(func(ask func(int, string, any) map[string]json.RawMessage) {
		m := ask(2, "tools/call", map[string]any{
			"name": "spawn_agent",
			"arguments": map[string]any{
				"id": "a1", "task": "noop", "hold": true, "harness": "pi",
			},
		})
		var res struct {
			Content []struct{ Text string }
			IsError bool `json:"isError"`
		}
		if err := json.Unmarshal(m["result"], &res); err != nil || res.IsError {
			t.Fatalf("spawn_agent failed: %s", m["result"])
		}
		var ag struct {
			Run string `json:"run"`
		}
		if err := json.Unmarshal([]byte(res.Content[0].Text), &ag); err != nil || ag.Run == "" {
			t.Fatalf("spawn_agent run id missing: %s", res.Content[0].Text)
		}
		runID = ag.Run

		m = ask(3, "tools/call", map[string]any{
			"name":      "cancel_agent",
			"arguments": map[string]any{"id": "a1"},
		})
		if err := json.Unmarshal(m["result"], &res); err != nil || res.IsError {
			t.Fatalf("cancel_agent failed: %s", m["result"])
		}
	})

	// After Session 1 exits, no ephemeral ~mcp-*.json cursor file should remain!
	cursorDir := filepath.Join(stateRoot, config.AppName, "sessions")
	if entries, err := os.ReadDir(cursorDir); err == nil {
		for _, e := range entries {
			if strings.Contains(e.Name(), "~mcp-") {
				t.Fatalf("ephemeral cursor file leaked after MCP exit: %s", e.Name())
			}
		}
	}

	// Session 2 (new ephemeral MCP process): must be able to close_run cleanly
	// without hitting 409 Conflict from Session 1's dead mcp-<hex> member!
	runMCPSession(func(ask func(int, string, any) map[string]json.RawMessage) {
		m := ask(2, "tools/call", map[string]any{
			"name":      "close_run",
			"arguments": map[string]any{"run": runID, "reason": "done"},
		})
		var res struct {
			Content []struct{ Text string }
			IsError bool `json:"isError"`
		}
		if err := json.Unmarshal(m["result"], &res); err != nil || res.IsError {
			t.Fatalf("close_run after prior ephemeral MCP exit failed (ghost member leak!): %s", m["result"])
		}
	})
}

func TestMCPLazyLeadRefreshesAfterGitInit(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "turbogoat")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"HOME":               home,
		"XDG_STATE_HOME":     filepath.Join(home, "state"),
		"XDG_CONFIG_HOME":    filepath.Join(home, "config"),
		"XDG_CACHE_HOME":     filepath.Join(home, "cache"),
		"SWARM_CONFIG":       filepath.Join(home, "machine.toml"),
		"SWARM_NO_AUTOSTART": "1",
		"SWARM_AGENT_SOCKET": "off",
	}
	for k, v := range vars {
		t.Setenv(k, v)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	env := func(k string) string { return vars[k] }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case api.RouteHealth.Path:
			_ = json.NewEncoder(w).Encode(api.Health{OK: true, Protocol: api.ProtocolVersion, Version: version})
		case api.RouteRuns.Path:
			_ = json.NewEncoder(w).Encode([]api.RunSummary{})
		case api.RouteNodes.Path:
			_ = json.NewEncoder(w).Encode([]api.NodeView{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	if err := os.WriteFile(vars["SWARM_CONFIG"], fmt.Appendf(nil, "[client]\nserver = %q\n", srv.URL), 0o600); err != nil {
		t.Fatal(err)
	}

	lead := &lazyLead{
		opts: client.Options{
			Dir:    home,
			Getenv: env,
			Stderr: io.Discard,
			Hints:  client.HintsMCP,
		},
	}
	defer lead.close()

	ctx := context.Background()
	// 1. Open before git init (e.g. initial swarm_status on a brand-new folder).
	s1, err := lead.open(ctx, project, "")
	if err != nil {
		t.Fatalf("open before git init: %v", err)
	}
	if s1.RepoRoot() != "" {
		t.Fatalf("RepoRoot before git init = %q, want empty", s1.RepoRoot())
	}

	// 2. Initialize git repository in that exact directory.
	for _, gargs := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@test"},
		{"config", "user.name", "t"},
	} {
		cmd := exec.Command("git", gargs...)
		cmd.Dir = project
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", gargs, err, out)
		}
	}

	// 3. Subsequent MCP call with the same dir must evict the stale non-repo session.
	s2, err := lead.open(ctx, project, "")
	if err != nil {
		t.Fatalf("open after git init: %v", err)
	}
	if s2 == s1 {
		t.Fatalf("lazyLead returned stale cached non-repo session after git init")
	}
	if s2.RepoRoot() != project {
		t.Fatalf("RepoRoot after git init = %q, want %q", s2.RepoRoot(), project)
	}
}
