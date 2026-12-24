package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSandboxCPUConcurrencyEnvHintsAndCgroupPIDsEvents(t *testing.T) {
	s := Sandbox{
		CPUs: 7.2, // ceil -> 8
		Env:  map[string]string{"PYTHON_CPU_COUNT": "4"},
	}
	env := s.environ(fakeRoot(t))
	for k, want := range map[string]string{
		"GOMAXPROCS":                 "8",
		"OPENBLAS_NUM_THREADS":       "8",
		"MKL_NUM_THREADS":            "8",
		"NUMEXPR_NUM_THREADS":        "8",
		"UV_CONCURRENT_BUILDS":       "8",
		"CMAKE_BUILD_PARALLEL_LEVEL": "8",
		"PYTHON_CPU_COUNT":           "4", // explicit s.Env override wins
	} {
		if got := env[k]; got != want {
			t.Errorf("env[%s] = %q, want %q", k, got, want)
		}
	}

	sDefault := Sandbox{CPUs: 8}
	if got := sDefault.environ(fakeRoot(t))["PYTHON_CPU_COUNT"]; got != "8" {
		t.Errorf("default PYTHON_CPU_COUNT = %q, want 8", got)
	}

	// Verify ReadSample parses cgroup v2 pids.events max counter.
	cg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cg, "pids.current"), []byte("128\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "pids.events"), []byte("max 7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sample := ReadSample(cg)
	if sample.PIDs != 128 || sample.PIDsMaxEvents != 7 {
		t.Fatalf("ReadSample = %+v, want PIDs=128 PIDsMaxEvents=7", sample)
	}
}
