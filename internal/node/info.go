package node

import (
	"bufio"
	"context"
	"maps"
	"os"
	goruntime "runtime"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/runtime"
)

// describe is the node's self-description: configured capacity, else what
// the machine has; every harness as its probe sees it; failed host checks.
func (n *Node) describe(ctx context.Context) api.NodeInfo {
	cfg := n.o.Config
	info := api.NodeInfo{
		Protocol: api.ProtocolVersion, Version: n.o.Version, BinarySHA: n.selfSHA, Epoch: n.epoch,
		AutoUpdate: n.o.Update != nil && n.o.Config.AutoUpdate, UpdatedMarker: n.o.Getenv("SWARM_NODE_UPDATED"),
		Labels: maps.Clone(cfg.Labels), OS: goruntime.GOOS, Arch: goruntime.GOARCH,
		CPU: cfg.CPU, MemoryMiB: cfg.MemoryMiB, CPUOvercommit: cfg.CPUOvercommit, MaxTasks: cfg.MaxTasks,
		Priority:  cfg.Priority,
		Harnesses: map[string]api.HarnessStatus{},
	}
	if info.CPU <= 0 {
		info.CPU = float64(goruntime.NumCPU())
	}
	if info.MemoryMiB <= 0 {
		info.MemoryMiB = memoryMiB()
	}
	for _, name := range append([]string{"fake"}, harness.Names...) {
		ad, ok := harness.Get(name, n.o.Getenv)
		if !ok {
			continue
		}
		hcfg := harnessConfig(cfg, name)
		st := ad.Probe(ctx, harness.ProbeOptions{Getenv: n.o.Getenv, Binary: hcfg.Binary})
		var aliases map[string]string
		if len(hcfg.Aliases) > 0 {
			aliases = maps.Clone(hcfg.Aliases)
		}
		info.Harnesses[name] = api.HarnessStatus{
			Installed: st.Installed, Ready: st.Ready, Version: st.Version, Detail: st.Detail,
			Models: st.Models, Aliases: aliases, MaxConcurrent: hcfg.MaxConcurrent,
		}
	}
	setLimit := func(sel string, cap int) {
		if cap <= 0 || sel == "" {
			return
		}
		if info.ModelLimits == nil {
			info.ModelLimits = map[string]int{}
		}
		if cur, ok := info.ModelLimits[sel]; !ok || cap < cur {
			info.ModelLimits[sel] = cap
		}
	}
	for selector, lim := range cfg.Model {
		if lim.MaxConcurrent <= 0 {
			continue
		}
		setLimit(selector, lim.MaxConcurrent)
		// If a node.model cap was keyed by an alias name, apply it to every
		// concrete target that alias resolves to on this node as well.
		for _, h := range cfg.Harness.All() {
			if target, ok := h.Aliases[selector]; ok {
				setLimit(target, lim.MaxConcurrent)
			}
		}
	}
	// Units without a sandbox need none of the host's sandbox tools.
	if !n.o.Unconfined {
		for _, f := range runtime.CheckHost(ctx) {
			if f.Level == runtime.LevelFail {
				info.Problems = append(info.Problems, f.Name+": "+f.Detail)
			}
		}
	}
	return info
}

func harnessConfig(cfg config.Node, name string) config.NodeHarness {
	for h, v := range cfg.Harness.All() {
		if h == name {
			return v
		}
	}
	return config.NodeHarness{}
}

// memoryMiB is MemTotal from /proc/meminfo; 0 when unknown.
func memoryMiB() int {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "MemTotal:"); ok {
			kb, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(rest), " kB"))
			return kb / 1024
		}
	}
	return 0
}
