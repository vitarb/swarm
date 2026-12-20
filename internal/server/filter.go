package server

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// EligibleNodes reports where a default agent could run on the current
// machines, ignoring transient load. Doctor uses the scheduler's own filter.
func EligibleNodes(spec model.RunSpec, views []api.NodeView) (names, reason string) {
	run := model.Run{Spec: spec}
	task := model.Task{Spec: model.ResolveTask(&spec, model.TaskSpec{})}
	nodes := make([]Offer, 0, len(views))
	for _, v := range views {
		nodes = append(nodes, Offer{
			ID: v.ID, Info: v.Info, Inference: v.Inference,
			Live: v.State != api.NodeOffline, Draining: v.State == api.NodeDraining, Updating: v.Updating,
		})
	}
	eligible, why := filter(wantFor(&run, &task, 0, ""), nodes)
	if len(eligible) == 0 {
		return "", why
	}
	ready := slices.DeleteFunc(slices.Clone(eligible), func(n Offer) bool { return n.Updating })
	if len(ready) == 0 {
		return "", "waiting for " + nodeNames(eligible) + " to finish updating"
	}
	w := wantFor(&run, &task, 0, "")
	onlineCands, offlineWhy := assessOnlineCandidates(w, ready)
	if len(onlineCands) == 0 {
		return "", offlineWhy
	}
	return nodeNames(uniqueCandidateNodes(onlineCands)), ""
}

// assessOnlineCandidates filters expanded candidates against confirmed
// api.ModelOffline probes. Models that are ready, sleeping (auto-wakeable),
// loading, unknown, or unprobed remain viable.
func assessOnlineCandidates(w Want, eligible []Offer) ([]candidate, string) {
	allCands := expandCandidates(eligible, w)
	online := slices.DeleteFunc(slices.Clone(allCands), func(c candidate) bool {
		return c.node.concreteModelOffline(w.Harness, c.concrete)
	})
	if len(online) == 0 {
		return nil, offlineModelReason(eligible, w)
	}
	return online, ""
}

// offlineDeclarationWarning returns an actionable warning when every currently
// eligible live node has all candidate models for w confirmed api.ModelOffline.
// Sleeping (auto-wakeable), loading, unknown, and unprobed models never warn.
func offlineDeclarationWarning(w Want, nodes map[model.NodeID]*NodeState, now time.Time, live func(*NodeState) bool) string {
	eligible, _ := filter(w, offers(nodes, now, live))
	if len(eligible) == 0 {
		return ""
	}
	_, offlineWhy := assessOnlineCandidates(w, eligible)
	return offlineWhy
}

// step is one placement criterion. why explains, given the nodes that passed
// every earlier step, why none passes this one; next, when why alone does not
// already say it, says what would work instead, for a refusal at declaration.
type step struct {
	keep func(Offer) bool
	why  func(before []Offer) string
	next func(before []Offer) string
}

// filter returns the nodes that could ever take w, regardless of what they
// hold now, or the reason none can. Pins come first so that their reason is
// the one shown when a pinned node is also offline.
func filter(w Want, nodes []Offer) ([]Offer, string) {
	if len(nodes) == 0 {
		return nil, "no node is registered"
	}
	cand, s, before := sift(w, nodes)
	if s != nil {
		return nil, s.why(before)
	}
	return cand, ""
}

// sift runs the steps in order. It returns the nodes that pass them all, or
// the first step none passes and the nodes that reached it.
func sift(w Want, nodes []Offer) ([]Offer, *step, []Offer) {
	cand := nodes
	for _, s := range steps(w) {
		next := slices.DeleteFunc(slices.Clone(cand), func(n Offer) bool { return !s.keep(n) })
		if len(next) == 0 {
			return nil, &s, cand
		}
		cand = next
	}
	return cand, nil, nil
}

// unrunnable says why no registered node could ever take w, even if every one
// were online, idle and not draining, and what would work instead. It is ""
// when some node could, and when no node is online yet to judge by: the
// server has just started and its own node has not registered.
func unrunnable(w Want, nodes map[model.NodeID]*NodeState, live func(*NodeState) bool) string {
	var all []Offer
	online := false
	for _, n := range sortedNodes(nodes) {
		online = online || live(n)
		all = append(all, Offer{ID: n.ID, Info: n.Info, Inference: n.Inference, Live: true})
	}
	if !online {
		return ""
	}
	_, s, before := sift(w, all)
	if s == nil {
		return ""
	}
	if s.next == nil {
		return s.why(before)
	}
	return s.why(before) + "; " + s.next(before)
}

