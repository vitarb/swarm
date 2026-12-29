package server

import (
	"fmt"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
)

// ResolveWorker is advisory. Declare makes the decision under the same lock
// as the first task that inherits the default, including for a shared run.
func (e *Engine) ResolveWorker(req api.WorkerRequest) (api.WorkerChoice, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if req.Run != "" {
		rs := e.runs[req.Run]
		if rs == nil {
			return api.WorkerChoice{}, notFound("no run %q", req.Run)
		}
		req.Spec = rs.run.Spec
	}
	return e.workerChoice(req.Spec, req.LeadHarness, req.Tasks), nil
}

// All unpinned tasks must be placeable with the same harness. They may
// use different nodes. Ignore transient occupancy, just like doctor.
func workerNodes(spec model.RunSpec, tasks []model.TaskSpec, nodes []Offer) ([]string, string) {
	run := model.Run{Spec: spec}
	var names []string
	for _, raw := range tasks {
		task := model.ResolveTask(&spec, raw)
		w := wantForSpec(&run, &task)
		eligible, why := filter(w, nodes)
		if len(eligible) == 0 {
			return nil, why
		}
		ready := slices.DeleteFunc(slices.Clone(eligible), func(n Offer) bool { return n.Updating })
		if len(ready) == 0 {
			return nil, "waiting for " + nodeNames(eligible) + " to finish updating"
		}
		candidates, why := assessOnlineCandidates(w, ready)
		if len(candidates) == 0 {
			return nil, why
		}
		for _, n := range uniqueCandidateNodes(candidates) {
			names = append(names, string(n.ID))
		}
	}
	slices.Sort(names)
	return slices.Compact(names), ""
}

func (e *Engine) workerChoice(spec model.RunSpec, lead string, tasks []model.TaskSpec) api.WorkerChoice {
	now, lease := e.now(), e.cfg.timing().Lease
	nodes := offers(e.nodes, now, func(n *NodeState) bool { return n.Live(now, lease) })
	if len(tasks) == 0 {
		tasks = []model.TaskSpec{{}}
	}
	d := spec.Defaults
	var choice api.WorkerChoice
	byHarness := map[string][]string{}
	reasons := map[string]string{}
	for h := range (config.ByHarness[struct{}]{}).All() {
		spec.Defaults.Harness = h
		names, why := workerNodes(spec, tasks, nodes)
		if why != "" {
			reasons[h] = why
			continue
		}
		choice.Eligible = append(choice.Eligible, h)
		byHarness[h] = names
	}
	switch {
	case d.Harness != "" && d.Harness != model.AutoHarness:
		choice.Harness = d.Harness
		choice.Reason = "configured default"
		if d.HarnessReason != "" {
			choice.Reason = "frozen for this run (" + d.HarnessReason + ")"
		}
		choice.Problem = reasons[d.Harness]
	case len(choice.Eligible) == 0:
		choice.Waiting = len(nodes) == 0
		choice.Problem = "no eligible worker harness"
		if !slices.ContainsFunc(nodes, func(n Offer) bool { return n.Live }) {
			choice.Problem += ": no node is online"
		} else {
			var why []string
			for h := range (config.ByHarness[struct{}]{}).All() {
				why = append(why, h+": "+reasons[h])
			}
			choice.Problem += " (" + strings.Join(why, "; ") + ")"
		}
		choice.Problem += "; check swarm doctor and swarm nodes, or specify a harness explicitly"
	case slices.Contains(choice.Eligible, lead):
		choice.Harness, choice.Reason = lead, "matches the assistant that requested the worker"
	default:
		if !spec.Workspace.Scratch {
			choice.Harness = e.recentHarness(spec.RepoKey, choice.Eligible)
		}
		switch {
		case choice.Harness != "":
			choice.Reason = "last successful explicit choice in this repository"
		case len(choice.Eligible) == 1:
			choice.Harness, choice.Reason = choice.Eligible[0], "only eligible worker"
		default:
			choice.Problem = fmt.Sprintf("multiple eligible worker harnesses (%s); choose a harness (--harness %[2]s on spawn or flow, MCP harness: %[2]q), use a configured role, or set harness = %[2]q under [defaults] in swarm.toml", strings.Join(choice.Eligible, ", "), choice.Eligible[0])
		}
	}
	choice.Nodes = byHarness[choice.Harness]
	return choice
}

// resolveBatchDefault computes a single choice for the entire declaration.
// Existing idempotency keys, pinned tasks and checks don't need a default.
func (e *Engine) resolveBatchDefault(rs *runState, parent model.TaskID, req api.DeclareRequest) (api.WorkerChoice, error) {
	run := rs.run
	if run.Spec.Defaults.Harness != model.AutoHarness {
		return api.WorkerChoice{}, nil
	}
	var tasks []model.TaskSpec
	for i, t := range req.Tasks {
		if key := declareKey(req.Key, i); key != "" && rs.keys[key] != 0 {
			continue
		}
		raw := model.TaskSpec{Kind: t.Kind, Harness: t.Harness, Role: t.Role, Model: t.Model, Resources: t.Resources, Placement: t.Placement}
		if p := run.Tasks[parent]; p != nil {
			raw = model.ApplyChildDefaults(&p.Spec, raw)
		}
		if run.Spec.NeedsWorker(raw) {
			tasks = append(tasks, raw)
		}
	}
	if len(tasks) == 0 {
		return api.WorkerChoice{}, nil
	}
	lead := req.LeadHarness
	if parent != "" {
		lead = ""
	}
	c := e.workerChoice(run.Spec, lead, tasks)
	if c.Problem != "" {
		return c, invalidf("%s", c.Problem)
	}
	return c, nil
}

// Clearing a pin or moving to an unpinned role can be the first use too.
func (e *Engine) resolveEditedDefault(run *model.Run, lead string, spec *model.TaskSpec) (string, error) {
	if spec.Harness != model.AutoHarness {
		return "", nil
	}
	if spec.HarnessExplicit || run.Spec.Defaults.Harness != model.AutoHarness {
		return "", invalidf("auto is only valid for defaults.harness")
	}
	spec.Harness = ""
	if spec.Parent != "" {
		lead = ""
	}
	c := e.workerChoice(run.Spec, lead, []model.TaskSpec{*spec})
	if c.Problem != "" {
		return "", invalidf("%s", c.Problem)
	}
	spec.Harness = c.Harness
	*spec = model.ResolveTaskWith(&run.Spec, *spec, model.ResolveOptions{ReadOnly: &spec.ReadOnly, MaxChildren: &spec.MaxChildren})
	return c.Reason, nil
}
