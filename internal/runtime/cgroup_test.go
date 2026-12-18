package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCgroupDirFrom(t *testing.T) {
	mount := t.TempDir()
	unit := filepath.Join(mount, "user.slice/user-1000.slice/user@1000.service/app.slice/swarm-t-a1.service")
	if err := os.MkdirAll(unit, 0o755); err != nil {
		t.Fatal(err)
	}
	proc := filepath.Join(t.TempDir(), "cgroup")
	writeFiles(t, filepath.Dir(proc), map[string]string{"cgroup": "0::/user.slice/user-1000.slice/user@1000.service/app.slice/swarm-t-a1.service\n"})
	if got, err := cgroupDirFrom(proc, mount); err != nil || got != unit {
		t.Fatalf("cgroupDirFrom = %q, %v", got, err)
	}
	writeFiles(t, filepath.Dir(proc), map[string]string{"cgroup": "12:memory:/x\n"})
	if _, err := cgroupDirFrom(proc, mount); err == nil {
		t.Fatal("v1-only file accepted")
	}
	writeFiles(t, filepath.Dir(proc), map[string]string{"cgroup": "0::/gone\n"})
	if _, err := cgroupDirFrom(proc, mount); err == nil {
		t.Fatal("missing directory accepted")
	}
	if _, err := os.Stat(cgroupMount); err != nil {
		t.Skipf("no %s in this environment", cgroupMount)
	}
	if dir, err := SelfCgroupDir(); err != nil || !strings.HasPrefix(dir, cgroupMount) {
		t.Fatalf("SelfCgroupDir on this host = %q, %v", dir, err)
	}
}

func TestReadSampleAndOOM(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"cpu.stat":       "usage_usec 123456\nuser_usec 100000\nsystem_usec 23456\n",
		"memory.current": "1048576\n",
		"memory.peak":    "4194304\n",
		"pids.current":   "7\n",
		"memory.events":  "low 0\nhigh 0\nmax 12\noom 1\noom_kill 0\n",
	})
	s := ReadSample(dir)
	if s.CPUUsec != 123456 || s.MemoryBytes != 1<<20 || s.PeakBytes != 4<<20 || s.PIDs != 7 {
		t.Fatalf("sample %+v", s)
	}
	if OOMKilled(dir) {
		t.Fatal("oom_kill 0 read as killed")
	}
	writeFiles(t, dir, map[string]string{"memory.events": "oom 2\noom_kill 1\noom_group_kill 0\n"})
	if !OOMKilled(dir) {
		t.Fatal("oom_kill 1 not seen")
	}
	empty := t.TempDir()
	if e := ReadSample(empty); OOMKilled(empty) || e.CPUUsec != 0 || e.MemoryBytes != 0 || e.PeakBytes != 0 || e.PIDs != 0 {
		t.Fatalf("missing files must read as nothing: %+v", e)
	}
}

func TestSampler(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"cpu.stat": "usage_usec 5\n", "memory.current": "100\n", "memory.peak": "900\n", "pids.current": "3\n"})
	var mu sync.Mutex
	var got []Sample
	s := StartSampler(dir, 10*time.Millisecond, func(x Sample) {
		mu.Lock()
		got = append(got, x)
		mu.Unlock()
	})
	time.Sleep(60 * time.Millisecond)
	s.Stop()
	mu.Lock()
	defer mu.Unlock()
	if len(got) < 3 {
		t.Fatalf("only %d samples", len(got))
	}
	first, last := got[0], got[len(got)-1]
	if first.Point != "start" || first.MemoryBytes != 100 {
		t.Errorf("start sample %+v", first)
	}
	if got[1].Point != "" {
		t.Errorf("periodic sample %+v", got[1])
	}
	// At exit only cumulative CPU and the peak mean anything.
	if last.Point != "exit" || last.MemoryBytes != 0 || last.PeakBytes != 900 || last.CPUUsec != 5 {
		t.Errorf("exit sample %+v", last)
	}
}

func TestConfirmLimits(t *testing.T) {
	for _, c := range []struct {
		name      string
		files     map[string]string
		mem, pids int
		ok, cpu   bool
	}{
		{"enforced", map[string]string{"memory.max": "268435456\n", "pids.max": "64\n", "cpu.max": "100000 100000\n"}, 256, 64, true, true},
		{"page rounding tolerated", map[string]string{"memory.max": "268439552\n", "pids.max": "64\n", "cpu.max": "max 100000\n"}, 256, 64, true, false},
		{"any limit when none requested", map[string]string{"memory.max": "1\n", "pids.max": "1\n"}, 0, 0, true, false},
		{"memory unlimited", map[string]string{"memory.max": "max\n", "pids.max": "64\n"}, 256, 64, false, false},
		{"memory above request", map[string]string{"memory.max": "536870912\n", "pids.max": "64\n"}, 256, 64, false, false},
		{"pids unlimited", map[string]string{"memory.max": "268435456\n", "pids.max": "max\n"}, 256, 64, false, false},
		{"pids above request", map[string]string{"memory.max": "268435456\n", "pids.max": "65\n"}, 256, 64, false, false},
		{"controller missing", map[string]string{"pids.max": "64\n"}, 256, 64, false, false},
	} {
		dir := t.TempDir()
		writeFiles(t, dir, c.files)
		cpu, err := ConfirmLimits(dir, c.mem, c.pids)
		if (err == nil) != c.ok || cpu != c.cpu {
			t.Errorf("%s: cpu %v err %v", c.name, cpu, err)
		}
	}
}

func TestStartOOMTarget(t *testing.T) {
	own := func() string {
		b, err := os.ReadFile("/proc/self/oom_score_adj")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	before := own()
	cmd := exec.Command("/bin/sh", "-c", "cat /proc/self/oom_score_adj")
	var out strings.Builder
	cmd.Stdout = &out
	if err := StartOOMTarget(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	// cat is a grandchild-to-be at fork time: it must inherit the value too.
	if got := strings.TrimSpace(out.String()); got != "1000" {
		t.Fatalf("child oom_score_adj %s, want 1000", got)
	}
	if after := own(); after != before {
		t.Fatalf("own oom_score_adj %s, was %s", after, before)
	}
}
