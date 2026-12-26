package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func claudeLogin(t *testing.T, e *testEnv, dir string, expires time.Time, extra map[string]any) {
	t.Helper()
	oauth := map[string]any{
		"accessToken":      "fake-access-1",
		"refreshToken":     "fake-refresh-1",
		"subscriptionType": "max",
		"rateLimitTier":    "fake-tier",
		"expiresAt":        expires.UnixMilli(),
		"scopes":           []any{"user:inference", 7},
		"someFutureField":  "kept out of the copy",
	}
	for k, v := range extra {
		if v == nil {
			delete(oauth, k)
		} else {
			oauth[k] = v
		}
	}
	writeJSON(t, filepath.Join(dir, ".credentials.json"), map[string]any{"claudeAiOauth": oauth, "mcpOAuth": map[string]any{"x": "fake"}})
}

func TestClaudeDiscovery(t *testing.T) {
	t.Run("native", func(t *testing.T) {
		e := newTestEnv(t)
		exe := filepath.Join(e.home, ".local", "share", "claude", "versions", "2.1.5")
		elf(t, exe)
		symlink(t, exe, filepath.Join(e.bin, "claude"))
		got, binds, argv0, err := claudeBinary(e.getenv, "")
		if err != nil {
			t.Fatal(err)
		}
		if got != exe || argv0 != "/opt/claude" || len(binds) != 1 || binds[0] != (Bind{Source: exe, Target: "/opt/claude"}) {
			t.Errorf("got %q %v %q", got, binds, argv0)
		}
		if v := claudeVersion(got); v != "2.1.5" {
			t.Errorf("version = %q", v)
		}
	})
	t.Run("npm", func(t *testing.T) {
		e := newTestEnv(t)
		pkg := filepath.Join(e.home, ".npm-global", "lib", "node_modules", "@anthropic-ai", "claude-code")
		writeFile(t, filepath.Join(pkg, "cli.js"), "#!/usr/bin/env node\n", 0o755)
		writeFile(t, filepath.Join(pkg, "package.json"), `{"version":"1.2.3"}`, 0o644)
		symlink(t, filepath.Join(pkg, "cli.js"), filepath.Join(e.bin, "claude"))
		got, binds, argv0, err := claudeBinary(e.getenv, "")
		if err != nil {
			t.Fatal(err)
		}
		if argv0 != "/opt/claude-pkg/cli.js" || binds[0] != (Bind{Source: pkg, Target: "/opt/claude-pkg"}) {
			t.Errorf("got %v %q", binds, argv0)
		}
		if v := claudeVersion(got); v != "1.2.3" {
			t.Errorf("version = %q", v)
		}
	})
	t.Run("unknown script", func(t *testing.T) {
		e := newTestEnv(t)
		writeFile(t, filepath.Join(e.bin, "claude"), "#!/bin/sh\n", 0o755)
		_, _, _, err := claudeBinary(e.getenv, "")
		mustErr(t, err, "not a native binary")
	})
	t.Run("missing", func(t *testing.T) {
		e := newTestEnv(t)
		_, _, _, err := claudeBinary(e.getenv, "")
		mustErr(t, err, "install the official claude CLI")
	})
}

// claudeEnv is a fake host with a native claude binary and a login.
func claudeEnv(t *testing.T, expires time.Time, extra map[string]any) (*testEnv, string) {
	e := newTestEnv(t)
	elf(t, filepath.Join(e.bin, "claude"))
	cfg := filepath.Join(e.home, "claude-config")
	e.vars["CLAUDE_CONFIG_DIR"] = cfg
	claudeLogin(t, e, cfg, expires, extra)
	return e, cfg
}

