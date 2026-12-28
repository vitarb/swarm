package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestGPUDevices(t *testing.T) {
	root := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", root)
	write("nvidia-smi", `#!/bin/sh
echo '0, NVIDIA GeForce RTX 5060 Ti, 0, 16311, 0, 0.00, [N/A], 41.49'
echo '1, NVIDIA Workstation GPU, 42160, 97887, 19, 20.93, 325.00, 38.54'
echo '2, "limited, telemetry", 120, 8192, 101, NaN, +Inf, [Not Supported]'
echo '3, unavailable, N/A, 16384, 0, 15, 150, 50'
echo '4, malformed'
echo '5, invalid, 99999, 4096, 0, 0, 0, 0'`)
	const dev = "card12/device/"
	write(dev+"vendor", "0x1002")
	write(dev+"product_name", "Radeon")
	write(dev+"mem_info_vram_total", "25769803776")
	write(dev+"mem_info_vram_used", "1073741824")
	write(dev+"gpu_busy_percent", "53")
	write(dev+"hwmon/hwmon6/power1_input", "98750000")
	write(dev+"hwmon/hwmon6/power1_cap", "310000000")
	write(dev+"hwmon/hwmon7/temp1_input", "48500")
	write("card12-DP-1/device/mem_info_vram_total", "25769803776")
	write("card12-DP-1/device/mem_info_vram_used", "0")
	write("card13/device/mem_info_vram_total", "25769803776")
	write("card14/device/vendor", "0x8086")
	write("card14/device/mem_info_vram_total", "25769803776")
	write("card14/device/mem_info_vram_used", "0")

	want := []api.GPUUsage{
		{Index: 1, Name: "NVIDIA Workstation GPU", MemUsedMiB: 42160, MemTotalMiB: 97887,
			Utilization: new(19), PowerWatts: new(20.93), PowerLimitWatts: new(325.0), TemperatureC: new(39)},
		{Index: 12, Name: "Radeon", MemUsedMiB: 1024, MemTotalMiB: 24576,
			Utilization: new(53), PowerWatts: new(98.75), PowerLimitWatts: new(310.0), TemperatureC: new(49)},
		{Index: 0, Name: "NVIDIA GeForce RTX 5060 Ti", MemTotalMiB: 16311,
			Utilization: new(0), PowerWatts: new(0.0), TemperatureC: new(41)},
		{Index: 2, Name: "limited, telemetry", MemUsedMiB: 120, MemTotalMiB: 8192},
	}
	s := gpuSampler{drm: root}
	got := s.readGPUs(t.Context())
	if !reflect.DeepEqual(got, want) {
		data, _ := json.Marshal(got)
		t.Fatalf("GPU readings = %s", data)
	}
	write("nvidia-smi", "#!/bin/sh\nexit 1")
	if got := s.readGPUs(t.Context()); !reflect.DeepEqual(got, want[1:2]) {
		t.Fatalf("failed NVIDIA probe lost AMD readings: %+v", got)
	}
	write("nvidia-smi", "#!/bin/sh\n: > \"$0.retried\"\nexit 1")
	if got := s.readGPUs(t.Context()); !reflect.DeepEqual(got, want[1:2]) || exists(filepath.Join(root, "nvidia-smi.retried")) {
		t.Fatalf("AMD poll retried unavailable nvidia-smi: %+v", got)
	}
	s.retryNVIDIA = time.Now().Add(-time.Second)
	retry := time.Now()
	s.readGPUs(t.Context())
	if !exists(filepath.Join(root, "nvidia-smi.retried")) || s.retryNVIDIA.Before(retry.Add(reprobe)) {
		t.Fatal("repeated NVIDIA failures did not back off to host reprobe cadence")
	}
	t.Setenv("PATH", "")
	cpu := gpuSampler{drm: t.TempDir()}
	if got := cpu.readGPUs(t.Context()); len(got) > 0 {
		t.Fatalf("CPU-only host reported GPUs: %+v", got)
	}
}

