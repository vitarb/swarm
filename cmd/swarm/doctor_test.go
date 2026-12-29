package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/runtime"
)

func TestDoctorPlacement(t *testing.T) {
	url, token := testServer(t)
	cl, err := api.New(url, token)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []model.NodeID{"home", "worker", "broken", "other"} {
		info := api.NodeInfo{
			Protocol: api.ProtocolVersion, Epoch: 1, CPU: 4, MemoryMiB: 8192, Labels: map[string]string{"os": "linux"},
			Harnesses: map[string]api.HarnessStatus{
				"codex":  {Installed: true, Ready: true},
				"claude": {Installed: true, Ready: true},
			},
		}
		switch id {
		case "broken":
			info.Problems = []string{"no systemd"}
		case "other":
			info.Labels = nil
		}
		if _, err := cl.Register(t.Context(), id, info); err != nil {
			t.Fatal(err)
		}
	}
	m := newMachine(t, t.TempDir())
	m.file(m.conf(), fmt.Sprintf("[client]\nserver = %q\n[node]\nname = 'home'\n", url))
	m.file(m.token(), token)
	cfg, err := config.Load(config.Options{Env: m.env})
	if err != nil {
		t.Fatal(err)
	}

	// No checkout: consult the fleet and lead identity, not local CLI installation.
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(m.home))
	c := &cli{cwd: m.home, env: m.env}
	choice, detail := doctorPlacement(t.Context(), c, cfg, true)
	if choice.Harness != "" || choice.Problem == "" || len(choice.Eligible) != 2 || detail != "" {
		t.Fatalf("ambiguous selection: %+v, %s", choice, detail)
	}
	m.vars["CLAUDE_CODE_SESSION_ID"] = "session"
	_, data := m.sh("doctor", "--json") // Host readiness varies across machines.
	var result struct {
		Worker api.WorkerChoice `json:"worker"`
	}
	if err := json.Unmarshal([]byte(data), &result); err != nil {
		t.Fatalf("decode doctor --json: %v, got %q", err, data)
	}
	choice = &result.Worker
	if choice.Harness != "claude" || choice.Reason == "" || !slices.Contains(choice.Eligible, "codex") {
		t.Fatalf("lead selection: %+v", choice)
	}
	repo := t.TempDir()
	if err := exec.Command("git", "-C", repo, "init", "-q").Run(); err != nil {
		t.Fatal(err)
	}
	m.file(filepath.Join(repo, "swarm.toml"), "[defaults]\nharness = 'codex'\n[placement.labels]\nos = 'linux'\n")
	c.cwd = filepath.Join(repo, "src")
	if err := os.Mkdir(c.cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	choice, detail = doctorPlacement(t.Context(), c, cfg, true)
	if choice.Harness != "codex" || !slices.Equal(choice.Nodes, []string{"home", "worker"}) || detail != "deps=none (no bind directories present)" {
		t.Fatalf("portable placement = %+v, %s", choice, detail)
	}
	if err := os.Mkdir(filepath.Join(repo, ".venv"), 0o755); err != nil {
		t.Fatal(err)
	}
	choice, detail = doctorPlacement(t.Context(), c, cfg, true)
	if choice.Harness != "codex" || !slices.Equal(choice.Nodes, []string{"home"}) || detail != "deps=bind (found .venv, pinned to home)" {
		t.Fatalf("bound placement = %+v, %s", choice, detail)
	}
	report := doctorReport{OK: true, Worker: choice, Placement: detail}
	var out bytes.Buffer
	report.writeText(&out)
	for _, want := range []string{"default worker: codex", choice.Reason, "claude", detail, "eligible nodes for codex: home"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("doctor text %q lacks %q", out.String(), want)
		}
	}
}

func TestDoctorPlacementServerStopped(t *testing.T) {
	m := newMachine(t, t.TempDir())
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(m.home))
	m.file(m.conf(), fmt.Sprintf("[client]\nserver = %q\n", unusedURL(t)))
	cfg, err := config.Load(config.Options{Env: m.env})
	if err != nil {
		t.Fatal(err)
	}
	choice, _ := doctorPlacement(t.Context(), &cli{cwd: m.home, env: m.env}, cfg, true)
	if choice.Harness != "" || !strings.Contains(choice.Problem, "server not running") {
		t.Fatalf("stopped server: %+v", choice)
	}
}