func TestClaudePrepare(t *testing.T) {
	e, _ := claudeEnv(t, time.Now().Add(3*time.Hour), nil)
	r := e.request("opus", "high", time.Hour)
	plan, err := claude{}.Prepare(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	argv := plan.Argv
	if argv[0] != "/opt/claude" || after(argv, "--model") != "opus" || after(argv, "--effort") != "high" {
		t.Errorf("argv = %q", argv)
	}
	for _, f := range []string{"--print", "--verbose", "--no-session-persistence", "--strict-mcp-config", "--disable-slash-commands", "--no-chrome"} {
		if !has(argv, f) {
			t.Errorf("argv lacks %s", f)
		}
	}
	if after(argv, "--output-format") != "stream-json" || after(argv, "--input-format") != "text" ||
		after(argv, "--permission-mode") != "dontAsk" || after(argv, "--permission-prompts") != "none" {
		t.Errorf("argv = %q", argv)
	}
	if after(argv, "--tools") != "Bash,Read,Edit,Write,Glob,Grep" || after(argv, "--allowedTools") != after(argv, "--tools") {
		t.Errorf("tools = %q", after(argv, "--tools"))
	}
	if !strings.Contains(strings.Join(argv, " "), "--add-dir /publish --add-dir /inputs --add-dir /inbox") {
		t.Errorf("argv lacks the extra directories: %q", argv)
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(after(argv, "--settings")), &settings); err != nil || settings["disableClaudeAiConnectors"] != true {
		t.Errorf("settings = %v (%v)", settings, err)
	}
	if plan.Env["CLAUDE_CONFIG_DIR"] != "/worker/.claude" || plan.Env["DISABLE_AUTOUPDATER"] != "1" ||
		plan.Env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] != "1" || plan.Env["SHELL"] == "" {
		t.Errorf("env = %v", plan.Env)
	}
	if plan.Stdin != r.Prompt || plan.Timeout != time.Hour || len(plan.Warnings) != 0 {
		t.Errorf("stdin %q timeout %s warnings %v", plan.Stdin, plan.Timeout, plan.Warnings)
	}
	if len(plan.Secrets) != 1 || plan.Secrets[0] != "fake-access-1" {
		t.Errorf("secrets = %q", plan.Secrets)
	}

	copyPath := filepath.Join(r.Home, ".claude", ".credentials.json")
	assertMode(t, copyPath, 0o600)
	assertMode(t, filepath.Dir(copyPath), 0o700)
	got := readJSON(t, copyPath)
	if len(got) != 1 {
		t.Errorf("copy has more than the OAuth login: %v", got)
	}
	oauth := got["claudeAiOauth"].(map[string]any)
	if v, ok := oauth["refreshToken"]; !ok || v != nil {
		t.Errorf("refreshToken = %v, want null", v)
	}
	if oauth["accessToken"] != "fake-access-1" || oauth["subscriptionType"] != "max" || oauth["rateLimitTier"] != "fake-tier" {
		t.Errorf("copy = %v", oauth)
	}
	if _, ok := oauth["someFutureField"]; ok {
		t.Error("copy kept an unknown field")
	}
	if fmt.Sprint(oauth["scopes"]) != "[user:inference]" {
		t.Errorf("scopes = %v", oauth["scopes"])
	}

	r.Model, r.Effort = "", ""
	bare, err := claude{}.Prepare(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if has(bare.Argv, "--model") || has(bare.Argv, "--effort") {
		t.Errorf("empty model/effort still passed: %q", bare.Argv)
	}
}

func TestClaudeLoginProblems(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T, e *testEnv, cfg string)
		timeout time.Duration
		want    []string
	}{
		{"missing", func(t *testing.T, e *testEnv, cfg string) { os.Remove(filepath.Join(cfg, ".credentials.json")) },
			time.Hour, []string{"sign in with the official claude CLI"}},
		{"malformed", func(t *testing.T, e *testEnv, cfg string) {
			writeFile(t, filepath.Join(cfg, ".credentials.json"), "{oops", 0o600)
		}, time.Hour, []string{"not valid JSON"}},
		{"api key only", func(t *testing.T, e *testEnv, cfg string) {
			claudeLogin(t, e, cfg, time.Now().Add(time.Hour), map[string]any{"subscriptionType": nil})
		}, time.Hour, []string{"claude.ai subscription"}},
		{"expired, no refresh token", func(t *testing.T, e *testEnv, cfg string) {
			claudeLogin(t, e, cfg, time.Now().Add(-time.Minute), map[string]any{"refreshToken": nil})
		}, time.Hour, []string{"Claude Code login expires in 0 s", "run `claude` once"}},
		{"no lifetime", func(t *testing.T, e *testEnv, cfg string) {
			claudeLogin(t, e, cfg, time.Now(), map[string]any{"expiresAt": nil})
		}, time.Hour, []string{"no token lifetime"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, cfg := claudeEnv(t, time.Now().Add(time.Hour), nil)
			c.setup(t, e, cfg)
			_, err := claude{}.Prepare(context.Background(), e.request("opus", "", c.timeout))
			mustErr(t, err, c.want...)
		})
	}
}

