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
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/runtime"
)

func TestDoctorPlacement(t *testing.T) {
	node := func(id model.NodeID) api.NodeView {
		return api.NodeView{ID: id, State: api.NodeReady, Info: api.NodeInfo{
			CPU: 4, MemoryMiB: 8192, Labels: map[string]string{"os": "linux"},
			Harnesses: map[string]api.HarnessStatus{"codex": {Installed: true, Ready: true}},
		}}
	}
	local, remote, broken, other := node("home"), node("worker"), node("broken"), node("other")
	broken.Info.Problems = []string{"no systemd"}
	other.Info.Labels = nil
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != api.RouteNodes.Path {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		json.NewEncoder(w).Encode([]api.NodeView{local, remote, broken, other})
	}))
	defer srv.Close()
	repo, machine := t.TempDir(), filepath.Join(t.TempDir(), "swarm.toml")
	if err := exec.Command("git", "-C", repo, "init", "-q").Run(); err != nil {
		t.Fatal(err)
	}
	write(t, machine, fmt.Sprintf("[client]\nserver = %q\n[node]\nname = \"home\"\n", srv.URL))
	write(t, filepath.Join(repo, "swarm.toml"), "[defaults]\nharness = \"codex\"\n[placement.labels]\nos = \"linux\"\n")
	env := map[string]string{"SWARM_CONFIG": machine}
	c := &cli{cwd: filepath.Join(repo, "src"), env: func(k string) string { return env[k] }}
	if err := os.Mkdir(c.cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := &cli{cwd: t.TempDir(), env: c.env}
	if got := doctorPlacement(t.Context(), outside, true); got != "" {
		t.Errorf("outside a checkout: %s", got)
	}
	if got := doctorPlacement(t.Context(), c, true); got != "deps=none (no bind directories present), eligible nodes for codex: home, worker" {
		t.Errorf("portable placement = %s", got)
	}
	if err := os.Mkdir(filepath.Join(repo, ".venv"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := doctorPlacement(t.Context(), c, true); got != "deps=bind (found .venv, pinned to home), eligible nodes for codex: home" {
		t.Errorf("bound placement = %s", got)
	}
	srv.Close()
	if got := doctorPlacement(t.Context(), c, true); !strings.Contains(got, "server not running") {
		t.Errorf("stopped server = %s", got)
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
		{"warning and absent harness", runtime.LevelOK, runtime.LevelWarn, harness.Status{}, "absent", exitOK},
		{"server failure", runtime.LevelFail, runtime.LevelOK, harness.Status{Installed: true, Ready: true}, runtime.LevelOK, exitError},
		{"host failure", runtime.LevelOK, runtime.LevelFail, harness.Status{Installed: true, Ready: true}, runtime.LevelOK, exitError},
		{"installed harness not ready", runtime.LevelOK, runtime.LevelOK, harness.Status{Installed: true}, runtime.LevelFail, exitError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := doctorFinding{Level: tt.serverLevel, Name: "server"}
			report := newDoctorReport(server, []runtime.Finding{{Level: tt.hostLevel, Name: "systemd"}})
			report.addHarness("claude", tt.status)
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

	const wantText = "server:\n" +
		"  ok   server     not running (starts on first use)\n" +
		"host:\n" +
		"  warn linger     disabled\n" +
		"harnesses:\n" +
		"  ok   claude     2.0 logged in\n" +
		"  fail codex      log in\n" +
		"  -    agy        \n"
	const wantJSON = `{
  "ok": false,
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
      "level": "fail",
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
  ]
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