func TestDoctorReportResult(t *testing.T) {
	for _, tt := range []struct {
		name        string
		serverLevel runtime.Level
		hostLevel   runtime.Level
		status      harness.Status
		wantLevel   runtime.Level
		wantExit    int
	}{
		{"all ready", runtime.LevelOK, runtime.LevelOK, harness.Status{Installed: true, Ready: true}, runtime.LevelOK, exitOK},
		{"no available local worker", runtime.LevelOK, runtime.LevelWarn, harness.Status{}, "absent", exitError},
		{"server failure", runtime.LevelFail, runtime.LevelOK, harness.Status{Installed: true, Ready: true}, runtime.LevelOK, exitError},
		{"host failure", runtime.LevelOK, runtime.LevelFail, harness.Status{Installed: true, Ready: true}, runtime.LevelOK, exitError},
		{"installed harness not ready", runtime.LevelOK, runtime.LevelOK, harness.Status{Installed: true}, runtime.LevelFail, exitError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := doctorFinding{Level: tt.serverLevel, Name: "server"}
			report := newDoctorReport(server, []runtime.Finding{{Level: tt.hostLevel, Name: "systemd"}})
			report.addHarness("claude", tt.status)
			report.Scope = "local"
			report.Worker = &api.WorkerChoice{Problem: deferredPlacement}
			report.assess(false)
			if report.OK != (tt.wantExit == exitOK) || report.Harnesses[0].Level != tt.wantLevel {
				t.Errorf("OK = %t, harness level = %q, want %t and %q", report.OK, report.Harnesses[0].Level, tt.wantExit == exitOK, tt.wantLevel)
			}
			for _, asJSON := range []bool{false, true} {
				var stdout, stderr bytes.Buffer
				c := &cli{stdout: &stdout, stderr: &stderr}
				if code := report.write(c, asJSON); code != tt.wantExit || stderr.Len() != 0 {
					t.Errorf("json=%t: exit %d, stderr %q, want exit %d and empty stderr", asJSON, code, stderr.String(), tt.wantExit)
				}
				wantAdvice := !asJSON && !tt.status.Installed
				if got := strings.Contains(stdout.String(), "No agent CLI is installed here:"); got != wantAdvice {
					t.Errorf("json=%t: want installation advice = %t, got %s", asJSON, wantAdvice, stdout.String())
				}
			}
		})
	}
}