func steps(w Want) []step {
	conflictingPins := w.Placement.Node != "" && w.Pin != "" && w.Placement.Node != w.Pin
	out := []step{
		{
			keep: func(n Offer) bool { return w.Placement.Node == "" || n.ID == w.Placement.Node },
			why: func([]Offer) string {
				return fmt.Sprintf("pinned to node %s, which is not registered", w.Placement.Node)
			},
			next: func(before []Offer) string {
				return "the machines here are " + nodeNames(before) + " — pin one of them, or none"
			},
		},
		{
			keep: func(n Offer) bool { return w.Pin == "" || n.ID == w.Pin },
			why: func([]Offer) string {
				if conflictingPins {
					return fmt.Sprintf("requested node %s conflicts with deps = bind on node %s", w.Placement.Node, w.Pin)
				}
				return fmt.Sprintf("deps = bind pins the run to node %s, which is not registered", w.Pin)
			},
			next: func([]Offer) string {
				if conflictingPins {
					return `remove the node pin, or set deps = "setup" with a [workspace.setup] command`
				}
				return `run a node on that machine, or set deps = "setup" with a [workspace.setup] command so the run can go anywhere`
			},
		},
		{keep: func(n Offer) bool { return n.Live }, why: every("is offline", "no node is online")},
		{keep: func(n Offer) bool { return !n.Draining }, why: every("is draining", "every node is draining")},
		{
			keep: func(n Offer) bool { return len(n.Info.Problems) == 0 },
			why: func(before []Offer) string {
				if len(before) == 1 {
					return fmt.Sprintf("node %s failed host checks (%s)", before[0].ID, before[0].Info.Problems[0])
				}
				return "all candidate nodes failed host checks (see swarm nodes)"
			},
		},
	}
	if h := w.Harness; h != "" {
		out = append(out,
			step{
				keep: func(n Offer) bool { return n.Info.Harnesses[h].Installed },
				why:  func(before []Offer) string { return harnessReason(h, before, "not installed") },
				next: func(before []Offer) string { return readyElse(before, "install "+h) },
			},
			step{
				keep: func(n Offer) bool { return n.Info.Harnesses[h].Ready },
				why:  func(before []Offer) string { return harnessReason(h, before, "not logged in") },
				next: func(before []Offer) string { return readyElse(before, "log "+h+" in") },
			})
		if ms := w.candidateModels(); len(ms) > 0 {
			out = append(out,
				step{
					keep: func(n Offer) bool {
						for _, m := range ms {
							if _, ok := resolveNodeModel(n, h, m); ok {
								return true
							}
						}
						return false
					},
					why:  func(before []Offer) string { return modelsReason(h, ms, before) },
					next: func([]Offer) string { return "drop the model, or pass one that is advertised" },
				})
		}
	}
	return append(out,
		step{
			keep: func(n Offer) bool { return hasLabels(n, w.Placement.Labels) },
			why:  labelReason(w.Placement.Labels),
			next: func([]Offer) string { return "drop the label, or give a machine that label" },
		},
		step{
			keep: func(n Offer) bool { return w.Res.CPU <= n.Info.CPU },
			why: func(before []Offer) string {
				return fmt.Sprintf("asks for %g CPUs; the largest machine has %g", w.Res.CPU, largest(before, cpuOf))
			},
		},
		step{
			keep: func(n Offer) bool { return w.Res.MemoryMiB <= n.Info.MemoryMiB },
			why: func(before []Offer) string {
				return fmt.Sprintf("asks for %d MiB of memory; the largest machine has %d MiB", w.Res.MemoryMiB, int(largest(before, memOf)))
			},
		})
}

// resolveNodeModel resolves a task's requested model on node n for harness h.
// Returns (canonicalModel, ok). An alias matches only when its target resolves
// cleanly against the harness's advertised inventory. A bare model ID matching
// one advertised "provider/id" canonicalizes to that concrete selector; if it
// matches multiple providers on the same node, it is rejected as ambiguous.
func resolveNodeModel(n Offer, harness, want string) (string, bool) {
	concrete, _, ok := resolveNodeModelDetailed(n, harness, want)
	return concrete, ok
}

func resolveNodeModelDetailed(n Offer, harness, want string) (concrete string, ambiguous []string, ok bool) {
	if harness == "" || want == "" {
		return want, nil, true
	}
	hs := n.Info.Harnesses[harness]
	if target, isAlias := hs.Aliases[want]; isAlias {
		return resolveHarnessModelDetailed(hs.Models, target)
	}
	return resolveHarnessModelDetailed(hs.Models, want)
}

func resolveHarnessModelDetailed(models []string, want string) (concrete string, ambiguous []string, ok bool) {
	if len(models) == 0 {
		return want, nil, true
	}
	if p, _, hasSlash := strings.Cut(want, "/"); hasSlash {
		if slices.Contains(models, want) || slices.Contains(models, p+"/*") {
			return want, nil, true
		}
		return "", nil, false
	}
	if slices.Contains(models, want) {
		return want, nil, true
	}
	var matches []string
	for _, m := range models {
		if strings.HasSuffix(m, "/"+want) && !slices.Contains(matches, m) {
			matches = append(matches, m)
		}
	}
	slices.Sort(matches)
	if len(matches) == 1 {
		return matches[0], nil, true
	}
	if len(matches) > 1 {
		return "", matches, false
	}
	return "", nil, false
}

