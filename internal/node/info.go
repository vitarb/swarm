package node

import (
	"bufio"
	"context"
	"maps"
	"os"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/inference"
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
			Models: st.Models, DefaultModel: st.DefaultModel, Aliases: aliases, MaxConcurrent: hcfg.MaxConcurrent,
		}
	}
	// Seed authoritative GPU topology from local-model profiles before applying
	// explicit [node.model] overrides so registration carries topology immediately.
	if topo := inference.DiscoverTopology(n.o.Getenv); len(topo) > 0 {
		info.ModelTopology = topo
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
	setSpeed := func(sel, tier string) {
		if tier == "" || sel == "" {
			return
		}
		if info.ModelSpeedTiers == nil {
			info.ModelSpeedTiers = map[string]string{}
		}
		info.ModelSpeedTiers[sel] = tier
	}
	setTopologyOverride := func(sel string, lim config.ModelLimit) {
		if sel == "" || (!lim.GPUUnconstrained && len(lim.GPUSlots) == 0) {
			return
		}
		if info.ModelTopology == nil {
			info.ModelTopology = map[string]api.ModelTopology{}
		}
		if lim.GPUUnconstrained {
			info.ModelTopology[sel] = api.ModelTopology{Unconstrained: true, Source: "config"}
			return
		}
		var slots []string
		wildcard := false
		for _, raw := range lim.GPUSlots {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			low := strings.ToLower(s)
			if low == "all" || low == "*" {
				wildcard = true
				break
			}
			if !slices.Contains(slots, s) {
				slots = append(slots, s)
			}
		}
		if wildcard {
			info.ModelTopology[sel] = api.ModelTopology{Wildcard: true, Source: "config"}
			return
		}
		slices.Sort(slots)
		info.ModelTopology[sel] = api.ModelTopology{Slots: slots, Source: "config"}
	}
	// Deterministic two-pass application: alias expansions first (sorted), then
	// exact selectors so exact config keys always win over alias-derived metadata.
	sortedSelectors := slices.Sorted(maps.Keys(cfg.Model))
	for _, selector := range sortedSelectors {
		lim := cfg.Model[selector]
		for _, h := range cfg.Harness.All() {
			if target, ok := h.Aliases[selector]; ok {
				setLimit(target, lim.MaxConcurrent)
				setSpeed(target, lim.SpeedTier)
				setTopologyOverride(target, lim)
			}
		}
	}
	for _, selector := range sortedSelectors {
		lim := cfg.Model[selector]
		setLimit(selector, lim.MaxConcurrent)
		setSpeed(selector, lim.SpeedTier)
		setTopologyOverride(selector, lim)
	}
	n.mu.Lock()
	n.topology = maps.Clone(info.ModelTopology)
	n.mu.Unlock()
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
