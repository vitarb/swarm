package harness

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// piInstall lays out Pi as npm installs it: <prefix>/node_modules/<pkg>
// with bin/pi symlinked to the package's cli.js.
func piInstall(t *testing.T, e *testEnv) (nm, cli string) {
	t.Helper()
	nm = filepath.Join(e.home, ".npm-global", "lib", "node_modules")
	cli = filepath.Join(nm, "@fake", "pi-coding-agent", "dist", "cli.js")
	writeFile(t, cli, "#!/usr/bin/env node\n", 0o755)
	writeFile(t, filepath.Join(nm, "@fake", "pi-coding-agent", "package.json"), `{"version":"0.5.0"}`, 0o644)
	symlink(t, cli, filepath.Join(e.bin, "pi"))
	return nm, cli
}

func TestPiDiscovery(t *testing.T) {
	t.Run("node_modules", func(t *testing.T) {
		e := newTestEnv(t)
		nm, _ := piInstall(t, e)
		root, cli, err := piRuntime(e.getenv, "")
		if err != nil || root != nm || cli != "/opt/pi/node_modules/@fake/pi-coding-agent/dist/cli.js" {
			t.Fatalf("got %q %q %v", root, cli, err)
		}
	})
	t.Run("wrapper names runtime", func(t *testing.T) {
		e := newTestEnv(t)
		rt := filepath.Join(e.home, "pi-runtime")
		writeFile(t, filepath.Join(rt, "package.json"), `{}`, 0o644)
		mkdir(t, filepath.Join(rt, "node_modules"))
		writeFile(t, filepath.Join(rt, "src", "main.js"), "", 0o644)
		writeFile(t, filepath.Join(e.bin, "pi"), "#!/bin/sh\npi_runtime=\""+filepath.Join(rt, "src", "main.js")+"\"\nexec node \"$pi_runtime\" \"$@\"\n", 0o755)
		root, cli, err := piRuntime(e.getenv, "")
		if err != nil || root != rt || cli != "/opt/pi/src/main.js" {
			t.Fatalf("got %q %q %v", root, cli, err)
		}
	})
	t.Run("uppercase PI_RUNTIME with env var", func(t *testing.T) {
		e := newTestEnv(t)
		ai := filepath.Join(e.home, "tools-root")
		nm := filepath.Join(ai, "tools", "pi-1.7.0", "node_modules")
		entry := filepath.Join(nm, "@fake", "pi-coding-agent", "dist", "bundle", "cli.js")
		writeFile(t, entry, "#!/usr/bin/env node\n", 0o755)
		writeFile(t, filepath.Join(nm, "@fake", "pi-coding-agent", "package.json"), `{"version":"1.7.0"}`, 0o644)
		symlink(t, entry, filepath.Join(nm, ".bin", "pi"))
		symlink(t, filepath.Join(ai, "tools", "pi-1.7.0"), filepath.Join(ai, "tools", "pi-current"))
		writeFile(t, filepath.Join(e.bin, "pi"),
			"#!/usr/bin/env bash\n# portable launcher\nPI_RUNTIME=\"$PI_TOOLS_DIR/tools/pi-current/node_modules/.bin/pi\"\nexec \"$PI_RUNTIME\" \"$@\"\n", 0o755)

		// Without the referenced env var, discovery refuses instead of handing the bash script to node.
		_, _, err := piRuntime(e.getenv, "")
		mustErr(t, err, "PI_TOOLS_DIR", "node.harness.pi.binary")

		e.vars["PI_TOOLS_DIR"] = ai
		root, cli, err := piRuntime(e.getenv, "")
		if err != nil || root != nm || cli != "/opt/pi/node_modules/@fake/pi-coding-agent/dist/bundle/cli.js" {
			t.Fatalf("got %q %q %v", root, cli, err)
		}
	})
	t.Run("wrapper exec direct", func(t *testing.T) {
		e := newTestEnv(t)
		nm := filepath.Join(e.home, "pi-install", "node_modules")
		entry := filepath.Join(nm, "pi-pkg", "cli.js")
		writeFile(t, entry, "#!/usr/bin/env -S node --no-warnings\n", 0o755)
		writeFile(t, filepath.Join(e.bin, "pi"), "#!/bin/sh\nexec node \""+entry+"\" \"$@\"\n", 0o755)
		root, cli, err := piRuntime(e.getenv, "")
		if err != nil || root != nm || cli != "/opt/pi/node_modules/pi-pkg/cli.js" {
			t.Fatalf("got %q %q %v", root, cli, err)
		}
	})
	t.Run("unresolved shell wrapper rejected", func(t *testing.T) {
		e := newTestEnv(t)
		writeFile(t, filepath.Join(e.bin, "pi"), "#!/usr/bin/env bash\nlaunch_pi \"$@\"\n", 0o755)
		_, _, err := piRuntime(e.getenv, "")
		mustErr(t, err, "bash wrapper script", "node.harness.pi.binary")
		st := pi{}.Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
		if st.Installed || st.Ready || !strings.Contains(st.Detail, "wrapper script") {
			t.Fatalf("probe should fail on unresolved wrapper: %+v", st)
		}
	})
	t.Run("native ELF rejected", func(t *testing.T) {
		e := newTestEnv(t)
		elf(t, filepath.Join(e.bin, "pi"))
		_, _, err := piRuntime(e.getenv, "")
		mustErr(t, err, "native binary", "node.harness.pi.binary")
	})
	t.Run("PI_RUNTIME_ROOT", func(t *testing.T) {
		e := newTestEnv(t)
		rt := filepath.Join(e.home, "pi-root")
		writeFile(t, filepath.Join(rt, "node_modules", "pi-pkg", "cli.js"), "", 0o755)
		symlink(t, filepath.Join(rt, "node_modules", "pi-pkg", "cli.js"), filepath.Join(rt, "node_modules", ".bin", "pi"))
		e.vars["PI_RUNTIME_ROOT"] = rt
		root, cli, err := piRuntime(e.getenv, "")
		if err != nil || root != rt || cli != "/opt/pi/node_modules/pi-pkg/cli.js" {
			t.Fatalf("got %q %q %v", root, cli, err)
		}
	})
	t.Run("root too broad", func(t *testing.T) {
		e := newTestEnv(t)
		e.vars["PI_RUNTIME_ROOT"] = e.home
		_, _, err := piRuntime(e.getenv, "")
		mustErr(t, err, "too broad", "PI_RUNTIME_ROOT")
		e.vars["PI_RUNTIME_ROOT"] = "/"
		_, _, err = piRuntime(e.getenv, "")
		mustErr(t, err, "too broad")
	})
}

