package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerModelsAndSchedulerValidation(t *testing.T) {
	writeMachine := func(t *testing.T, body string) string {
		t.Helper()
		dir := t.TempDir()
		p := filepath.Join(dir, "swarm.toml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	load := func(t *testing.T, machineFile, projectFile string) (*Config, error) {
		return Load(Options{
			Env: func(k string) string {
				if k == "SWARM_CONFIG" {
					return machineFile
				}
				return ""
			},
			ProjectFile: projectFile,
		})
	}

	// 1. Valid 4-axis local, subscription, and metered profiles + node overrides.
	validPath := writeMachine(t, `
[server.scheduler]
mode = "shadow"
max_wait_seconds = 45
eta_margin = 1.25

[server.models."pi:mistral5-local/mistral5-nano"]
quality_tier = "standard"
speed_tier = "very_fast"
billing = "local"

[server.models."codex:gpt-6.3-astra"]
quality_tier = "apex"
speed_tier = "medium"
billing = "subscription"
cost_tier = "apex"

[server.models."pi:deepseek-api/deepseek-v4"]
quality_tier = "frontier"
speed_tier = "very_fast"
billing = "metered"
cost_tier = "low"
fresh_input = 0.0
output = 0.42
source = "provider-list"
as_of = "2026-12-20"

[node.model."qwen4-local/qwen4-35b"]
speed_tier = "medium"
gpu_slots = ["1"]

[node.model."embed-local/bge"]
gpu_unconstrained = true
`)
	cfg, err := load(t, validPath, "")
	if err != nil {
		t.Fatalf("valid 4-axis config failed: %v", err)
	}
	ds := cfg.Server.Models["pi:deepseek-api/deepseek-v4"]
	if ds.FreshInput == nil || *ds.FreshInput != 0.0 {
		t.Fatalf("expected explicit 0.0 FreshInput pointer, got %v", ds.FreshInput)
	}
	if ds.CacheRead != nil {
		t.Fatalf("expected omitted CacheRead to be nil, got %v", *ds.CacheRead)
	}
	if cfg.Node.Model["qwen4-local/qwen4-35b"].SpeedTier != "medium" {
		t.Fatalf("missing speed_tier on node.model")
	}

	// 2. Empty [server.models."..."] table is rejected.
	emptyPath := writeMachine(t, `[server.models."codex:gpt-6.3-astra"]`+"\n")
	if _, err := load(t, emptyPath, ""); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("expected empty model profile rejection, got: %v", err)
	}

	// 3. USD rates on billing="local" are rejected.
	localRatePath := writeMachine(t, `
[server.models."pi:mistral5-local/mistral5-nano"]
billing = "local"
fresh_input = 0.15
`)
	if _, err := load(t, localRatePath, ""); err == nil || !strings.Contains(err.Error(), "local models") {
		t.Fatalf("expected rejection for USD rate on local model, got: %v", err)
	}

	// 4. Project file cannot set [server.models] or [server.scheduler].
	projDir := t.TempDir()
	projPath := filepath.Join(projDir, "swarm.toml")
	if err := os.WriteFile(projPath, []byte("[server.scheduler]\nmode = \"wait\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := load(t, validPath, projPath); err == nil || !strings.Contains(err.Error(), "machine configuration") {
		t.Fatalf("expected project-layer rejection for server.scheduler, got: %v", err)
	}

	// 5. Contradictory alias-derived speed_tier overrides are rejected.
	conflictPath := writeMachine(t, `
[node.harness.pi.aliases]
a1 = "qwen4-local/qwen4-35b"
a2 = "qwen4-local/qwen4-35b"

[node.model.a1]
speed_tier = "fast"

[node.model.a2]
speed_tier = "slow"
`)
	if _, err := load(t, conflictPath, ""); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("expected contradictory alias override error, got: %v", err)
	}
}
