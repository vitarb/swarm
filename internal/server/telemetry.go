package server

import (
	"math"
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

const (
	maxPhaseSpans      = 64
	maxHostSamples     = 120
	hostSampleInterval = 2 * time.Second
)

// recordPhase appends or extends an ephemeral normalized phase span for an
// active attempt. Spans stay strictly bounded per attempt.
func (rs *runState) recordPhase(id model.AttemptID, phase string, at time.Time) {
	if phase == "" || at.IsZero() {
		return
	}
	if rs.phases == nil {
		rs.phases = map[model.AttemptID][]api.PhaseSpan{}
	}
	spans := rs.phases[id]
	if n := len(spans); n > 0 {
		last := &spans[n-1]
		if at.Before(last.Start) {
			return
		}
		if last.Phase == phase && last.End.IsZero() {
			return
		}
		if last.End.IsZero() {
			last.End = at
		}
	}
	spans = append(spans, api.PhaseSpan{Phase: phase, Start: at})
	if len(spans) > maxPhaseSpans {
		spans = compactPhaseSpans(spans, maxPhaseSpans)
	}
	rs.phases[id] = spans
}

// closePhase closes any open trailing phase span for an attempt.
func (rs *runState) closePhase(id model.AttemptID, at time.Time) {
	if at.IsZero() || len(rs.phases) == 0 {
		return
	}
	spans := rs.phases[id]
	if len(spans) == 0 {
		return
	}
	last := &spans[len(spans)-1]
	if last.End.IsZero() {
		if at.Before(last.Start) {
			at = last.Start
		}
		last.End = at
	}
}

// clonePhases returns an immutable snapshot copy of recorded phase spans.
func (rs *runState) clonePhases() map[model.AttemptID][]api.PhaseSpan {
	if len(rs.phases) == 0 {
		return nil
	}
	out := make(map[model.AttemptID][]api.PhaseSpan, len(rs.phases))
	for id, spans := range rs.phases {
		if len(spans) > 0 {
			out[id] = slices.Clone(spans)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// compactPhaseSpans reduces spans to cap by absorbing the shortest interior
// closed span into its preceding neighbor, then merging adjacent duplicates.
func compactPhaseSpans(spans []api.PhaseSpan, cap int) []api.PhaseSpan {
	for len(spans) > cap && len(spans) > 2 {
		best := 1
		bestDur := spans[1].End.Sub(spans[1].Start)
		for i := 2; i < len(spans)-1; i++ {
			d := spans[i].End.Sub(spans[i].Start)
			if d < bestDur {
				best, bestDur = i, d
			}
		}
		spans[best-1].End = spans[best].End
		spans = slices.Delete(spans, best, best+1)
		if best < len(spans) && spans[best-1].Phase == spans[best].Phase {
			spans[best-1].End = spans[best].End
			spans = slices.Delete(spans, best, best+1)
		}
	}
	return spans
}

// recordHostSample appends a bounded, rate-limited hardware utilization sample
// onto the node's ephemeral ring buffer.
func (n *NodeState) recordHostSample(host *api.HostUsage, busySlots int, now time.Time) {
	if host == nil || now.IsZero() {
		return
	}
	if m := len(n.samples); m > 0 && now.Sub(n.samples[m-1].Time) < hostSampleInterval {
		return
	}
	s := api.HostSample{
		Time:      now,
		CPUPct:    -1,
		MemPct:    -1,
		BusySlots: busySlots,
	}
	if host.CPUCores > 0 {
		s.CPUPct = clampPct(host.CPUUsedCores / host.CPUCores * 100)
	}
	if host.MemTotalMiB > 0 {
		s.MemPct = clampPct(float64(host.MemUsedMiB) / float64(host.MemTotalMiB) * 100)
	}
	for _, g := range host.GPUs {
		s.VRAMUsedMiB += g.MemUsedMiB
		s.VRAMTotalMiB += g.MemTotalMiB
		if g.Utilization != nil {
			pct := clampPct(float64(*g.Utilization))
			if !s.HasGPU || pct > s.GPUPct {
				s.GPUPct = pct
			}
			s.HasGPU = true
		}
	}
	if len(n.samples) >= maxHostSamples {
		copy(n.samples, n.samples[len(n.samples)-maxHostSamples+1:])
		n.samples = n.samples[:maxHostSamples-1]
	}
	n.samples = append(n.samples, s)
}

func clampPct(v float64) int {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	if v >= 100 {
		return 100
	}
	return int(math.Round(v))
}
