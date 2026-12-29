package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupJSONDefaultsToPreview(t *testing.T) {
	m := newMachine(t, t.TempDir())
	m.file(m.conf(), fmt.Sprintf("[client]\nserver=%q\n", unusedURL(t)))
	// Setup inspects registrations against the final path. It must not also
	// attach doctor drift warnings from the temporary bootstrap executable.
	m.file(filepath.Join(m.home, ".pi/agent/skills/swarm/SKILL.md"), "<!-- written by `swarm install` -->\nold")
	code, body := m.sh("setup", "--install-binary", "--json", "--harness", "codex")
	var report setupReport
	if err := json.Unmarshal([]byte(body), &report); err != nil || code != exitOK || !report.DryRun || report.Readiness != "preview" || report.Doctor == nil {
		t.Fatalf("expected JSON preview (%d): %s", code, body)
	}
	for _, f := range report.Doctor.Host {
		if strings.HasPrefix(f.Name, "mcp:") || strings.HasPrefix(f.Name, "skill:") {
			t.Fatalf("setup leaked stale doctor warnings: %+v", f)
		}
	}
	for _, path := range []string{".local/bin/swarm", ".codex/config.toml", ".codex/skills/swarm/SKILL.md"} {
		if _, err := os.Lstat(filepath.Join(m.home, path)); !os.IsNotExist(err) {
			t.Fatalf("preview created %s: %v", path, err)
		}
	}
}

func TestSetupHelp(t *testing.T) {
	m := newMachine(t, t.TempDir())
	for _, args := range [][]string{{"help"}, {"doctor", "--help"}} {
		code, text := m.sh(args...)
		if code != exitOK || !strings.Contains(text, "--strict") || !strings.Contains(text, "--json") {
			t.Fatalf("%s omitted doctor flags: %s", args, text)
		}
	}
	code, text := m.sh("setup", "--help")
	if code != exitOK || !strings.Contains(text, "preview") || !strings.Contains(text, "--yes") {
		t.Fatalf("missing preview and apply guidance: %s", text)
	}
}

func TestSetupMCPDiscovery(t *testing.T) {
	m := newMachine(t, t.TempDir())
	// Degrade a real server response to exercise capability checks without
	// maintaining a second tool catalog or starting a daemon.
	previous := mcpStdin
	mcpStdin = strings.NewReader(setupMCPProbe)
	defer func() { mcpStdin = previous }()
	var out, stderr bytes.Buffer
	if code := run([]string{"mcp", "--lead-harness", "pi"}, &out, &stderr, m.env, m.home); code != exitOK {
		t.Fatalf("MCP failed (%d): %s", code, &stderr)
	}
	for _, tt := range []struct{ remove, want string }{
		{"", ""},
		{"protocolVersion", "handshake"},
		{"swarm", "handshake"},
		{"swarm_status", "swarm_status"},
		{"spawn_agent", "spawn_agent"},
		{"spawn_flow", "spawn_flow"},
		{"preview", "preview"},
		{"wait_agents", "wait_agents"},
		{"apply_patch", "apply_patch"},
	} {
		t.Run("omit "+tt.remove, func(t *testing.T) {
			payload := out.String()
			if tt.remove != "" {
				payload = strings.ReplaceAll(payload, `"`+tt.remove+`"`, `"removed"`)
			}
			err := verifySetupMCP([]byte(payload))
			if (tt.want == "" && err != nil) || (tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want))) {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
		})
	}
}