func TestPiNode(t *testing.T) {
	e := newTestEnv(t)
	writeFile(t, filepath.Join(e.bin, "node"), "#!/bin/sh\n# volta shim\n", 0o755)
	_, _, err := piNode(e.getenv)
	mustErr(t, err, "shim")
	elf(t, filepath.Join(e.bin, "node"))
	bind, argv0, err := piNode(e.getenv)
	if err != nil || bind != filepath.Join(e.bin, "node") || argv0 != "/opt/pi-node" {
		t.Fatalf("got %q %q %v", bind, argv0, err)
	}
}

func TestPiProviderModel(t *testing.T) {
	cases := []struct {
		model    string
		settings map[string]any
		p, m     string
	}{
		{"anthropic/claude-x", nil, "anthropic", "claude-x"},
		{"", map[string]any{"defaultProvider": "openai", "defaultModel": "gpt-5"}, "openai", "gpt-5"},
		{"", map[string]any{"defaultModel": "anthropic/claude-y"}, "anthropic", "claude-y"},
		{"gpt-5", map[string]any{"defaultProvider": "openai"}, "openai", "gpt-5"},
		{"gpt-5", nil, "", "gpt-5"},
	}
	for _, c := range cases {
		if p, m := piProviderModel(c.model, c.settings); p != c.p || m != c.m {
			t.Errorf("%q %v: got %q %q", c.model, c.settings, p, m)
		}
	}
}

