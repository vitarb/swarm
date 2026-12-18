package node

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/vitarb/swarm/internal/api"
)

const gpuInterval = 2 * time.Second

type gpuSample struct {
	at      time.Time
	devices []api.GPUUsage
}

// The poll loop requests readings and consumes immutable snapshots. One
// worker handles all requests, even if a driver blocks indefinitely.
type gpuSampler struct {
	latest    atomic.Pointer[gpuSample]
	request   chan struct{}
	active    atomic.Bool
	drainKick atomic.Bool

	drm         string
	retryNVIDIA time.Time            // worker only
	amdNames    map[[2]string]string // PCI device and revision, loaded once by the worker
}

func (s *gpuSampler) sample(now time.Time, active bool, pollSeconds int) []api.GPUUsage {
	if pollSeconds <= 0 {
		pollSeconds = defaultPollSeconds
	}
	pollPeriod := time.Duration(pollSeconds) * time.Second
	last := s.latest.Load()
	drained := s.active.Swap(active) && !active
	if drained {
		s.drainKick.Store(true)
	}
	// Refresh a known GPU on idle heartbeats too, using the server's
	// negotiated poll cadence rather than a hardcoded period.
	if last == nil || now.Sub(last.at) >= pollPeriod ||
		len(last.devices) != 0 && (active || drained || now.Sub(last.at) >= gpuInterval) {
		select {
		case s.request <- struct{}{}:
		default:
		}
	}
	if last == nil || now.Sub(last.at) > pollPeriod+gpuInterval {
		return nil
	}
	return last.devices
}

func (s *gpuSampler) run(ctx context.Context, kick func()) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-s.request:
		}
		start := time.Now()
		// A drain during this probe belongs to the next sample.
		drained := s.drainKick.Swap(false)
		devices := s.readGPUs(ctx)
		if ctx.Err() != nil {
			return
		}
		prev := s.latest.Swap(&gpuSample{start, devices})
		hadGPU := prev != nil && len(prev.devices) > 0
		// Wake a long poll on GPU discovery/loss or on the first post-drain
		// reading; routine idle refreshes ride on the next heartbeat without
		// cancelling in-flight control responses.
		if hadGPU != (len(devices) > 0) || (hadGPU && drained && !s.active.Load()) {
			kick()
		}
		// The one-slot queue coalesces requests during both the read
		// and this cooldown, including a drain while a read is in flight.
		sleep(ctx, time.Until(start.Add(gpuInterval)))
	}
}

func (s *gpuSampler) readGPUs(ctx context.Context) []api.GPUUsage {
	var devices []api.GPUUsage
	if !time.Now().Before(s.retryNVIDIA) {
		probe, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		cmd := exec.CommandContext(probe, "nvidia-smi",
			"--query-gpu=index,name,memory.used,memory.total,utilization.gpu,power.draw,power.limit,temperature.gpu",
			"--format=csv,noheader,nounits")
		cmd.WaitDelay = 250 * time.Millisecond
		if data, err := cmd.Output(); err == nil {
			devices = parseNVIDIA(data)
		}
		cancel()
		// Some hosts have the CLI installed without a compatible driver.
		// Don't spawn it for every AMD reading on those hosts.
		switch {
		case len(devices) > 0:
			s.retryNVIDIA = time.Time{}
		case s.retryNVIDIA.IsZero():
			s.retryNVIDIA = time.Now().Add(defaultPollSeconds * time.Second)
		default:
			s.retryNVIDIA = time.Now().Add(reprobe)
		}
	}
	if ctx.Err() == nil {
		amd := s.readAMD()
		if len(devices) > 0 && len(amd) > 0 {
			used := make(map[int]bool, len(devices)+len(amd))
			nextIdx := 0
			for _, g := range devices {
				used[g.Index] = true
				nextIdx = max(nextIdx, g.Index+1)
			}
			for i := range amd {
				if used[amd[i].Index] {
					for used[nextIdx] {
						nextIdx++
					}
					amd[i].Index = nextIdx
				}
				used[amd[i].Index] = true
			}
		}
		devices = append(devices, amd...)
	}
	// Lead with the largest compute card even when it isn't the display GPU.
	slices.SortStableFunc(devices, func(a, b api.GPUUsage) int {
		return cmp.Or(cmp.Compare(b.MemTotalMiB, a.MemTotalMiB), cmp.Compare(a.Index, b.Index))
	})
	return devices
}

