// Package scaletest builds synthetic monitor data for browser and terminal tests.
// Rendering tests start with a snapshot like the one returned by the API. They
// need neither thousands of workers nor the cost of replaying their histories.
package scaletest

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

var Now = time.Date(2026, 8, 18, 12, 30, 0, 0, time.UTC)

type Scenario struct {
	Agents     int  // agents per run, excluding checks
	Flat       bool // no parent or track grouping
	AllRunning bool
	Now        time.Time // zero uses Now
}

func (s Scenario) now() time.Time {
	if s.Now.IsZero() {
		return Now
	}
	return s.Now
}

var models = []api.ActiveModel{
	{Harness: "codex", Model: "gpt-5"},
	{Harness: "claude", Model: "sonnet"},
	{Harness: "pi", Model: "local/coder"},
}
var tracks = []string{"indexing", "ranking", "query", "storage", "replication", "analytics", "gateway", "observability"}
var questions = []string{
	"Index archived documents?", "Include alias terms?", "Honor rank overrides?", "Boost recent matches?",
	"Include internal results?", "Merge duplicate hits?", "Weight title matches?", "Ignore case in tags?",
}
var titles = []string{
	"Build the search index", "Stream document ingestion", "Merge posting lists", "Normalize UTF-8 terms",
	"Compact segment metadata", "Deduplicate document IDs", "Repair missing offsets", "Check shard boundaries",
	"Review the migration", "Replay captured queries", "Verify shard coverage", "Check index integrity",
	"Measure cache hit rate", "Tune query planner", "Rebuild statistics", "Compare ranking quality",
	"Verify cold starts", "Bound memory use", "Sample request traces", "Profile tail latency",
	"Rebalance partitions", "Validate index checksum", "Inspect replication lag", "Audit release readiness",
}

func memory(i int) int           { return 260 + i%700 }
func agentID(i int) model.TaskID { return model.TaskID(fmt.Sprintf("agent-%04d", i+1)) }

const nodeSlots = 32

func (s Scenario) nodeCount() int { return max(2, (s.Agents+nodeSlots-1)/nodeSlots) }
func (s Scenario) node(i int) model.NodeID {
	return model.NodeID(fmt.Sprintf("atlas-%02d", i%s.nodeCount()+1))
}

// Each shard has the same slots so scale changes leave existing agent IDs
// and actions stable. Pending and blocked tasks don't have attempts yet.
func (s Scenario) state(slot int) model.TaskState {
	if !s.AllRunning {
		switch slot {
		case 8, 10:
			return model.StateBlocked
		case 9:
			return model.StatePending
		case 11:
			return model.StateFailed
		case 6, 7, 12, 13, 14, 16, 17, 18, 19, 22, 23:
			return model.StateDone
		}
	}
	return model.StateRunning
}

func identity(runIndex int) (model.RunID, string) {
	goal := "Rebuild distributed search"
	if runIndex != 0 {
		goal = fmt.Sprintf("Validate search cluster %02d", runIndex+1)
	}
	return model.RunID(fmt.Sprintf("r-search-%04d", runIndex+1)), goal
}