func piEnv(t *testing.T) (*testEnv, string) {
	e := newTestEnv(t)
	piInstall(t, e)
	elf(t, filepath.Join(e.bin, "node"))
	agent := filepath.Join(e.home, "pi-agent")
	e.vars["PI_CODING_AGENT_DIR"] = agent
	writeJSON(t, filepath.Join(agent, "settings.json"), map[string]any{"defaultProvider": "anthropic", "defaultModel": "claude-z", "theme": "dark"})
	writeJSON(t, filepath.Join(agent, "auth.json"), map[string]any{
		"anthropic": map[string]any{"type": "oauth", "access": "fake-pi-access-0123", "refresh": "fake-pi-refresh",
			"expires": time.Now().Add(3 * time.Hour).UnixMilli(), "accountId": "fake-acct"},
		"openai":   map[string]any{"type": "api_key", "key": "fake-openai-key-0123456789", "refresh_hint": "drop me"},
		"localllm": map[string]any{"type": "api_key", "key": "none"},
	})
	writeJSON(t, filepath.Join(agent, "models.json"), map[string]any{"providers": map[string]any{
		"openai": map[string]any{"apiKey": "fake-models-key-0123456789", "headers": map[string]any{"X-Fake": "fake-header-value-012"}},
		"other":  map[string]any{"apiKey": "fake-other-key-0123456789"},
	}})
	return e, agent
}