func TestGPUAMDNames(t *testing.T) {
	root := t.TempDir()
	dev := filepath.Join(root, "card1", "device")
	if err := os.MkdirAll(dev, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dev, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("vendor", "0x1002")
	write("mem_info_vram_total", "21474836480")
	write("mem_info_vram_used", "0")
	write("amdgpu.ids", "# device, revision, product\n1.0.0\n"+
		"744C,\tC8,\tAMD Radeon RX 7900 XTX\n744C,\tCC,\tAMD Radeon RX 7900 XT\n164E,\tD8,\tAMD Radeon 610M")
	s := gpuSampler{drm: root, amdNames: loadAMDNames(filepath.Join(dev, "amdgpu.ids"))}
	check := func(id, revision, want string) {
		t.Helper()
		write("device", id)
		write("revision", revision)
		if got := s.readAMD(); len(got) != 1 || got[0].Name != want {
			t.Fatalf("device %s revision %s: got %+v, want %q", id, revision, got, want)
		}
	}
	check("0x744c", "0xcc", "AMD Radeon RX 7900 XT")
	check("0x744C", "0xCC", "AMD Radeon RX 7900 XT")
	check("0x744c", "0xc8", "AMD Radeon RX 7900 XTX")
	check("0x164e", "0xd8", "AMD Radeon 610M")
	check("0x744c", "0xd8", "AMD GPU")
	s.amdNames = loadAMDNames(filepath.Join(root, "missing.ids"))
	check("0x744c", "0xcc", "AMD GPU")
	write("product_name", "Board name")
	s.amdNames = nil
	check("0x744c", "0xcc", "Board name")
	if s.amdNames != nil {
		t.Fatal("read the optional database despite a sysfs product name")
	}
}

func TestGPUNormalPollFallback(t *testing.T) {
	now := time.Now()
	s := newHostSampler()
	s.gpu.latest.Store(&gpuSample{at: now})
	for range 20 {
		if gpus := s.gpu.sample(now, true, defaultPollSeconds); gpus != nil || len(s.gpu.request) != 0 {
			t.Fatal("CPU-only host requested fast GPU sampling")
		}
	}
	if host := s.sample(); host == nil || host.MemTotalMiB <= 0 || host.CPUCores <= 0 {
		t.Fatalf("normal host reading unavailable: %+v", host)
	}
	s.gpu.sample(now.Add(defaultPollSeconds*time.Second), false, defaultPollSeconds)
	if len(s.gpu.request) != 1 {
		t.Fatal("normal poll missed hardware discovery")
	}
	// Longer negotiated server poll period keeps samples fresh beyond 22s.
	<-s.gpu.request
	s.gpu.latest.Store(&gpuSample{at: now, devices: []api.GPUUsage{{Name: "gpu"}}})
	if gpus := s.gpu.sample(now.Add(30*time.Second), false, 60); len(gpus) != 1 {
		t.Fatalf("custom poll period expired GPU prematurely: %+v", gpus)
	}
}

func TestGPUDrainDuringProbe(t *testing.T) {
	now := time.Now()
	s := newHostSampler()
	s.gpu.latest.Store(&gpuSample{now, []api.GPUUsage{{Name: "busy"}}})
	s.gpu.sample(now, true, defaultPollSeconds)
	if len(s.gpu.request) != 1 {
		t.Fatal("active poll did not request a reading")
	}
	<-s.gpu.request // the active probe is already running when work drains
	for range 10 {
		s.gpu.sample(now, false, defaultPollSeconds)
	}
	if len(s.gpu.request) != 1 {
		t.Fatal("drain during a probe did not queue one final reading")
	}
	<-s.gpu.request
	s.gpu.sample(now, false, defaultPollSeconds)
	if len(s.gpu.request) != 0 {
		t.Fatal("idle polls kept scheduling fast GPU readings")
	}
}

// Keep the first GPU probe blocked while a real poll reports the running
// attempt. Its completion must wake the poll even when the GPU count stays
// constant. Several polls as the attempt drains need just one final sample.
func TestGPUActiveToIdle(t *testing.T) {
	dir := t.TempDir()
	const script = `#!/bin/sh
cd "${0%/*}" || exit 1
if test ! -e probing; then
  : > probing
  while test ! -e ready; do sleep 0.01; done
  busy=87
else
  busy=0
fi
echo "0, loopback, 32, 4096, $busy, [N/A], [N/A], 35"
`
	if err := os.WriteFile(filepath.Join(dir, "nvidia-smi"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	requests := make(chan api.PollRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req api.PollRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		requests <- req
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	client, err := api.New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	n := &Node{id: "gpu", client: client, host: newHostSampler(), kicks: make(chan struct{}, 1)}
	n.host.gpu.drm = dir
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go n.host.gpu.run(ctx, n.kick)
	poll := func() *api.HostUsage {
		t.Helper()
		if _, err := n.poll(ctx, defaultPollSeconds, false); err != nil {
			t.Fatal(err)
		}
		req := <-requests
		if req.Host == nil || req.Host.MemTotalMiB == 0 {
			t.Fatal("GPU probe prevented host reporting")
		}
		wantWait := defaultPollSeconds
		if len(req.Attempts) > 0 && len(req.Host.GPUs) > 0 {
			wantWait = int(gpuInterval / time.Second)
		}
		if req.WaitSeconds != wantWait {
			t.Fatalf("GPU poll requested %ds, want %ds", req.WaitSeconds, wantWait)
		}
		return req.Host
	}
	checkReading := func(want int) {
		t.Helper()
		select {
		case <-n.kicks:
		case <-time.After(2 * gpuInterval):
			t.Fatalf("no poll after GPU utilization changed to %d%%", want)
		}
		host := poll()
		if len(host.GPUs) != 1 || host.GPUs[0].PowerWatts != nil ||
			host.GPUs[0].Utilization == nil || *host.GPUs[0].Utilization != want {
			t.Fatalf("got %+v, want %d%% GPU activity", host.GPUs, want)
		}
	}
	n.attempts = map[model.AttemptID]*attempt{"a": {id: "a"}}
	if host := poll(); len(host.GPUs) != 0 {
		t.Fatalf("unexpected GPU reading before discovery: %+v", host.GPUs)
	}
	eventually(t, "GPU command", func() bool { return exists(filepath.Join(dir, "probing")) })
	if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	checkReading(87)
	n.attempts = nil
	for range 5 {
		poll()
	}
	checkReading(0)
	if len(n.host.gpu.request) != 0 {
		t.Fatal("idle polls queued another GPU reading")
	}
}

// A drain landing while a probe is in flight must not spend the drain wake
// on the stale busy reading it caught. The reading the drain already queued
// publishes post-drain state and wakes the poll instead -- exactly once.
func TestGPUDrainWakesOnFreshSample(t *testing.T) {
	dir := t.TempDir()
	const script = `#!/bin/sh
cd "${0%/*}" || exit 1
if test ! -e probing; then
  : > probing
  while test ! -e release; do sleep 0.01; done
  busy=87
else
  busy=0
fi
echo "0, loopback, 32, 4096, $busy, [N/A], [N/A], 35"
`
	if err := os.WriteFile(filepath.Join(dir, "nvidia-smi"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	s := newHostSampler()
	s.gpu.drm = dir
	now := time.Now()
	s.gpu.latest.Store(&gpuSample{now, []api.GPUUsage{{Name: "busy", Utilization: new(87)}}})
	kicks := make(chan struct{}, 8)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go s.gpu.run(ctx, func() { kicks <- struct{}{} })
	// The active poll's probe blocks on the release file.
	if gpus := s.gpu.sample(now, true, defaultPollSeconds); len(gpus) != 1 {
		t.Fatalf("active poll lost the last reading: %+v", gpus)
	}
	eventually(t, "blocked probe", func() bool { return exists(filepath.Join(dir, "probing")) })
	// Work drains while the busy reading is still in flight.
	s.gpu.sample(now, false, defaultPollSeconds)
	if len(s.gpu.request) != 1 {
		t.Fatal("drain during a probe did not queue one final reading")
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-kicks:
	case <-time.After(4 * gpuInterval):
		t.Fatal("the drain never woke the poll")
	}
	if got := s.gpu.latest.Load(); len(got.devices) != 1 || got.devices[0].Utilization == nil ||
		*got.devices[0].Utilization != 0 {
		t.Fatalf("drain wake carried the in-flight busy reading %+v, want post-drain 0%%", got.devices)
	}
	// Exactly one wake: the idle cadence resumes without further probes.
	for range 5 {
		s.gpu.sample(time.Now(), false, defaultPollSeconds)
	}
	if len(s.gpu.request) != 0 {
		t.Fatal("idle polls queued another GPU reading")
	}
	select {
	case <-kicks:
		t.Fatal("the idle cadence re-woke the poll")
	case <-time.After(gpuInterval):
	}
}

func TestGPUCancelAndExpiry(t *testing.T) {
	dir := t.TempDir()
	cmd := filepath.Join(dir, "nvidia-smi")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\n: > \"$0.started\"\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := newHostSampler()
	s.gpu.drm = dir
	stale := &gpuSample{time.Now().Add(-time.Minute), []api.GPUUsage{{Name: "expired"}}}
	s.gpu.latest.Store(stale)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.gpu.run(ctx, func() { t.Error("cancelled probe published a reading") })
	}()
	if got := s.gpu.sample(time.Now(), true, defaultPollSeconds); len(got) != 0 {
		t.Errorf("stale GPU telemetry: %+v", got)
	}
	eventually(t, "GPU probe", func() bool { return exists(cmd + ".started") })
	cancel()
	select {
	case <-done:
		if s.gpu.latest.Load() != stale {
			t.Error("cancelled probe replaced the last sample")
		}
	case <-time.After(time.Second):
		t.Fatal("GPU probe ignored cancellation")
	}
}

// A stop that failed is resent on long-poll expiry. Regular GPU updates
// must let that outstanding poll complete, even on an otherwise busy node.
func TestGPURefreshPreservesActivePoll(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nvidia-smi"), []byte("#!/bin/sh\necho '0, test, 42, 256, 84, N/A, N/A, 52'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	s := newHostSampler()
	s.gpu.drm = dir
	old := &gpuSample{at: time.Now(), devices: []api.GPUUsage{{Name: "test"}}}
	s.gpu.latest.Store(old)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.gpu.run(ctx, func() { t.Error("periodic reading interrupted the active control poll") })
	}()
	s.gpu.sample(time.Now(), true, defaultPollSeconds)
	eventually(t, "fresh GPU reading", func() bool { return s.gpu.latest.Load() != old })
	cancel()
	<-done
	next := s.gpu.latest.Load()
	if len(next.devices) != 1 || next.devices[0].Utilization == nil || *next.devices[0].Utilization != 84 {
		t.Fatal("GPU reading did not update")
	}
}

// A last reading can land just after the server starts its long poll.
// Don't skip the next heartbeat because the sample is a little younger
// than the configured wait. A model can unload after the last agent exits.
func TestGPUIdleHeartbeatAfterDrain(t *testing.T) {
	s := newHostSampler()
	now := time.Now()
	s.gpu.latest.Store(&gpuSample{now, []api.GPUUsage{{Name: "idle", MemUsedMiB: 36500}}})
	next := now.Add(defaultPollSeconds*time.Second - time.Second)
	s.gpu.sample(next, false, defaultPollSeconds)
	if len(s.gpu.request) == 0 {
		t.Fatal("next idle heartbeat reused pre-unload VRAM without requesting a reading")
	}
	<-s.gpu.request
	s.gpu.latest.Store(&gpuSample{next, []api.GPUUsage{{Name: "idle", MemUsedMiB: 32}}})
	s.gpu.sample(next.Add(time.Millisecond), false, defaultPollSeconds)
	if len(s.gpu.request) != 0 {
		t.Fatal("the response to an idle refresh started a new probe")
	}
}