// View returns an independent snapshot for one zero-based run index.
func (s Scenario) View(runIndex int) *api.RunView {
	now := s.now()
	res := model.Resources{CPU: 1, MemoryMiB: 2048, PIDs: 256, TimeoutSeconds: 1800}
	id, goal := identity(runIndex)
	run := &model.Run{
		ID: id, Created: now.Add(-12 * time.Minute),
		Spec: model.RunSpec{Goal: goal, Repo: "search", Session: "demo", Workspace: model.Workspace{Deps: model.DepsNone},
			Defaults: model.Defaults{Harness: "codex", Resources: res},
			Roles: map[string]model.RoleSpec{
				"owner":  {Description: "Coordinate a shard", MaxChildren: new(6)},
				"worker": {Description: "Implement a change", MaxChildren: new(0)},
			},
			Checks: []model.CheckSpec{{Name: "test", Command: "go test ./...", Required: true, Resources: res}},
			Policy: model.Policy{MaxTasks: max(s.Agents, 1), MaxParallel: max(s.Agents, 1), MaxDepth: 3, MaxAttempts: 2, PendingTimeoutSeconds: 600}},
		Status: model.StatusOpen, Tasks: make(map[model.TaskID]*model.Task, s.Agents), Seq: 1,
	}
	v := &api.RunView{
		Run: run, Version: 1, Live: make(map[model.AttemptID]api.Live),
		Pending: make(map[model.TaskID]string), Phases: make(map[model.AttemptID][]api.PhaseSpan),
	}
	for i := 0; i < s.Agents; i++ {
		slot := i % len(titles)
		shard := i / len(titles)
		id := agentID(i)
		h := models[i%len(models)]
		spec := model.TaskSpec{ID: id, Kind: model.KindAgent, Title: fmt.Sprintf("%s · %02d", titles[slot], shard+1),
			Harness: h.Harness, Model: h.Model,
			Stage: "build", Role: "worker", Resources: res, Prompt: model.Digest(fmt.Sprintf("%064x", i+1))}
		run.Seq++
		t := &model.Task{
			Spec: spec, SpecRev: run.Seq, Declared: run.Created.Add(time.Duration(i) * time.Millisecond),
			State: s.state(slot), By: model.ActorLead, Depth: 1,
		}
		if !s.Flat {
			t.Spec.Track = tracks[shard%len(tracks)]
			// Alternate individual roots, teams and a three-level subtree.
			if slot < 2 {
				t.Spec.Role = "owner"
				t.Spec.MaxChildren = *run.Spec.Roles[t.Spec.Role].MaxChildren
			}
			if slot > 0 && slot < 6 {
				parent := i - slot
				if slot == 2 || slot == 3 {
					parent++
				}
				p := run.Tasks[agentID(parent)]
				t.Spec.Parent = p.Spec.ID
				t.By = model.ActorTask(p.Spec.ID)
				t.Depth = p.Depth + 1
				p.Children = append(p.Children, id)
			}
		}
		run.Tasks[id] = t
		run.Order = append(run.Order, id)
		switch t.State {
		case model.StateBlocked:
			if slot == 8 {
				t.Spec.Hold, t.GateReadySeq = true, t.SpecRev
			} else {
				// One wide fan-out plus a chain between adjacent shards.
				t.Spec.Ref = []model.TaskID{agentID(0), agentID(1)}
				if shard%len(tracks) != 0 {
					t.Spec.Ref = append(t.Spec.Ref, agentID(i-len(titles)))
				}
				t.BlockedOn = t.Spec.Ref
			}
			continue
		case model.StatePending:
			v.Pending[id] = "Waiting for a free slot"
			continue
		}
		start := now.Add(-time.Duration(160+i*47%400) * time.Second)
		if !s.AllRunning && slot == 21 {
			s.attempt(v, t, i, start.Add(-60*time.Second), model.StateFailed)
		}
		s.attempt(v, t, i, start, t.State)
		if !s.AllRunning && slot == 15 {
			run.Seq++
			run.Messages = append(run.Messages, model.Message{
				Seq: run.Seq, Time: now.Add(-time.Minute), MessagePosted: model.MessagePosted{
					ID: fmt.Sprintf("question-%d", i), From: string(id), To: model.AddrLead, Recipients: []string{model.AddrLead}, Kind: model.MsgQuestion,
					Attempt: t.Current().ID, Body: questions[shard%len(questions)],
				},
			})
		}
		if !s.AllRunning && slot == 20 {
			live := v.Live[t.Current().ID]
			live.Stale = true
			v.Live[t.Current().ID] = live
		}
		if t.State == model.StateDone {
			cid := model.TaskID("check.test." + string(id))
			run.Seq++
			check := run.Spec.Checks[0]
			c := &model.Task{
				Spec:    model.TaskSpec{ID: cid, Kind: model.KindCheck, Check: check.Name, From: []model.TaskID{id}, Command: check.Command, Resources: check.Resources},
				SpecRev: run.Seq, By: model.ActorSystem, Depth: 1, State: model.StateDone, Declared: t.Current().Finished,
			}
			if slot == 7 {
				c.State = model.StateFailed
			}
			s.attempt(v, c, i, c.Declared.Add(2*time.Second), c.State)
			run.Order = append(run.Order, cid)
			run.Tasks[cid] = c
		}
	}
	if !s.AllRunning {
		for i := 0; i < s.Agents; i += len(titles) {
			run.Seq++
			run.Messages = append(run.Messages, model.Message{Seq: run.Seq, Time: now.Add(-time.Second),
				MessagePosted: model.MessagePosted{ID: fmt.Sprintf("finding-%d", i), From: string(agentID(i)), To: model.AddrBoard,
					Kind: model.MsgFinding, Attempt: run.Tasks[agentID(i)].Current().ID, Track: run.Tasks[agentID(i)].Spec.Track,
					Body: fmt.Sprintf("Shard %02d has a consistent posting list checksum.", i/len(titles)+1)}})
		}
	}
	// Rebuild the private attempt and message indexes via the same wire
	// round trip as an actual monitor. Do this outside benchmark timing.
	b, err := json.Marshal(run)
	if err != nil {
		panic(err)
	}
	if err = json.Unmarshal(b, run); err != nil {
		panic(err)
	}
	return v
}