func TestPiPrepare(t *testing.T) {
	e, _ := piEnv(t)
	r := e.request("", "high", time.Hour)
	plan, err := pi{}.Prepare(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	a := plan.Argv
	if a[0] != "/opt/pi-node" || a[1] != "/opt/pi/node_modules/@fake/pi-coding-agent/dist/cli.js" {
		t.Errorf("argv = %q", a)
	}
	if after(a, "--model") != "anthropic/claude-z" || after(a, "--thinking") != "high" || after(a, "--mode") != "json" ||
		after(a, "--agent-dir") != "/worker/.pi" || a[len(a)-2] != "--" || a[len(a)-1] != "@/worker/.swarm/prompt.md" {
		t.Errorf("argv = %q", a)
	}
	for _, f := range []string{"--print", "--no-session", "--no-extensions", "--no-mcp", "--no-approve"} {
		if !has(a, f) {
			t.Errorf("argv lacks %s", f)
		}
	}
	if plan.Stdin != "" {
		t.Errorf("Pi reads its prompt from a file, not stdin: %q", plan.Stdin)
	}
	wantBinds := map[string]string{"/opt/pi/node_modules": filepath.Join(e.home, ".npm-global", "lib", "node_modules"),
		"/opt/pi-node": filepath.Join(e.bin, "node")}
	for _, b := range plan.Binds {
		if wantBinds[b.Target] != b.Source || b.Writable {
			t.Errorf("bind %+v", b)
		}
		delete(wantBinds, b.Target)
	}
	if len(wantBinds) != 0 {
		t.Errorf("missing binds %v", wantBinds)
	}
	copied := filepath.Join(r.Home, ".swarm", "prompt.md")
	if b, err := os.ReadFile(copied); err != nil || string(b) != "do the thing\n" {
		t.Errorf("prompt copy = %q, %v", b, err)
	}
	assertMode(t, copied, 0o600)
	if plan.Env["PI_CODING_AGENT_DIR"] != "/worker/.pi" || plan.Env["PI_TELEMETRY"] != "0" || plan.Env["PI_SKIP_VERSION_CHECK"] != "1" {
		t.Errorf("env = %v", plan.Env)
	}
	if strings.Join(plan.Secrets, ",") != "fake-pi-access-0123" || plan.Timeout != time.Hour {
		t.Errorf("secrets %q timeout %s", plan.Secrets, plan.Timeout)
	}

	auth := readJSON(t, filepath.Join(r.Home, ".pi", "auth.json"))
	assertMode(t, filepath.Join(r.Home, ".pi", "auth.json"), 0o600)
	if len(auth) != 1 {
		t.Errorf("auth copy has other providers: %v", auth)
	}
	entry := auth["anthropic"].(map[string]any)
	if entry["refresh"] != "" || entry["access"] != "fake-pi-access-0123" || entry["accountId"] != "fake-acct" || entry["expires"] == nil {
		t.Errorf("auth copy = %v", entry)
	}
	settings := readJSON(t, filepath.Join(r.Home, ".pi", "settings.json"))
	if settings["defaultProvider"] != "anthropic" || settings["defaultModel"] != "claude-z" || settings["theme"] != nil || settings["enableAnalytics"] != false {
		t.Errorf("settings copy = %v", settings)
	}
}

func TestPiAPIKeyProvider(t *testing.T) {
	e, agent := piEnv(t)
	r := e.request("openai/gpt-5", "", time.Hour)
	plan, err := pi{}.Prepare(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	auth := readJSON(t, filepath.Join(r.Home, ".pi", "auth.json"))
	entry := auth["openai"].(map[string]any)
	if len(auth) != 1 || entry["key"] != "fake-openai-key-0123456789" || entry["refresh_hint"] != nil {
		t.Errorf("auth copy = %v", auth)
	}
	models := readJSON(t, filepath.Join(r.Home, ".pi", "models.json"))["providers"].(map[string]any)
	if len(models) != 1 || models["openai"] == nil {
		t.Errorf("models copy = %v", models)
	}
	want := map[string]bool{"fake-openai-key-0123456789": true, "fake-models-key-0123456789": true, "fake-header-value-012": true}
	for _, s := range plan.Secrets {
		delete(want, s)
	}
	if len(want) != 0 || len(plan.Secrets) != 3 {
		t.Errorf("secrets = %q", plan.Secrets)
	}
	// A placeholder key is not a secret worth scrubbing, and a local loopback
	// provider forwards only its own TCP port.
	writeJSON(t, filepath.Join(agent, "models.json"), map[string]any{
		"providers": map[string]any{
			"openai":   map[string]any{"baseUrl": "https://api.openai.com/v1", "apiKey": "fake-models-key-0123456789"},
			"localllm": map[string]any{"baseUrl": "http://127.0.0.1:8008/v1", "apiKey": "none"},
		},
	})
	plan, err = pi{}.Prepare(context.Background(), e.request("localllm/llama", "", time.Hour))
	if err != nil || len(plan.Secrets) != 0 {
		t.Errorf("local provider: %v %q", err, plan.Secrets)
	}
	if len(plan.LoopbackPorts) != 1 || plan.LoopbackPorts[0] != 8008 {
		t.Errorf("local provider loopback ports = %v, want [8008]", plan.LoopbackPorts)
	}
	planRemote, err := pi{}.Prepare(context.Background(), e.request("openai/gpt-5", "", time.Hour))
	if err != nil || len(planRemote.LoopbackPorts) != 0 {
		t.Errorf("remote provider loopback ports = %v, err = %v", planRemote.LoopbackPorts, err)
	}
}

func TestPiProblems(t *testing.T) {
	t.Run("unknown provider", func(t *testing.T) {
		e, _ := piEnv(t)
		_, err := pi{}.Prepare(context.Background(), e.request("nobody/model", "", time.Hour))
		mustErr(t, err, `"nobody" is not configured`)
	})
	t.Run("no provider", func(t *testing.T) {
		e, agent := piEnv(t)
		writeJSON(t, filepath.Join(agent, "settings.json"), map[string]any{})
		_, err := pi{}.Prepare(context.Background(), e.request("bare-model", "", time.Hour))
		mustErr(t, err, "provider/model-id")
	})
	t.Run("expiring oauth", func(t *testing.T) {
		e, agent := piEnv(t)
		writeJSON(t, filepath.Join(agent, "auth.json"), map[string]any{
			"anthropic": map[string]any{"type": "oauth", "access": "fake-a", "refresh": "fake-r", "expires": time.Now().Add(time.Minute).UnixMilli()}})
		_, err := pi{}.Prepare(context.Background(), e.request("", "", time.Hour))
		mustErr(t, err, "Pi (anthropic) login expires in")
	})
	t.Run("clamped oauth in seconds", func(t *testing.T) {
		e, agent := piEnv(t)
		writeJSON(t, filepath.Join(agent, "auth.json"), map[string]any{
			"anthropic": map[string]any{"type": "oauth", "access": "fake-a", "expires": time.Now().Add(20 * time.Minute).Unix()}})
		plan, err := pi{}.Prepare(context.Background(), e.request("", "", time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		roughly(t, plan.Timeout, 19*time.Minute)
		if len(plan.Warnings) != 1 {
			t.Errorf("warnings = %q", plan.Warnings)
		}
	})
	t.Run("malformed auth", func(t *testing.T) {
		e, agent := piEnv(t)
		writeFile(t, filepath.Join(agent, "auth.json"), "{", 0o600)
		_, err := pi{}.Prepare(context.Background(), e.request("", "", time.Hour))
		mustErr(t, err, "not valid JSON")
	})
}

func TestPiProbeModels(t *testing.T) {
	t.Run("advertises models.json providers and logins, deduped and sorted", func(t *testing.T) {
		e, _ := piEnv(t)
		st := pi{}.Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
		want := []string{"anthropic/*", "localllm/*", "openai/*", "other/*"}
		if !slices.Equal(st.Models, want) {
			t.Errorf("Models = %q, want %q", st.Models, want)
		}
	})
	t.Run("explicit ids, malformed entries ignored, auth wildcards compacted", func(t *testing.T) {
		e, agent := piEnv(t)
		writeJSON(t, filepath.Join(agent, "models.json"), map[string]any{"providers": map[string]any{
			// Raw strings are not model entries; a repeated or blank id adds nothing new.
			"openai":   map[string]any{"models": []any{"gpt-5", map[string]any{"id": "o3"}, map[string]any{"id": "o3"}, map[string]any{"name": "no id"}, map[string]any{"id": ""}}},
			"localllm": map[string]any{"baseUrl": "http://127.0.0.1:8008/v1"}, // also in auth.json
		}})
		st := pi{}.Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
		want := []string{"anthropic/*", "localllm/*", "openai/*", "openai/o3"}
		if !slices.Equal(st.Models, want) {
			t.Errorf("Models = %q, want %q", st.Models, want)
		}
	})
	t.Run("malformed nonempty list does not widen to a wildcard", func(t *testing.T) {
		e, agent := piEnv(t)
		writeJSON(t, filepath.Join(agent, "models.json"), map[string]any{"providers": map[string]any{
			"custom": map[string]any{"models": []any{"gpt-5", map[string]any{"name": "no id"}}},
		}})
		st := pi{}.Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
		if slices.ContainsFunc(st.Models, func(s string) bool { return strings.HasPrefix(s, "custom/") }) {
			t.Errorf("malformed list widened: %q", st.Models)
		}
	})
	t.Run("expired oauth not advertised", func(t *testing.T) {
		e, agent := piEnv(t)
		writeJSON(t, filepath.Join(agent, "auth.json"), map[string]any{
			"anthropic": map[string]any{"type": "oauth", "access": "fake-a", "expires": time.Now().Add(time.Minute).UnixMilli()}})
		st := pi{}.Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
		if slices.Contains(st.Models, "anthropic/*") {
			t.Errorf("expired login advertised: %q", st.Models)
		}
		want := []string{"openai/*", "other/*"}
		if !slices.Equal(st.Models, want) {
			t.Errorf("Models = %q, want %q", st.Models, want)
		}
	})
	t.Run("cloud-only advertises nothing", func(t *testing.T) {
		e, agent := piEnv(t)
		writeJSON(t, filepath.Join(agent, "models.json"), map[string]any{"providers": map[string]any{}})
		st := pi{}.Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
		if !st.Ready || len(st.Models) != 0 {
			t.Errorf("cloud-only: %+v", st)
		}
	})
}

func TestPiProbeDefaultModel(t *testing.T) {
	for _, tc := range []struct{ provider, model, want string }{
		{"anthropic", "claude-z", "anthropic/claude-z"},
		{"anthropic", "openai/o3", "openai/o3"},
		{"", "localllm/demo", "localllm/demo"},
		{"", "demo", ""},
		{"anthropic", "", ""},
		{"anthropic", "*", ""},
	} {
		t.Run(tc.provider+"/"+tc.model, func(t *testing.T) {
			e, agent := piEnv(t)
			writeJSON(t, filepath.Join(agent, "settings.json"), map[string]any{"defaultProvider": tc.provider, "defaultModel": tc.model})
			st := pi{}.Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
			if !st.Ready || st.DefaultModel != tc.want {
				t.Fatalf("probe = %+v, want ready for explicit selections, default %q", st, tc.want)
			}
		})
	}
}

func TestPiProbe(t *testing.T) {
	e, agent := piEnv(t)
	st := pi{}.Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
	if !st.Installed || !st.Ready || st.Version != "0.5.0" {
		t.Errorf("status = %+v", st)
	}
	writeJSON(t, filepath.Join(agent, "settings.json"), map[string]any{"defaultProvider": "nobody"})
	if st := (pi{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); st.Ready || !strings.Contains(st.Detail, "nobody") {
		t.Errorf("unknown default provider: %+v", st)
	}
	// Expired default OAuth keeps Pi ready when another usable provider exists,
	// clearing DefaultModel and reporting a warning.
	writeJSON(t, filepath.Join(agent, "settings.json"), map[string]any{"defaultProvider": "anthropic", "defaultModel": "claude-z"})
	writeJSON(t, filepath.Join(agent, "auth.json"), map[string]any{
		"anthropic": map[string]any{"type": "oauth", "access": "fake-a", "expires": time.Now().Add(time.Minute).UnixMilli()},
	})
	if st := (pi{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); !st.Ready || st.DefaultModel != "" || !strings.Contains(st.Detail, "expires in less than 3 minutes") {
		t.Errorf("expired default oauth with local models.json: %+v", st)
	}
	// Without a default provider, an expired-only auth setup is not ready.
	writeJSON(t, filepath.Join(agent, "settings.json"), map[string]any{})
	writeJSON(t, filepath.Join(agent, "models.json"), map[string]any{"providers": map[string]any{}})
	if st := (pi{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); st.Ready || !strings.Contains(st.Detail, "expired") {
		t.Errorf("no default provider with expired oauth only: %+v", st)
	}
	// Malformed auth.json parse error is surfaced when no usable provider exists.
	writeFile(t, filepath.Join(agent, "auth.json"), "{bad", 0o600)
	if st := (pi{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); st.Ready || !strings.Contains(st.Detail, "not valid JSON") {
		t.Errorf("malformed auth.json: %+v", st)
	}
	if st := (pi{}).Probe(context.Background(), ProbeOptions{Getenv: newTestEnv(t).getenv}); st.Installed {
		t.Errorf("not installed: %+v", st)
	}
}

func TestPiSingleTurn(t *testing.T) {
	e, _ := piEnv(t)
	r := e.request("openai/mini", "off", time.Minute)
	r.SingleTurn = true
	p, err := pi{}.Prepare(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if !has(p.Argv, "--no-tools") || has(p.Argv, "--extension") || !has(p.Argv, "--no-context-files") || after(p.Argv, "--thinking") != "off" {
		t.Fatalf("unexpected flags %q", p.Argv)
	}
	settings := readJSON(t, filepath.Join(r.Home, ".pi", "settings.json"))
	for _, key := range []string{"retry", "compaction"} {
		if settings[key].(map[string]any)["enabled"] != false {
			t.Errorf("expected disabled %s", key)
		}
	}
}
