package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNodeROMountsValidation(t *testing.T) {
	dir := t.TempDir()
	machine := filepath.Join(dir, "machine.toml")
	write := func(body string) error {
		if err := os.WriteFile(machine, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(Options{
			Env: func(k string) string {
				if k == "SWARM_CONFIG" {
					return machine
				}
				return ""
			},
		})
		return err
	}
	if err := write("[node]\nro_mounts = [\"~/.cache/tools\", \"/opt/a:/opt/b\"]\n"); err != nil {
		t.Fatalf("valid ro_mounts rejected: %v", err)
	}
	for _, bad := range []string{
		"[node]\nro_mounts = [\"relative/path\"]\n",
		"[node]\nro_mounts = [\"/abs:rel/target\"]\n",
		"[node]\nro_mounts = [\"\"]\n",
	} {
		if err := write(bad); err == nil {
			t.Errorf("expected validation error for %q", bad)
		}
	}
	if err := write("[node]\nloopback_ports = [9000]\n"); err != nil {
		t.Fatalf("valid loopback_ports rejected: %v", err)
	}
	for _, bad := range []string{
		"[node]\nloopback_ports = [0]\n",
		"[node]\nloopback_ports = [70000]\n",
		"[node]\nbrief_notes = [\"\"]\n",
		"[node]\nbrief_notes = [\"   \"]\n",
		"[node]\nbrief_notes = [\"line1\\nline2\"]\n",
	} {
		if err := write(bad); err == nil {
			t.Errorf("expected validation error for %q", bad)
		}
	}
	if err := write("[node]\nbrief_notes = [\"Local docs CLI on PATH: docs-cli search <query>\"]\n"); err != nil {
		t.Fatalf("valid brief_notes rejected: %v", err)
	}
}