func (s Scenario) attempt(v *api.RunView, t *model.Task, i int, start time.Time, state model.TaskState) {
	r := v.Run
	r.Seq++
	id := model.AttemptID(fmt.Sprintf("%s-%d", r.ID, r.Seq))
	a := &model.Attempt{ID: id, N: len(t.Attempts) + 1, Task: t.Spec.ID, SpecRev: t.SpecRev, Cause: model.CauseInitial,
		Created: start.Add(-2 * time.Second), Placed: start.Add(-time.Second), Started: start, Epoch: 1, Node: s.node(i), Phase: model.PhaseRunning}
	if a.N > 1 {
		a.Cause = model.CauseRetry
	}
	t.Attempts = append(t.Attempts, a)
	usage := model.Usage{InputTokens: new(int64(1000 + i*647%9200)), OutputTokens: new(int64(500 + i*107%1900))}
	if !state.Terminal() {
		p := api.Progress{
			Phase: "tool", LastAction: "Edit: " + tracks[(i/len(titles))%len(tracks)] + "/shard.go",
			Turns: 4 + i%19, ToolCalls: 7 + i%38, MemoryMiB: memory(i), PeakMemoryMiB: 1024, CPUSeconds: float64(21 + i%50), Usage: usage}
		v.Live[id] = api.Live{Node: a.Node, Stage: api.StageRunning, Seen: s.now(), Progress: p}
		split := start.Add(20 * time.Second)
		v.Phases[id] = []api.PhaseSpan{{Phase: "thinking", Start: start, End: split}, {Phase: "tool", Start: split}}
		return
	}
	r.Seq++
	a.Phase, a.FinishedSeq = model.PhaseFinished, r.Seq
	duration := time.Duration(15+i%30) * time.Second
	a.Finished = start.Add(duration)
	result := &model.AttemptFinished{Attempt: id, Outcome: model.Outcome(state), Metrics: model.Metrics{DurationMS: duration.Milliseconds()}}
	a.Result = result
	if state == model.StateDone {
		t.Winner = id
	} else {
		result.Error = &model.Failure{Code: "exit", Message: "Shard checksum mismatch"}
	}
	if t.Spec.Kind == model.KindCheck {
		result.Check = &model.CheckResult{Name: "test"}
		if state == model.StateFailed {
			result.Check.Exit = 1
		}
		return
	}
	result.Usage = usage
	if state == model.StateDone && (i%len(titles) == 7 || i%len(titles) == 12) {
		result.Patch = &model.Patch{
			Digest: model.Digest(fmt.Sprintf("%064x", r.Seq)), Commit: model.GitHash(fmt.Sprintf("%040x", r.Seq)),
			Tree: model.GitHash(fmt.Sprintf("%040x", r.Seq+1)), Files: 1, Bytes: 500, Insertions: 31, Deletions: 9,
		}
	}
}

