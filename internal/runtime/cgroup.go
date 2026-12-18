package runtime

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const cgroupMount = "/sys/fs/cgroup"

// SelfCgroupDir is this process's cgroup v2 directory. Inside a unit that
// is the unit's cgroup, shared by the supervisor, the sandbox and StopPost.
func SelfCgroupDir() (string, error) {
	return cgroupDirFrom("/proc/self/cgroup", cgroupMount)
}

func cgroupDirFrom(procFile, mount string) (string, error) {
	data, err := os.ReadFile(procFile)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(data)) {
		if rel, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			dir := filepath.Join(mount, rel)
			if !isDir(dir) {
				return "", fmt.Errorf("cgroup directory %s missing", dir)
			}
			return dir, nil
		}
	}
	return "", errors.New("no cgroup v2 entry in " + procFile)
}

// Sample is one reading of a cgroup. Zero means not available.
type Sample struct {
	Time          time.Time `json:"t"`
	Point         string    `json:"point,omitempty"`        // "start", "exit", or empty for periodic samples
	CPUUsec       int64     `json:"cpu_usec,omitempty"`     // cumulative
	MemoryBytes   int64     `json:"memory_bytes,omitempty"` // current; never in the exit sample
	PeakBytes     int64     `json:"peak_bytes,omitempty"`
	PIDs          int64     `json:"pids,omitempty"`
	PIDsMaxEvents int64     `json:"pids_max_events,omitempty"` // cumulative cgroup v2 pids.events "max" hits
}

// ReadSample reads cpu.stat, memory.current, memory.peak, pids.current and pids.events.
func ReadSample(dir string) Sample {
	s := Sample{Time: time.Now()}
	s.CPUUsec = keyedValue(filepath.Join(dir, "cpu.stat"), "usage_usec")
	s.MemoryBytes = fileInt(filepath.Join(dir, "memory.current"))
	s.PeakBytes = fileInt(filepath.Join(dir, "memory.peak"))
	s.PIDs = fileInt(filepath.Join(dir, "pids.current"))
	s.PIDsMaxEvents = keyedValue(filepath.Join(dir, "pids.events"), "max")
	return s
}

// Sampler reads a cgroup at start, on an interval, and once at the end.
type Sampler struct {
	stop chan struct{}
	done chan struct{}
}

// StartSampler emits a "start" sample now and one every interval until Stop.
// emit is called from one goroutine at a time.
func StartSampler(dir string, interval time.Duration, emit func(Sample)) *Sampler {
	s := &Sampler{stop: make(chan struct{}), done: make(chan struct{})}
	first := ReadSample(dir)
	first.Point = "start"
	emit(first)
	go func() {
		defer close(s.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				emit(ReadSample(dir))
			case <-s.stop:
				last := ReadSample(dir)
				last.Point = "exit"
				// By now the worker is gone and memory.current shows only the
				// supervisor; cumulative CPU and the peak are the real figures.
				last.MemoryBytes = 0
				emit(last)
				return
			}
		}
	}()
	return s
}

// Stop emits the "exit" sample and returns after it was emitted. Call once.
func (s *Sampler) Stop() {
	close(s.stop)
	<-s.done
}

// OOMKilled reports whether the kernel OOM-killed anything in the cgroup
// (memory.events counts the whole subtree).
func OOMKilled(cgroupDir string) bool {
	return keyedValue(filepath.Join(cgroupDir, "memory.events"), "oom_kill") > 0
}

// ConfirmLimits checks that the unit's memory and pids caps are really in
// force in its cgroup, not just requested: a user manager without delegated
// controllers accepts MemoryMax= and enforces nothing. A zero expectation
// only requires some limit. It also says whether a CPU quota is enforced,
// which is useful to report but not worth failing over.
func ConfirmLimits(cgroupDir string, memoryMiB, pids int) (cpuEnforced bool, err error) {
	mem, err := limitValue(filepath.Join(cgroupDir, "memory.max"))
	if err != nil {
		return false, err
	}
	// systemd rounds MemoryMax= down to the page size.
	if want := int64(memoryMiB) << 20; memoryMiB > 0 && mem > want+4096 {
		return false, fmt.Errorf("memory.max is %d, above the requested %d MiB", mem, memoryMiB)
	}
	p, err := limitValue(filepath.Join(cgroupDir, "pids.max"))
	if err != nil {
		return false, err
	}
	if pids > 0 && p > int64(pids) {
		return false, fmt.Errorf("pids.max is %d, above the requested %d", p, pids)
	}
	if data, err := os.ReadFile(filepath.Join(cgroupDir, "cpu.max")); err == nil {
		quota, _, _ := strings.Cut(strings.TrimSpace(string(data)), " ")
		n, err := strconv.ParseInt(quota, 10, 64)
		cpuEnforced = err == nil && n > 0
	}
	return cpuEnforced, nil
}

func limitValue(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("limit not readable (controller not delegated?): %w", err)
	}
	raw := strings.TrimSpace(string(data))
	if raw == "max" {
		return 0, fmt.Errorf("%s is unlimited", filepath.Base(path))
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s has an invalid value %q", filepath.Base(path), raw)
	}
	return n, nil
}

// SetOOMScoreAdj sets a process's oom_score_adj (-1000..1000). pid 0 is
// this process.
func SetOOMScoreAdj(pid, adj int) error {
	p := "/proc/self/oom_score_adj"
	if pid != 0 {
		p = "/proc/" + strconv.Itoa(pid) + "/oom_score_adj"
	}
	return os.WriteFile(p, []byte(strconv.Itoa(adj)+"\n"), 0)
}

// oomStart serializes StartOOMTarget: the adjustment is process-wide.
var oomStart sync.Mutex

// StartOOMTarget starts cmd so that it and everything it forks carry
// oom_score_adj 1000, making the worker, not the supervisor that shares its
// cgroup, the one the kernel kills when the memory cap is hit. The value is
// raised on this process just around fork, so the child inherits it before
// it can fork anything; setting it on the child after Start would miss
// grandchildren forked in between. Raising is always allowed; lowering back
// to a value this process already had needs no privilege.
func StartOOMTarget(cmd *exec.Cmd) error {
	oomStart.Lock()
	defer oomStart.Unlock()
	old, err := os.ReadFile("/proc/self/oom_score_adj")
	if err != nil {
		return cmd.Start()
	}
	if err := SetOOMScoreAdj(0, 1000); err != nil {
		return cmd.Start()
	}
	err = cmd.Start()
	// If restoring fails both sit at 1000 and the kernel still picks the
	// larger, which is the worker.
	_ = os.WriteFile("/proc/self/oom_score_adj", old, 0)
	return err
}

func fileInt(path string) int64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return n
}

// keyedValue reads "key value" lines (cpu.stat, memory.events).
func keyedValue(path, key string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), " "); ok && k == key {
			n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	return 0
}