func TestDoctorReportOutput(t *testing.T) {
	server := doctorFinding{Level: runtime.LevelOK, Name: "server", Detail: "not running (starts on first use)"}
	report := newDoctorReport(server, []runtime.Finding{{Level: runtime.LevelWarn, Name: "linger", Detail: "disabled"}})
	report.addHarness("claude", harness.Status{Installed: true, Ready: true, Version: "2.0", Detail: "logged in"})
	report.addHarness("codex", harness.Status{Installed: true, Detail: "log in"})
	report.addHarness("agy", harness.Status{})
	report.Scope = "local"
	report.Worker = &api.WorkerChoice{Problem: deferredPlacement}
	report.assess(false)

	const wantText = "server:\n" +
		"  ok   server     not running (starts on first use)\n" +
		"host:\n" +
		"  warn linger     disabled\n" +
		"harnesses:\n" +
		"  ok   claude     2.0 logged in\n" +
		"  warn codex      log in\n" +
		"  -    agy        \n" +
		"default worker: selected on first use\n" +
		"worker readiness (local): ready  Local checks passed for claude.\n"
	const wantJSON = `{
  "scope": "local",
  "readiness": "ready",
  "summary": "Local checks passed for claude.",
  "ok": true,
  "server": {
    "level": "ok",
    "name": "server",
    "detail": "not running (starts on first use)"
  },
  "host": [
    {
      "level": "warn",
      "name": "linger",
      "detail": "disabled"
    }
  ],
  "harnesses": [
    {
      "name": "claude",
      "level": "ok",
      "installed": true,
      "ready": true,
      "version": "2.0",
      "detail": "logged in"
    },
    {
      "name": "codex",
      "level": "warn",
      "installed": true,
      "ready": false,
      "detail": "log in"
    },
    {
      "name": "agy",
      "level": "absent",
      "installed": false,
      "ready": false
    }
  ],
  "worker": {
    "problem": "server not running, selection deferred until first use"
  }
}
`
	for _, tt := range []struct {
		name   string
		asJSON bool
		want   string
	}{
		{"text", false, wantText},
		{"json", true, wantJSON},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			report.write(&cli{stdout: &stdout, stderr: &stderr}, tt.asJSON)
			if got := stdout.String(); got != tt.want {
				t.Errorf("output = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDoctorJSONFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"doctor", "--help"}, &stdout, &stderr, nil, ".")
	help := stderr.String()
	if code != exitOK || !strings.Contains(help, "-json") || !strings.Contains(help, "on stdout, even when checks fail (exit 1)") {
		t.Errorf("doctor --help: exit %d, stderr %q, want exit 0 and JSON help describing exit 1", code, help)
	}
}

func TestDoctorJSON(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(api.RouteHealth.Path, func(w http.ResponseWriter, _ *http.Request) {
		err := json.NewEncoder(w).Encode(api.Health{OK: true, Protocol: api.ProtocolVersion + 1, Version: "doctor-test"})
		if err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	home := t.TempDir()
	configPath := filepath.Join(home, "swarm.toml")
	if err := os.WriteFile(configPath, fmt.Appendf(nil, "[client]\nserver = %q\n", server.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOME":               home,
		"PATH":               home,
		"SWARM_CONFIG":       configPath,
		"SWARM_AGENT_SOCKET": "off",
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"doctor", "--json"}, &stdout, &stderr, func(k string) string { return env[k] }, home)
	if code != exitError || stderr.Len() != 0 {
		t.Errorf("doctor --json: exit %d, stderr %q, want exit 1 and empty stderr", code, stderr.String())
	}
	var report doctorReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode doctor report: %v, stdout %q", err, stdout.String())
	}
	if report.OK || report.Server.Name != "server" || report.Server.Level != runtime.LevelFail ||
		!strings.Contains(report.Server.Detail, "doctor-test") {
		t.Errorf("want failed report with a server protocol finding, got OK=%t, server=%+v", report.OK, report.Server)
	}
	if report.Worker == nil || report.Worker.Problem != "server check failed" {
		t.Errorf("expected worker selection to stop at protocol mismatch, got %+v", report.Worker)
	}
	if len(report.Host) == 0 {
		t.Error("expected host findings")
	}
	for _, finding := range report.Host {
		switch finding.Level {
		case runtime.LevelOK, runtime.LevelWarn, runtime.LevelFail:
		default:
			t.Errorf("invalid host level in %+v", finding)
		}
		if finding.Name == "" || finding.Detail == "" {
			t.Errorf("incomplete host finding: %+v", finding)
		}
	}
	if len(report.Harnesses) != 4 {
		t.Errorf("expected four harnesses, got %+v", report.Harnesses)
	}
	for _, h := range report.Harnesses {
		if h.Name == "" || h.Level != "absent" || h.Installed || h.Ready {
			t.Errorf("expected a named, absent harness, got %+v", h)
		}
	}
}

func TestDoctorManagedMCPDrift(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "PATH": home, "SWARM_CONFIG": filepath.Join(home, "swarm.toml"), "SWARM_AGENT_SOCKET": "off"}
	write(t, env["SWARM_CONFIG"], fmt.Sprintf("[client]\nserver = %q\n", unusedURL(t)))
	getenv := func(k string) string { return env[k] }
	var out, stderr bytes.Buffer
	if code := run([]string{"install", "--harness", "codex", "--no-hooks"}, &out, &stderr, getenv, home); code != exitOK {
		t.Fatalf("install: %d %s", code, stderr.String())
	}
	// Simulate the pre-auto registration and a stale skill at once. The
	// suggested repair should refresh both without printing config values.
	cfg := filepath.Join(home, ".codex", "config.toml")
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const sentinel = "private-value-for-test"
	old := strings.Replace(string(b), `"mcp", "--lead-harness", "codex"`, `"mcp"`, 1)
	if old == string(b) {
		t.Fatal("missing installer argument list")
	}
	write(t, cfg, "# "+sentinel+"\n"+old)
	write(t, filepath.Join(home, ".codex", "skills", "swarm", "SKILL.md"), "<!-- written by `swarm install` -->\nold")
	out.Reset()
	run([]string{"doctor", "--json"}, &out, &stderr, getenv, home)
	var report doctorReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), sentinel) || strings.Contains(out.String(), "--skill-only") {
		t.Fatal("unexpected config text or incomplete repair")
	}
	for _, f := range report.Host {
		if f.Name == "mcp:codex" && f.Level == runtime.LevelWarn && strings.Contains(f.Detail, "--lead-harness") && strings.Contains(f.Detail, "swarm install --harness codex") {
			return
		}
	}
	t.Fatal("missing targeted MCP registration repair")
}

func TestDoctorWorkerReadiness(t *testing.T) {
	for _, tt := range []struct {
		name, scope string
		strict      bool
		worker      api.WorkerChoice
		want        string
		agyLevel    runtime.Level
	}{
		{"optional login", "local", false, api.WorkerChoice{Problem: deferredPlacement}, "ready", runtime.LevelWarn},
		{"strict optional login", "local", true, api.WorkerChoice{Problem: deferredPlacement}, "action_required", runtime.LevelFail},
		{"pinned worker lacks login", "local", false, api.WorkerChoice{Problem: deferredPlacement, Harness: "agy"}, "action_required", runtime.LevelFail},
		{"remote node does not see operator fleet", "node", false, api.WorkerChoice{Problem: "no operator token"}, "ready", runtime.LevelWarn},
		{"no live node", "remote", false, api.WorkerChoice{Waiting: true, Problem: "no node is online"}, "unverified", runtime.LevelWarn},
		{"choose among viable workers", "remote", false, api.WorkerChoice{Eligible: []string{"agy", "claude"}, Problem: "multiple workers"}, "ready", runtime.LevelWarn},
		{"configured worker unavailable", "remote", false, api.WorkerChoice{Harness: "agy", Eligible: []string{"codex"}, Problem: "unavailable"}, "blocked", runtime.LevelWarn},
		{"remote worker with no local login", "remote", false, api.WorkerChoice{Harness: "agy", Nodes: []string{"other"}}, "ready", runtime.LevelWarn},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := newDoctorReport(doctorFinding{Level: runtime.LevelOK}, nil)
			report.Scope = tt.scope
			report.Worker = &tt.worker
			report.addHarness("agy", harness.Status{Installed: true})
			report.addHarness("codex", harness.Status{Installed: true, Ready: true})
			report.assess(tt.strict)
			if report.OK != (tt.want == "ready") || report.Readiness != tt.want || report.Harnesses[0].Level != tt.agyLevel || report.Summary == "" {
				t.Errorf("want %s, got %+v", tt.want, report)
			}
		})
	}
}