func parseNVIDIA(data []byte) []api.GPUUsage {
	var devices []api.GPUUsage
	r := csv.NewReader(bytes.NewReader(data))
	r.TrimLeadingSpace, r.FieldsPerRecord = true, 8
	for {
		row, err := r.Read()
		if err == io.EOF {
			return devices
		}
		if err != nil {
			continue
		}
		index, idxErr := strconv.Atoi(row[0])
		used, usedErr := strconv.Atoi(row[2])
		total, totalErr := strconv.Atoi(row[3])
		if idxErr != nil || usedErr != nil || totalErr != nil || index < 0 || used < 0 || total <= 0 || used > total {
			continue
		}
		devices = append(devices, api.GPUUsage{
			Index: index, Name: row[1], MemUsedMiB: used, MemTotalMiB: total,
			Utilization: utilization(row[4]), PowerWatts: sensor(row[5], 1),
			PowerLimitWatts: sensor(row[6], 1), TemperatureC: temperature(row[7], 1),
		})
	}
}

// libdrm lists hexadecimal IDs without sysfs's 0x prefix. Different
// revisions of the same device can have different product names.
func loadAMDNames(path string) map[[2]string]string {
	names := make(map[[2]string]string)
	data, _ := os.ReadFile(path)
	for line := range strings.Lines(string(data)) {
		fields := strings.SplitN(line, ",", 3)
		if len(fields) != 3 || strings.HasPrefix(line, "#") {
			continue
		}
		id := "0x" + strings.ToLower(strings.TrimSpace(fields[0]))
		rev := "0x" + strings.ToLower(strings.TrimSpace(fields[1]))
		names[[2]string{id, rev}] = strings.TrimSpace(fields[2])
	}
	return names
}

func (s *gpuSampler) readAMD() []api.GPUUsage {
	var devices []api.GPUUsage
	cards, _ := os.ReadDir(s.drm)
	for _, card := range cards {
		num, ok := strings.CutPrefix(card.Name(), "card")
		index, err := strconv.Atoi(num)
		if !ok || err != nil || index < 0 {
			continue
		}
		dev := filepath.Join(s.drm, card.Name(), "device")
		total, err := strconv.ParseUint(sysfs(dev, "mem_info_vram_total"), 10, 64)
		if err != nil || total < 1<<20 {
			continue
		}
		if vendor := sysfs(dev, "vendor"); vendor != "" && vendor != "0x1002" {
			continue
		}
		used, err := strconv.ParseUint(sysfs(dev, "mem_info_vram_used"), 10, 64)
		if err != nil || used > total {
			continue
		}
		name := sysfs(dev, "product_name")
		if name == "" {
			if s.amdNames == nil {
				s.amdNames = loadAMDNames("/usr/share/libdrm/amdgpu.ids")
			}
			name = s.amdNames[[2]string{strings.ToLower(sysfs(dev, "device")), strings.ToLower(sysfs(dev, "revision"))}]
		}
		g := api.GPUUsage{
			Index: index, Name: cmp.Or(name, "AMD GPU"),
			MemUsedMiB: int(used >> 20), MemTotalMiB: int(total >> 20),
			Utilization: utilization(sysfs(dev, "gpu_busy_percent")),
		}
		hwmons, _ := filepath.Glob(filepath.Join(dev, "hwmon", "hwmon*"))
		for _, hw := range hwmons {
			g.TemperatureC = cmp.Or(g.TemperatureC, temperature(sysfs(hw, "temp2_input", "temp1_input"), 1e3))
			g.PowerWatts = cmp.Or(g.PowerWatts, sensor(sysfs(hw, "power1_average", "power1_input"), 1e6))
			g.PowerLimitWatts = cmp.Or(g.PowerLimitWatts, sensor(sysfs(hw, "power1_cap"), 1e6))
		}
		devices = append(devices, g)
	}
	return devices
}

func sysfs(dir string, names ...string) string {
	for _, name := range names {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	return ""
}

func sensor(raw string, divisor float64) *float64 {
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return new(v / divisor)
}

func utilization(raw string) *int {
	if v := sensor(raw, 1); v != nil && *v <= 100 {
		return new(int(math.Round(*v)))
	}
	return nil
}

func temperature(raw string, divisor float64) *int {
	if v := sensor(raw, divisor); v != nil && *v < math.MaxInt {
		return new(int(math.Round(*v)))
	}
	return nil
}
