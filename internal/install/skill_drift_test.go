package install

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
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
	drifts := CheckSkillDrift(opts)
	if len(drifts) != 1 || drifts[0].Harness != "agy" {
		t.Fatalf("expected 1 agy skill drift, got %+v", drifts)
	}

	// SkillOnly must update SKILL.md without requiring Binary or touching mcp_config.json.
	opts.SkillOnly = true
	if ok := Install(context.Background(), opts); !ok {
		t.Fatalf("Install(SkillOnly) failed: %s", opts.Out.(*bytes.Buffer).String())
	}
	if drifts := CheckSkillDrift(opts); len(drifts) != 0 {
		t.Fatalf("expected zero drift after SkillOnly install, got %+v", drifts)
	}
	gotMCP, err := os.ReadFile(mcpPath)
	if err != nil || string(gotMCP) != sentinelMCP {
		t.Fatalf("SkillOnly mutated mcp_config.json: %q (%v)", string(gotMCP), err)
	}
}