func TestDoctorRemoteClient(t *testing.T) {
	url, token := testServer(t)
	cl, err := api.New(url, token)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cl.Register(t.Context(), "elsewhere", api.NodeInfo{Protocol: api.ProtocolVersion, Epoch: 1, CPU: 4, MemoryMiB: 8192, Harnesses: map[string]api.HarnessStatus{"claude": {Installed: true, Ready: true}}})
	if err != nil {
		t.Fatal(err)
	}
	m := newMachine(t, t.TempDir())
	m.file(m.conf(), fmt.Sprintf("[client]\nserver=%q\n[server]\nnode=false\n", url))
	m.file(m.token(), token)
	agy := filepath.Join(m.env("PATH"), "agy")
	if err := os.WriteFile(agy, []byte("#!/bin/sh\necho 1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(m.home))
	code, body := m.sh("doctor", "--json")
	var report doctorReport
	if err := json.Unmarshal([]byte(body), &report); err != nil {
		t.Fatalf("json: %v %s", err, body)
	}
	if code != exitOK || !report.OK || report.Scope != "remote" || report.Readiness != "ready" || report.Worker.Harness != "claude" {
		t.Fatalf("unexpected remote readiness (%d): %s", code, body)
	}
	for _, finding := range report.Host {
		if finding.Name == "systemd" || finding.Name == "bwrap" || finding.Name == "pasta" {
			t.Fatalf("client should not probe local worker: %+v", finding)
		}
	}
	if strings.Contains(body, "systemd-creds") {
		t.Fatalf("unexpected local AgY credential probe: %s", body)
	}
	code, body = m.sh("doctor", "--strict", "--json")
	var strict doctorReport
	if err := json.Unmarshal([]byte(body), &strict); err != nil {
		t.Fatalf("json: %v %s", err, body)
	}
	if code != exitError || strict.OK || strict.Scope != "remote" ||
		!slices.ContainsFunc(strict.Host, func(f doctorFinding) bool { return f.Name == "bwrap" }) ||
		!slices.ContainsFunc(strict.Harnesses, func(h doctorHarness) bool {
			return h.Name == "agy" && h.Level == runtime.LevelFail && strings.Contains(h.Detail, "systemd-creds")
		}) {
		t.Fatalf("strict mode should require local prerequisites and installed worker logins (%d): %s", code, body)
	}
}

func TestDoctorInvalidConfigJSON(t *testing.T) {
	m := newMachine(t, t.TempDir())
	m.file(m.conf(), "[client]\nserver = 'sentinel")
	code, body := m.sh("doctor", "--json")
	var report doctorReport
	if err := json.Unmarshal([]byte(body), &report); err != nil || code != exitError || report.OK || report.Readiness != "blocked" || strings.Contains(body, "sentinel") {
		t.Fatalf("expected blocked report without config contents, got (%d): %s", code, body)
	}
}
