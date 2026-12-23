package harness

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func codexAuth(t *testing.T, path string, exp time.Time, mutate func(auth, tokens map[string]any)) {
	t.Helper()
	tokens := map[string]any{
		"access_token":     fakeJWT(exp),
		"id_token":         "fake-id-token-0123456789",
		"refresh_token":    "fake-refresh-token",
		"account_id":       "fake-account",
		"oauth_provenance": map[string]any{"issuer": "https://fake.invalid", "client_id": "fake-client", "extra": "dropped"},
		"unknown":          "dropped",
	}
	auth := map[string]any{"auth_mode": "chatgpt", "OPENAI_API_KEY": nil, "tokens": tokens, "last_refresh": "2026-01-01T00:00:00Z"}
	if mutate != nil {
		mutate(auth, tokens)
	}
	writeJSON(t, path, auth)
}

func codexArch() string { return map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH] }

func TestCodexDiscovery(t *testing.T) {
	t.Run("native", func(t *testing.T) {
		e := newTestEnv(t)
		exe := filepath.Join(e.home, "opt", "codex-x86_64-unknown-linux-musl")
		elf(t, exe)
		symlink(t, exe, filepath.Join(e.bin, "codex"))
		bind, argv0, _, err := codexBinary(e.getenv, "")
		if err != nil || bind != exe || argv0 != "/opt/codex" {
			t.Fatalf("got %q %q %v", bind, argv0, err)
		}
	})
	for _, layout := range []string{"nested", "hoisted"} {
		t.Run("npm "+layout, func(t *testing.T) {
			e := newTestEnv(t)
			scope := filepath.Join(e.home, ".npm-global", "lib", "node_modules", "@openai")
			pkg := filepath.Join(scope, "codex")
			writeFile(t, filepath.Join(pkg, "bin", "codex.js"), "#!/usr/bin/env node\n", 0o755)
			writeFile(t, filepath.Join(pkg, "package.json"), `{"version":"0.99.0"}`, 0o644)
			vendor := filepath.Join(pkg, "node_modules", "@openai", "codex-linux-"+codexArch(), "vendor")
			if layout == "hoisted" {
				vendor = filepath.Join(scope, "codex-linux-"+codexArch(), "vendor")
			}
			triple := filepath.Join(vendor, "x86_64-unknown-linux-musl")
			elf(t, filepath.Join(triple, "bin", "codex"))
			// ~/.npm-global/bin is searched even when it is not on PATH.
			symlink(t, filepath.Join(pkg, "bin", "codex.js"), filepath.Join(e.home, ".npm-global", "bin", "codex"))
			bind, argv0, gotPkg, err := codexBinary(e.getenv, "")
			if err != nil || bind != triple || argv0 != "/opt/codex/bin/codex" || gotPkg != pkg {
				t.Fatalf("got %q %q %q %v", bind, argv0, gotPkg, err)
			}
		})
	}
	t.Run("npm without native binary", func(t *testing.T) {
		e := newTestEnv(t)
		pkg := filepath.Join(e.home, "nm", "@openai", "codex")
		writeFile(t, filepath.Join(pkg, "bin", "codex.js"), "#!/usr/bin/env node\n", 0o755)
		symlink(t, filepath.Join(pkg, "bin", "codex.js"), filepath.Join(e.bin, "codex"))
		_, _, _, err := codexBinary(e.getenv, "")
		mustErr(t, err, "no native Linux binary")
	})
	t.Run("script", func(t *testing.T) {
		e := newTestEnv(t)
		writeFile(t, filepath.Join(e.bin, "codex"), "#!/bin/sh\n", 0o755)
		_, _, _, err := codexBinary(e.getenv, "")
		mustErr(t, err, "not the official native Linux binary")
	})
}

func codexEnv(t *testing.T, exp time.Time, mutate func(auth, tokens map[string]any)) (*testEnv, string) {
	e := newTestEnv(t)
	elf(t, filepath.Join(e.bin, "codex"))
	home := filepath.Join(e.home, "codex-home")
	e.vars["CODEX_HOME"] = home
	codexAuth(t, filepath.Join(home, "auth.json"), exp, mutate)
	return e, home
}

