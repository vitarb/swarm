package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormatContextTextSeparatesLocalAndCloudModels(t *testing.T) {
	p := contextProbe{
		Available:       true,
		BusyLocalModels: map[string]int{"mistral5-local/mistral5-nano": 2},
		BusyCloudModels: map[string]int{"gpt-6.2-sol": 4},
		BusyModels:      map[string]int{"bare-pi-model": 1},
	}
	got := formatContextText(p)
	for _, want := range []string{
		"busy local models: mistral5-local/mistral5-nano×2",
		"busy cloud models: gpt-6.2-sol×4",
		"busy models: bare-pi-model×1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("formatContextText missing %q:\n%s", want, got)
		}
	}

	// Pure cloud activity must NEVER print "busy local models:".
	cloudOnly := contextProbe{
		Available:       true,
		BusyCloudModels: map[string]int{"gpt-6.2-sol": 3},
	}
	if text := formatContextText(cloudOnly); strings.Contains(text, "busy local models") || !strings.Contains(text, "busy cloud models: gpt-6.2-sol×3") {
		t.Fatalf("cloud-only context mislabeled: %q", text)
	}
}

func TestCLIRejectsConflictingGateAndRunFlags(t *testing.T) {
	var stdout, stderr strings.Builder
	c := &cli{stdout: &stdout, stderr: &stderr, env: func(string) string { return "" }, cwd: t.TempDir()}

	if code := runFlow(c, []string{"implement-accept", "task", "--gate", "--no-gate"}); code != exitUsage || !strings.Contains(stderr.String(), "--gate and --no-gate") {
		t.Fatalf("contradictory gate flags: code=%d stderr=%q", code, stderr.String())
	}

	for name, fn := range map[string]func(*cli, []string) int{
		"update": runUpdate,
		"retry":  runRetry,
		"cancel": runCancel,
		"accept": runAccept,
		"apply":  runApply,
	} {
		stderr.Reset()
		args := []string{"r1/a1", "--run", "r2"}
		if name == "apply" {
			args = []string{"r1/a1", "deadbeef1234", "--run", "r2"}
		}
		if code := fn(c, args); code != exitUsage || !strings.Contains(stderr.String(), "belongs to run") {
			t.Errorf("%s conflicting --run: code=%d stderr=%q", name, code, stderr.String())
		}
	}
}

func TestMCPExecutableReplacementWarning(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "swarm")
	if err := os.WriteFile(bin, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	snap := exeSnapshot{path: bin, info: info}
	if w := snap.replacementWarning(); w != "" {
		t.Fatalf("unreplaced binary warned: %q", w)
	}

	// Atomically replace the binary on disk (new inode).
	tmp := filepath.Join(dir, "swarm.new")
	if err := os.WriteFile(tmp, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, bin); err != nil {
		t.Fatal(err)
	}
	if w := snap.replacementWarning(); !strings.Contains(w, "replaced binary") {
		t.Fatalf("replaced binary warning = %q, want replaced binary notice", w)
	}
}