func TestClaudeClamp(t *testing.T) {
	e, _ := claudeEnv(t, time.Now().Add(20*time.Minute), nil)
	plan, err := claude{}.Prepare(context.Background(), e.request("opus", "", time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	roughly(t, plan.Timeout, 19*time.Minute)
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "shortened") {
		t.Errorf("warnings = %q", plan.Warnings)
	}
}

func TestClaudeProbe(t *testing.T) {
	e, cfg := claudeEnv(t, time.Now().Add(time.Hour), nil)
	if st := (claude{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); !st.Installed || !st.Ready {
		t.Errorf("status = %+v", st)
	}
	claudeLogin(t, e, cfg, time.Now().Add(-time.Hour), nil)
	if st := (claude{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); !st.Ready || !strings.Contains(st.Detail, "refreshed") {
		t.Errorf("expired with refresh token: %+v", st)
	}
	claudeLogin(t, e, cfg, time.Now().Add(-time.Hour), map[string]any{"refreshToken": nil})
	if st := (claude{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); st.Ready || !strings.Contains(st.Detail, "expired") {
		t.Errorf("expired: %+v", st)
	}
	os.Remove(filepath.Join(cfg, ".credentials.json"))
	if st := (claude{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); !st.Installed || st.Ready || !strings.Contains(st.Detail, "sign in") {
		t.Errorf("missing: %+v", st)
	}
	if st := (claude{}).Probe(context.Background(), ProbeOptions{Getenv: newTestEnv(t).getenv}); st.Installed {
		t.Errorf("not installed: %+v", st)
	}
}

// refreshEnv installs a stub `claude` (an npm-style cli.js so discovery
// accepts a script) that records each run and writes a fresh fake login.
func refreshEnv(t *testing.T, expires time.Time, exit int) (e *testEnv, cfg, runs string) {
	t.Helper()
	e, cfg = claudeEnv(t, expires, nil)
	os.Remove(filepath.Join(e.bin, "claude"))
	tools := map[string]string{}
	for _, name := range []string{"sleep", "date", "mv"} {
		p, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s not available", name)
		}
		tools[name] = p
	}
	runs = filepath.Join(t.TempDir(), "runs")
	pkg := filepath.Join(e.home, "pkg")
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
%s 0.3
exp=$(( ($(%s +%%s) + 7200) * 1000 ))
printf '{"claudeAiOauth":{"accessToken":"fake-access-refreshed","refreshToken":"fake-refresh-2","subscriptionType":"max","expiresAt":%%s}}' "$exp" > "$CLAUDE_CONFIG_DIR/.tmp"
%s "$CLAUDE_CONFIG_DIR/.tmp" "$CLAUDE_CONFIG_DIR/.credentials.json"
exit %d
`, runs, tools["sleep"], tools["date"], tools["mv"], exit)
	writeFile(t, filepath.Join(pkg, "cli.js"), script, 0o755)
	writeFile(t, filepath.Join(pkg, "package.json"), `{"version":"0.0.0-fake"}`, 0o644)
	symlink(t, filepath.Join(pkg, "cli.js"), filepath.Join(e.bin, "claude"))
	return e, cfg, runs
}

func countRuns(t *testing.T, runs string) int {
	b, err := os.ReadFile(runs)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

func TestClaudeRefresh(t *testing.T) {
	t.Run("near expiry refreshes", func(t *testing.T) {
		e, _, runs := refreshEnv(t, time.Now().Add(100*time.Second), 0)
		r := e.request("opus", "", time.Hour)
		plan, err := claude{}.Prepare(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		if n := countRuns(t, runs); n != 1 {
			t.Fatalf("stub ran %d times", n)
		}
		b, _ := os.ReadFile(runs)
		if !strings.Contains(string(b), "--print --model haiku") {
			t.Errorf("refresh argv = %q", b)
		}
		if plan.Secrets[0] != "fake-access-refreshed" || plan.Timeout != time.Hour {
			t.Errorf("plan secrets %q timeout %s", plan.Secrets, plan.Timeout)
		}
		oauth := readJSON(t, filepath.Join(r.Home, ".claude", ".credentials.json"))["claudeAiOauth"].(map[string]any)
		if oauth["accessToken"] != "fake-access-refreshed" || oauth["refreshToken"] != nil {
			t.Errorf("copy = %v", oauth)
		}
		if _, err := os.Stat(filepath.Join(e.vars["XDG_STATE_HOME"], "swarm", "claude-refresh.lock")); err != nil {
			t.Errorf("lock file not at the shared path: %v", err)
		}
	})
	t.Run("fresh token is not refreshed", func(t *testing.T) {
		e, _, runs := refreshEnv(t, time.Now().Add(time.Hour), 0)
		if _, err := (claude{}).Prepare(context.Background(), e.request("opus", "", 10*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if n := countRuns(t, runs); n != 0 {
			t.Errorf("stub ran %d times", n)
		}
	})
	t.Run("failed refresh refuses with bounded scrubbed stderr", func(t *testing.T) {
		e, _, _ := refreshEnv(t, time.Now().Add(30*time.Second), 1)
		// The stub fails without having refreshed anything, emitting stderr
		// containing a token that must be scrubbed.
		script := filepath.Join(e.home, "pkg", "cli.js")
		writeFile(t, script, "#!/bin/sh\necho 'oauth endpoint 401 fake-access-1' >&2\nexit 1\n", 0o755)
		_, err := claude{}.Prepare(context.Background(), e.request("opus", "", time.Hour))
		mustErr(t, err, "Claude Code login expires in", "run `claude` once to refresh it", "oauth endpoint 401 [REDACTED]")
		if err != nil && strings.Contains(err.Error(), "fake-access-1") {
			t.Fatalf("refresh error leaked access token: %v", err)
		}
	})
	t.Run("skipped when another process refreshed under the lock", func(t *testing.T) {
		e, cfg, runs := refreshEnv(t, time.Now().Add(100*time.Second), 0)
		lockDir := filepath.Join(e.vars["XDG_STATE_HOME"], "swarm")
		mkdir(t, lockDir)
		held, err := os.OpenFile(filepath.Join(lockDir, "claude-refresh.lock"), os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := flockContext(context.Background(), held); err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{})
		claudeRefreshWaiting = func() { close(waiting) }
		defer func() { claudeRefreshWaiting = func() {} }()

		type result struct {
			plan *Plan
			err  error
		}
		done := make(chan result)
		go func() {
			p, err := claude{}.Prepare(context.Background(), e.request("opus", "", time.Hour))
			done <- result{p, err}
		}()
		<-waiting
		// "Another process" refreshes while Prepare waits for the lock.
		claudeLogin(t, e, cfg, time.Now().Add(2*time.Hour), map[string]any{"accessToken": "fake-access-other"})
		held.Close()
		res := <-done
		if res.err != nil {
			t.Fatal(res.err)
		}
		if n := countRuns(t, runs); n != 0 {
			t.Errorf("stub ran %d times", n)
		}
		if res.plan.Secrets[0] != "fake-access-other" {
			t.Errorf("plan uses %q", res.plan.Secrets)
		}
	})
	t.Run("concurrent prepares refresh once", func(t *testing.T) {
		e, _, runs := refreshEnv(t, time.Now().Add(100*time.Second), 0)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		plans := make([]*Plan, 2)
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				plans[i], errs[i] = claude{}.Prepare(context.Background(), e.request("opus", "", time.Hour))
			}()
		}
		wg.Wait()
		for i := range 2 {
			if errs[i] != nil {
				t.Fatal(errs[i])
			}
			if plans[i].Secrets[0] != "fake-access-refreshed" {
				t.Errorf("plan %d uses %q", i, plans[i].Secrets)
			}
		}
		if n := countRuns(t, runs); n != 1 {
			t.Errorf("stub ran %d times, want 1", n)
		}
	})
}
