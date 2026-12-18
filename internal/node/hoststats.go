package node

import (
	"bufio"
	"bytes"
	"math"
	"os"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
)

// hostSampler reads CPU and memory from /proc on the poll goroutine.
// Slower GPU probes run separately.
type hostSampler struct {
	gpu         gpuSampler
	statPath    string
	meminfoPath string
	loadavgPath string
	cores       float64
	now         func() time.Time

	havePrev    bool
	haveSample  bool
	prevTotal   uint64
	prevIdle    uint64
	prevTime    time.Time
	lastCPUUsed float64
}

func newHostSampler() *hostSampler {
	s := &hostSampler{
		gpu:         gpuSampler{request: make(chan struct{}, 1), drm: "/sys/class/drm"},
		statPath:    "/proc/stat",
		meminfoPath: "/proc/meminfo",
		loadavgPath: "/proc/loadavg",
		cores:       float64(goruntime.NumCPU()),
		now:         time.Now,
	}
	s.prime()
	return s
}

func (s *hostSampler) prime() {
	data, err := os.ReadFile(s.statPath)
	if err != nil {
		return
	}
	if total, idle, ok := parseProcStat(data); ok {
		s.havePrev, s.prevTotal, s.prevIdle, s.prevTime = true, total, idle, s.now()
	}
}

// sample reads current whole-host CPU and memory usage. Returns nil if /proc
// memory stats cannot be read.
func (s *hostSampler) sample() *api.HostUsage {
	if s == nil {
		return nil
	}
	memData, err := os.ReadFile(s.meminfoPath)
	if err != nil {
		return nil
	}
	totalMiB, availMiB, ok := parseMemInfo(memData)
	if !ok || totalMiB <= 0 {
		return nil
	}
	usedMiB := max(0, totalMiB-availMiB)
	load1 := 0.0
	if b, err := os.ReadFile(s.loadavgPath); err == nil {
		load1 = parseLoadAvg(b)
	}
	cpuUsed := s.sampleCPU(load1)
	return &api.HostUsage{
		CPUCores:        s.cores,
		CPUUsedCores:    math.Round(cpuUsed*10) / 10,
		Load1:           math.Round(load1*100) / 100,
		MemTotalMiB:     totalMiB,
		MemAvailableMiB: availMiB,
		MemUsedMiB:      usedMiB,
	}
}

func (s *hostSampler) sampleCPU(load1 float64) float64 {
	data, err := os.ReadFile(s.statPath)
	if err != nil {
		return min(load1, s.cores)
	}
	total, idle, ok := parseProcStat(data)
	if !ok {
		return min(load1, s.cores)
	}
	now := s.now()
	if !s.havePrev {
		s.havePrev, s.prevTotal, s.prevIdle, s.prevTime = true, total, idle, now
		s.lastCPUUsed = min(load1, s.cores)
		return s.lastCPUUsed
	}
	// Smooth over bursts of back-to-back kicked polls and the initial startup
	// poll: require at least 500ms between /proc/stat counter deltas so a
	// sub-jiffy window does not report noisy 0% or 100% spikes.
	if now.Sub(s.prevTime) < 500*time.Millisecond {
		if s.haveSample {
			return s.lastCPUUsed
		}
		return min(load1, s.cores)
	}
	if total <= s.prevTotal {
		if s.haveSample {
			return s.lastCPUUsed
		}
		return min(load1, s.cores)
	}
	dTotal := total - s.prevTotal
	var dIdle uint64
	if idle >= s.prevIdle {
		dIdle = idle - s.prevIdle
	}
	s.prevTotal, s.prevIdle, s.prevTime = total, idle, now
	if dIdle > dTotal {
		dIdle = dTotal
	}
	busy := float64(dTotal-dIdle) / float64(dTotal)
	s.lastCPUUsed = busy * s.cores
	s.haveSample = true
	return s.lastCPUUsed
}

// parseProcStat extracts aggregate CPU total and idle+iowait jiffies from
// /proc/stat's first "cpu " line.
func parseProcStat(data []byte) (total, idle uint64, ok bool) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		if len(fields) < 4 {
			return 0, 0, false
		}
		// Linux /proc/stat fields: user nice system idle [iowait irq softirq steal ...]
		// Count up to steal (first 8 fields); guest/guest_nice are already in user/nice.
		limit := min(len(fields), 8)
		var vals [8]uint64
		for i := range limit {
			v, err := strconv.ParseUint(fields[i], 10, 64)
			if err != nil {
				return 0, 0, false
			}
			vals[i] = v
			total += v
		}
		idle = vals[3]
		if limit > 4 {
			idle += vals[4] // iowait
		}
		return total, idle, true
	}
	return 0, 0, false
}

// parseMemInfo extracts MemTotal and MemAvailable (in MiB) from /proc/meminfo,
// falling back to MemFree if MemAvailable is absent.
func parseMemInfo(data []byte) (totalMiB, availMiB int, ok bool) {
	var hasTotal, hasAvail, hasFree bool
	var freeMiB int
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "MemTotal:"):
			if kb, parsed := parseMemKB(line); parsed {
				totalMiB, hasTotal = kb/1024, true
			}
		case strings.HasPrefix(line, "MemAvailable:"):
			if kb, parsed := parseMemKB(line); parsed {
				availMiB, hasAvail = kb/1024, true
			}
		case strings.HasPrefix(line, "MemFree:"):
			if kb, parsed := parseMemKB(line); parsed {
				freeMiB, hasFree = kb/1024, true
			}
		}
	}
	if !hasTotal {
		return 0, 0, false
	}
	if !hasAvail && hasFree {
		availMiB = freeMiB
	}
	availMiB = min(availMiB, totalMiB)
	return totalMiB, availMiB, true
}

func parseMemKB(line string) (int, bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, false
	}
	v, err := strconv.Atoi(fields[1])
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func parseLoadAvg(data []byte) float64 {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}