func TestCodexPrepare(t *testing.T) {
	e, _ := codexEnv(t, time.Now().Add(5*time.Hour), nil)
	r := e.request("gpt-5", "high", time.Hour)
	plan, err := codex{}.Prepare(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	a := plan.Argv
	if a[0] != "/opt/codex" || a[1] != "--no-daemon" || a[len(a)-1] != "-" {
		t.Errorf("argv = %q", a)
	}
	for _, f := range []string{"exec", "--dangerously-bypass-approvals-and-sandbox", "--dangerously-bypass-hook-trust", "--json", "--ephemeral", "--skip-git-repo-check", "--ignore-user-config"} {
		if !has(a, f) {
			t.Errorf("argv lacks %s", f)
		}
	}
	hooksPath := filepath.Join(r.Home, ".codex", "hooks.json")
	assertMode(t, hooksPath, 0o600)
	hooksRaw, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatalf("read codex hooks.json: %v", err)
	}
	if !strings.Contains(string(hooksRaw), "/opt/swarm/bin/swarm _worker-hook codex post-tool") || !strings.Contains(string(hooksRaw), "PostToolUse") {
		t.Fatalf("unexpected codex hooks.json: %s", hooksRaw)
	}
	if after(a, "-m") != "gpt-5" || !has(a, `model_reasoning_effort="high"`) || after(a, "--color") != "never" {
		t.Errorf("argv = %q", a)
	}
	if !strings.Contains(strings.Join(a, " "), `GIT_CONFIG_GLOBAL="/dev/null"`) {
		t.Error("git config isolation missing")
	}
	// Feature flags come before the exec subcommand.
	exec := strings.Index(strings.Join(a, " "), " exec ")
	if i := strings.Index(strings.Join(a, " "), "--disable multi_agent "); i < 0 || i > exec {
		t.Errorf("--disable multi_agent missing or misplaced: %q", a)
	}
	if plan.Env["CODEX_HOME"] != "/worker/.codex" || plan.Stdin != r.Prompt || plan.Timeout != time.Hour {
		t.Errorf("env %v stdin %q timeout %s", plan.Env, plan.Stdin, plan.Timeout)
	}
	if len(plan.Binds) != 1 || plan.Binds[0].Target != "/opt/codex" || plan.Binds[0].Writable {
		t.Errorf("binds = %v", plan.Binds)
	}
	if len(plan.Secrets) != 2 || !strings.HasPrefix(plan.Secrets[0], "fakeheader.") || plan.Secrets[1] != "fake-id-token-0123456789" {
		t.Errorf("secrets = %q", plan.Secrets)
	}

	p := filepath.Join(r.Home, ".codex", "auth.json")
	assertMode(t, p, 0o600)
	got := readJSON(t, p)
	tok := got["tokens"].(map[string]any)
	if tok["refresh_token"] != "" || tok["id_token"] != "fake-id-token-0123456789" || tok["account_id"] != "fake-account" {
		t.Errorf("tokens = %v", tok)
	}
	if _, ok := tok["unknown"]; ok {
		t.Error("copy kept an unknown token field")
	}
	if prov := tok["oauth_provenance"].(map[string]any); len(prov) != 2 {
		t.Errorf("provenance = %v", prov)
	}
	if v, ok := got["OPENAI_API_KEY"]; !ok || v != nil || got["auth_mode"] != "chatgpt" || got["last_refresh"] == nil {
		t.Errorf("copy = %v", got)
	}

	r.Model, r.Effort = "", ""
	plan, err = codex{}.Prepare(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if has(plan.Argv, "-m") || strings.Contains(strings.Join(plan.Argv, " "), "model_reasoning_effort") {
		t.Errorf("empty model/effort still passed: %q", plan.Argv)
	}
}

func TestCodexLoginProblems(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(auth, tokens map[string]any)
		exp    time.Duration
		want   []string
	}{
		{"api key", func(a, _ map[string]any) { a["auth_mode"] = "apikey"; a["OPENAI_API_KEY"] = "sk-fake" }, time.Hour, []string{"ChatGPT subscription login"}},
		{"no lifetime", func(_, tok map[string]any) { tok["access_token"] = "not-a-jwt" }, time.Hour, []string{"no usable access token lifetime"}},
		{"expiring", nil, 2 * time.Minute, []string{"Codex login expires in", "run `codex` once"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, _ := codexEnv(t, time.Now().Add(c.exp), c.mutate)
			_, err := codex{}.Prepare(context.Background(), e.request("gpt-5", "", time.Hour))
			mustErr(t, err, c.want...)
		})
	}
	t.Run("missing", func(t *testing.T) {
		e, home := codexEnv(t, time.Now().Add(time.Hour), nil)
		os.Remove(filepath.Join(home, "auth.json"))
		_, err := codex{}.Prepare(context.Background(), e.request("gpt-5", "", time.Hour))
		mustErr(t, err, "codex login", `cli_auth_credentials_store = "file"`)
	})
	t.Run("clamped", func(t *testing.T) {
		e, _ := codexEnv(t, time.Now().Add(30*time.Minute), nil)
		plan, err := codex{}.Prepare(context.Background(), e.request("gpt-5", "", time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		roughly(t, plan.Timeout, 29*time.Minute)
		if len(plan.Warnings) != 1 {
			t.Errorf("warnings = %q", plan.Warnings)
		}
	})
}

func TestCodexProbe(t *testing.T) {
	e, home := codexEnv(t, time.Now().Add(time.Hour), nil)
	if st := (codex{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); !st.Installed || !st.Ready {
		t.Errorf("status = %+v", st)
	}
	codexAuth(t, filepath.Join(home, "auth.json"), time.Now().Add(-time.Minute), nil)
	if st := (codex{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); st.Ready || !strings.Contains(st.Detail, "codex") {
		t.Errorf("expired: %+v", st)
	}
}
