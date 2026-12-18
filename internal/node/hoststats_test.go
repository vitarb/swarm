package node

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseProcStat(t *testing.T) {
	data := []byte("cpu  1000 200 300 8000 500 0 0 0 10 20\ncpu0 500 100 150 4000 250 0 0 0 5 10\n")
	total, idle, ok := parseProcStat(data)
	if !ok || total != 10000 || idle != 8500 {
		t.Fatalf("got total=%d idle=%d ok=%v, want 10000 8500 true", total, idle, ok)
	}
	if _, _, ok := parseProcStat([]byte("intr 123\n")); ok {
		t.Error("accepted stat without aggregate cpu line")
	}
}

func TestParseMemInfo(t *testing.T) {
	data := []byte("MemTotal:       263226368 kB\nMemFree:        165739520 kB\nMemAvailable:   209886208 kB\n")
	total, avail, ok := parseMemInfo(data)
	if !ok || total != 257057 || avail != 204967 {
		t.Fatalf("got total=%d avail=%d ok=%v, want 257057 204967 true", total, avail, ok)
	}
	// Fallback to MemFree when MemAvailable is absent.
	fallback := []byte("MemTotal:       8388608 kB\nMemFree:        2097152 kB\n")
	total, avail, ok = parseMemInfo(fallback)
	if !ok || total != 8192 || avail != 2048 {
		t.Fatalf("fallback got total=%d avail=%d ok=%v, want 8192 2048 true", total, avail, ok)
	}
}

func TestHostSamplerDeltaAndSmoothing(t *testing.T) {
	dir := t.TempDir()
	stat := filepath.Join(dir, "stat")
	mem := filepath.Join(dir, "meminfo")
	load := filepath.Join(dir, "loadavg")
	write := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(stat, "cpu  1000 0 0 9000 0 0 0 0\n")
	write(mem, "MemTotal: 262144000 kB\nMemAvailable: 209715200 kB\n")
	write(load, "38.40 25.10 12.00 5/1000 999\n")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s := &hostSampler{
		statPath: stat, meminfoPath: mem, loadavgPath: load,
		cores: 128, now: func() time.Time { return now },
	}
	s.prime()

	// Immediate first poll (<500ms after prime) with a single idle jiffy must
	// fall back to load1 rather than emitting a noisy 0.0 spike.
	now = now.Add(5 * time.Millisecond)
	write(stat, "cpu  1000 0 0 9001 0 0 0 0\n")
	u0 := s.sample()
	if u0 == nil || u0.CPUUsedCores != 38.4 {
		t.Fatalf("startup poll cpu = %+v, want load1 fallback 38.4", u0)
	}

	// Advance 5 seconds with 30% busy (3000 busy / 10000 total => 38.4 cores on 128-core box).
	now = now.Add(5 * time.Second)
	write(stat, "cpu  3500 0 500 16000 0 0 0 0\n")
	u := s.sample()
	if u == nil {
		t.Fatal("sample returned nil")
	}
	if u.CPUCores != 128 || u.CPUUsedCores != 38.4 || u.Load1 != 38.4 {
		t.Errorf("cpu = %+v, want 38.4 / 128 (load 38.4)", u)
	}
	if u.MemTotalMiB != 256000 || u.MemAvailableMiB != 204800 || u.MemUsedMiB != 51200 {
		t.Errorf("mem = %+v, want total=256000 avail=204800 used=51200", u)
	}

	// Burst kick 50ms later with unchanged stat keeps previous smooth CPU reading.
	now = now.Add(50 * time.Millisecond)
	u2 := s.sample()
	if u2.CPUUsedCores != 38.4 {
		t.Errorf("burst kick changed smooth CPU to %v, want 38.4", u2.CPUUsedCores)
	}
}
