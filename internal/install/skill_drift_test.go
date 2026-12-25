package install

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestCheckSkillDriftAndSkillOnlyInstall(t *testing.T) {
	home := t.TempDir()
	agyDir := filepath.Join(home, ".gemini", "config")
	skillPath := filepath.Join(agyDir, "skills", "swarm", "SKILL.md")
	mcpPath := filepath.Join(agyDir, "mcp_config.json")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Simulate an outdated managed SKILL.md alongside a custom mcp_config.json.
	oldManaged := "---\nname: swarm\n---\n\n<!-- written by `swarm install`; `swarm uninstall` removes it -->\nold content\n"
	if err := os.WriteFile(skillPath, []byte(oldManaged), 0o644); err != nil {
		t.Fatal(err)
	}
	sentinelMCP := `{"sentinel": true}`
	if err := os.WriteFile(mcpPath, []byte(sentinelMCP), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		Getenv: func(string) string { return "" },
		Home:   home,
		Only:   []string{"agy"},
		Out:    &bytes.Buffer{},
	}
	drifts := CheckDrift(opts)
	if len(drifts) != 1 || drifts[0].Harness != "agy" || drifts[0].Skill == "" || drifts[0].MCP != "" {
		t.Fatalf("expected 1 agy skill drift, got %+v", drifts)
	}

	// SkillOnly must update SKILL.md without requiring Binary or touching mcp_config.json.
	opts.SkillOnly = true
	if ok := Install(context.Background(), opts); !ok {
		t.Fatalf("Install(SkillOnly) failed: %s", opts.Out.(*bytes.Buffer).String())
	}
	if drifts := CheckDrift(opts); len(drifts) != 0 {
		t.Fatalf("expected zero drift after SkillOnly install, got %+v", drifts)
	}
	gotMCP, err := os.ReadFile(mcpPath)
	if err != nil || string(gotMCP) != sentinelMCP {
		t.Fatalf("SkillOnly mutated mcp_config.json: %q (%v)", string(gotMCP), err)
	}
}

func TestManagedMCPDrift(t *testing.T) {
	host := regexp.MustCompile(`,\s*"--lead-harness",\s*"[^"]+"`)
	for h, path := range map[string]string{
		"claude":   "custom/.claude.json",
		"codex":    ".codex/config.toml",
		"agy":      ".gemini/config/mcp_config.json",
		"pi":       ".pi/agent/mcp.json",
		"opencode": ".config/opencode/opencode.json",
	} {
		t.Run(h, func(t *testing.T) {
			r := newRig(t)
			r.vars["CLAUDE_CONFIG_DIR"] = r.path("custom")
			r.bins = []string{"claude"}
			if out, ok := r.install(only(h)); !ok {
				t.Fatal(out)
			}
			fresh := r.read(path)
			check := func(want string) {
				t.Helper()
				calls, body := len(r.calls), r.read(path)
				got := CheckDrift(r.opts())
				if len(r.calls) != calls || r.read(path) != body {
					t.Fatal("doctor changed the registration or ran a command")
				}
				if want == "" && len(got) == 0 {
					return
				}
				if want == "" || len(got) != 1 || got[0].Harness != h || got[0].Skill != "" || !strings.Contains(got[0].MCP, want) {
					t.Fatalf("drift=%+v, want %q", got, want)
				}
			}
			check("")
			r.write(path, strings.Replace(fresh, testBinary, "/previous/swarm", 1))
			check("executable")
			r.write(path, host.ReplaceAllString(fresh, `, "--lead-harness", "other"`))
			check("--lead-harness " + h)
			r.write(path, host.ReplaceAllString(fresh, ""))
			check("--lead-harness " + h)
			if out, ok := r.install(only(h)); !ok {
				t.Fatal(out)
			}
			check("")
		})
	}
}

func TestMCPDriftSkipsManualEntriesAndEquivalentPaths(t *testing.T) {
	r := newRig(t)
	r.write("bin/swarm", "")
	if err := os.Symlink(r.path("bin/swarm"), r.path("alias")); err != nil {
		t.Fatal(err)
	}
	if out, ok := r.install(only("codex", "pi"), binary(r.path("bin/swarm"))); !ok {
		t.Fatal(out)
	}
	opts := r.opts(binary(r.path("alias")))
	if got := CheckDrift(opts); len(got) != 0 {
		t.Fatalf("symlink: %+v", got)
	}
	r.write(".codex/config.toml", "[mcp_servers.swarm]\ncommand=\"/custom/swarm\"\nargs=[\"mcp\"]\n")
	for _, body := range []string{
		"{}", "{malformed",
		`{"mcpServers":{"swarm":{"command":"/custom/swarm","args":["mcp","--dir","/repo"],"exposure":"direct"}}}`,
		`{"mcpServers":{"swarm":{"command":"/custom/swarm","args":["mcp"],"exposure":"direct","env":{"HOME":"/custom"}}}}`,
	} {
		r.write(".pi/agent/mcp.json", body)
		if got := CheckDrift(opts); len(got) != 0 {
			t.Fatalf("manual config: %+v", got)
		}
	}
	r.write(".pi/agent/skills/swarm/SKILL.md", "manual skill")
	r.write(".pi/agent/mcp.json", `{"mcpServers":{"swarm":{"command":"/custom/swarm","args":["mcp"],"exposure":"direct"}}}`)
	if got := CheckDrift(opts); len(got) != 0 {
		t.Fatalf("manual skill: %+v", got)
	}
}