// Summaries models a long run list without building every background run.
// All runs have the same workload but can be mutated independently.
func (s Scenario) Summaries(runs int) []api.RunSummary {
	out := make([]api.RunSummary, runs)
	if runs == 0 {
		return out
	}
	v := s.View(0)
	r := v.Run
	sum := api.RunSummary{
		ID: r.ID, Created: r.Created, Updated: s.now(), Seq: r.Seq, Status: r.Status, Repo: r.Spec.Repo,
		Goal: r.Spec.Goal, Session: r.Spec.Session, Agents: s.Agents,
		AgentStates: map[model.TaskState]int{}, Tasks: map[model.TaskState]int{},
	}
	sum.BoardCount, sum.BoardSeq = r.ActiveBoardSummary()
	for _, id := range r.Order {
		t := r.Tasks[id]
		sum.Tasks[t.State]++
		if r.ReadyGate(t) {
			sum.ReadyGates = append(sum.ReadyGates, string(id))
		}
		if t.Spec.Kind == model.KindAgent {
			sum.AgentStates[t.State]++
			switch api.ClassifyActive(r, t, v.Live) {
			case api.ActivityWaiting, api.ActivityQuestion, api.ActivityReconnecting:
				sum.Waiting++
			}
		}
	}
	if att := r.LeadAttention(); len(att) > 0 {
		sum.Attention = len(att)
		sum.AttentionKind = att[0].Kind
	}
	usage, partial, reported := api.RunUsage(r, v.Live)
	sum.Usage, sum.TokenPartial, sum.TokenReported, sum.Tokens = &usage, partial, reported, usage.Total()
	out[0] = sum
	for i := 1; i < runs; i++ {
		summary := sum
		summary.ID, summary.Goal = identity(i)
		summary.Usage = new(usage)
		summary.Tasks = maps.Clone(sum.Tasks)
		summary.AgentStates = maps.Clone(sum.AgentStates)
		summary.ReadyGates = slices.Clone(sum.ReadyGates)
		out[i] = summary
	}
	return out
}

func (s Scenario) Nodes() []api.NodeView {
	out := make([]api.NodeView, s.nodeCount())
	for i := range out {
		out[i] = api.NodeView{ID: s.node(i), State: api.NodeReady, LastSeen: s.now(),
			Info: api.NodeInfo{CPU: 64, MemoryMiB: 131072, MaxTasks: nodeSlots, CPUOvercommit: 1, OS: "linux", Arch: "amd64", Protocol: api.ProtocolVersion,
				Harnesses: map[string]api.HarnessStatus{
					"pi":     {Installed: true, Ready: true, Models: []string{"local/coder"}},
					"codex":  {Installed: true, Ready: true},
					"claude": {Installed: true, Ready: true},
				}},
			Host: &api.HostUsage{CPUCores: 64, CPUUsedCores: float64(12 + i%43), MemTotalMiB: 131072, MemUsedMiB: 65536, MemAvailableMiB: 65536}}
	}
	for i := range s.Agents {
		slot := i % len(titles)
		if s.state(slot) != model.StateRunning {
			continue
		}
		n := &out[i%len(out)]
		n.Attempts++
		if !s.AllRunning && slot == 15 {
			n.Waiting++
		} else {
			n.ReservedCPU++
			h := models[i%len(models)]
			idx := slices.IndexFunc(n.ActiveModels, func(active api.ActiveModel) bool { return active.Harness == h.Harness })
			if idx < 0 {
				idx = len(n.ActiveModels)
				h.Locality = api.ModelLocality(h.Harness, h.Model, nil)
				n.ActiveModels = append(n.ActiveModels, h)
			}
			n.ActiveModels[idx].Count++
		}
		n.ReservedMiB += 2048
		n.LiveMiB += memory(i)
	}
	return out
}