// harnessHasModel reports whether a node advertising models can unambiguously
// take a task that asks for want.
func harnessHasModel(models []string, want string) bool {
	_, _, ok := resolveHarnessModelDetailed(models, want)
	return ok
}

// modelsReason names the requested model(s) and every distinct model (and valid
// alias) the candidate nodes advertise, so the refusal says what would work.
func modelsReason(h string, ms []string, before []Offer) string {
	seen := map[string]bool{}
	aliases := map[string]bool{}
	ambig := map[string]bool{}
	for _, n := range before {
		hs := n.Info.Harnesses[h]
		for _, s := range hs.Models {
			seen[s] = true
		}
		for a, target := range hs.Aliases {
			if harnessHasModel(hs.Models, target) {
				aliases[a] = true
			}
		}
		for _, want := range ms {
			if _, matches, ok := resolveNodeModelDetailed(n, h, want); !ok && len(matches) > 1 {
				for _, m := range matches {
					ambig[m] = true
				}
			}
		}
	}
	if len(ambig) > 0 && len(ms) == 1 {
		return fmt.Sprintf("model %q on %s is ambiguous (matches %s); pass an explicit provider/model selector",
			ms[0], h, strings.Join(slices.Sorted(maps.Keys(ambig)), ", "))
	}
	adv := slices.Sorted(maps.Keys(seen))
	var msg string
	if len(ms) == 1 {
		msg = fmt.Sprintf("no machine can run %s with model %s; advertised: %s", h, ms[0], strings.Join(adv, ", "))
	} else {
		msg = fmt.Sprintf("no machine can run %s with any of models [%s]; advertised: %s", h, strings.Join(ms, ", "), strings.Join(adv, ", "))
	}
	if len(aliases) > 0 {
		msg += "; aliases: " + strings.Join(slices.Sorted(maps.Keys(aliases)), ", ")
	}
	return msg
}

// harnessReason names each machine and what it lacks, the first few of them.
func harnessReason(h string, before []Offer, lack string) string {
	const shown = 3
	var each []string
	for _, n := range before[:min(len(before), shown)] {
		each = append(each, string(n.ID)+": "+lack)
	}
	if len(before) > shown {
		each = append(each, fmt.Sprintf("and %d more", len(before)-shown))
	}
	return fmt.Sprintf("no machine can run %s (%s)", h, strings.Join(each, ", "))
}

// readyElse lists the harnesses ready on some machine, then the alternative.
func readyElse(before []Offer, or string) string {
	ready := map[string]bool{}
	for _, n := range before {
		for name, st := range n.Info.Harnesses {
			if st.Ready {
				ready[name] = true
			}
		}
	}
	if len(ready) == 0 {
		return "no harness is ready on any machine — " + or
	}
	return "ready here: " + strings.Join(slices.Sorted(maps.Keys(ready)), ", ") + " — pass a harness that is ready, or " + or
}

func cpuOf(n Offer) float64 { return n.Info.CPU }
func memOf(n Offer) float64 { return float64(n.Info.MemoryMiB) }

func largest(nodes []Offer, of func(Offer) float64) float64 {
	var m float64
	for _, n := range nodes {
		m = max(m, of(n))
	}
	return m
}

// every names the node when only one was left, and speaks of all otherwise.
func every(one, all string) func([]Offer) string {
	return func(before []Offer) string {
		if len(before) == 1 {
			return fmt.Sprintf("node %s %s", before[0].ID, one)
		}
		return all
	}
}

func hasLabels(n Offer, want map[string]string) bool {
	for k, v := range want {
		if got, ok := n.Info.Labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// labelReason names the first label no node has, or all of them when each
// exists somewhere but never together.
func labelReason(want map[string]string) func([]Offer) string {
	return func(before []Offer) string {
		keys := slices.Sorted(maps.Keys(want))
		pairs := make([]string, len(keys))
		for i, k := range keys {
			pairs[i] = k + "=" + want[k]
			one := map[string]string{k: want[k]}
			if !slices.ContainsFunc(before, func(n Offer) bool { return hasLabels(n, one) }) {
				return "no machine has label " + pairs[i]
			}
		}
		return "no machine has labels " + strings.Join(pairs, ", ")
	}
}

// updateGrace bounds how long an idle Updating=true worker suppresses the
// scheduler's starvation timer (safely above the 2-minute binary download cap).
const updateGrace = 3 * time.Minute

// offers turns the registered nodes into the scheduler's view at a moment.
func offers(nodes map[model.NodeID]*NodeState, now time.Time, live func(*NodeState) bool) []Offer {
	var out []Offer
	for _, n := range sortedNodes(nodes) {
		stalled := n.Updating && !n.updatingSince.IsZero() && now.Sub(n.updatingSince) >= updateGrace
		out = append(out, Offer{
			ID: n.ID, Info: n.Info, Inference: n.Inference,
			Live: live(n), Draining: n.Draining, Updating: n.Updating, UpdateStalled: stalled,
		})
	}
	return out
}
