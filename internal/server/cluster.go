package server

import (
	"cmp"
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// NodeState is what the server knows about a registered node. The engine
// owns one per node; Decide and Place only read it.
type NodeState struct {
	ID            model.NodeID
	Info          api.NodeInfo // Info.Epoch is the node agent's current epoch
	LastSeen      time.Time    // last registration or poll
	Draining      bool
	Updating      bool      // node is soft-draining to install the server's binary
	updatingSince time.Time // when Updating was set true, to bound idle update grace
	Restored      bool      // known for declarations, offline until Register

	// Reported is set once the node has polled at its current epoch; until
	// then Held says nothing about what it holds. reconnecting is set after
	// lease expiry or worker/server restart until the node delivers a fresh poll.
	Reported     bool
	reconnecting bool
	wasLive      bool                                  // last published liveness state, to refresh snapshots on lease expiry/reconnect
	lastPollSeq  uint64                                // monotonic per-epoch sequence fencing delayed polls
	Held         map[model.AttemptID]api.AttemptReport // the latest report
	Acked        map[model.AttemptID]bool              // reported at least once at this epoch
	Host         *api.HostUsage                        // latest whole-host reading
	samples      []api.HostSample                      // bounded ephemeral host readings for timeline correlation
	Inference    []api.InferenceModel                  // live model availability, never persisted
}

// cloneHost keeps the engine's snapshot independent of both the poll request
// and each returned node view.
func cloneHost(host *api.HostUsage) *api.HostUsage {
	if host == nil {
		return nil
	}
	h := *host
	h.GPUs = slices.Clone(host.GPUs)
	for i := range h.GPUs {
		g := &h.GPUs[i]
		g.Utilization = cloneSensor(g.Utilization)
		g.TemperatureC = cloneSensor(g.TemperatureC)
		g.PowerWatts = cloneSensor(g.PowerWatts)
		g.PowerLimitWatts = cloneSensor(g.PowerLimitWatts)
	}
	return &h
}

func cloneSensor[T int | float64](v *T) *T {
	if v == nil {
		return nil
	}
	return new(*v)
}

// Live reports whether a node has registered and its lease is current.
func (n *NodeState) Live(now time.Time, lease time.Duration) bool {
	return !n.Restored && !now.After(n.LastSeen.Add(lease))
}

// report returns what the node last said about an attempt. Nil-safe.
func (n *NodeState) report(id model.AttemptID) (api.AttemptReport, bool) {
	if n == nil || !n.Reported {
		return api.AttemptReport{}, false
	}
	r, ok := n.Held[id]
	return r, ok
}

type Timing struct {
	Lease, PlacedTimeout, LostTimeout time.Duration
}

// Cluster is everything outside one run that Decide needs. Holdings and Queue
// cover every run when placement is needed. Decide recomputes its own
// run's entries and ignores the ones listed here.
type Cluster struct {
	Nodes         map[model.NodeID]*NodeState
	Holdings      []Holding
	Queue         []Want
	Leases        []api.Lease
	MaxConcurrent map[string]int
	Timing        Timing
	// Since is when the server started. Timeouts never count time before it,
	// because the server cannot judge what happened while it was down.
	Since time.Time
	// Starved is since when each created attempt has been starved without a
	// break, as the engine remembers it from earlier decisions. It is kept in
	// memory only: the unschedulable event records the decision, and after a
	// restart the clock starts again.
	Starved map[model.AttemptID]time.Time
	// LastProgress retains cumulative telemetry for active/lost attempts
	// independently of node presence so synthetic failures preserve partial usage.
	LastProgress map[model.AttemptID]api.Progress
	// Policy holds the active immutable server operational policy snapshot.
	Policy PolicySnapshot
	// Telemetry holds an immutable pre-aggregated observation snapshot for ETA
	// scoring (shadow, rank_fit, or wait). Nil disables ETA scoring.
	Telemetry *etaTelemetry
}

// Holding is an attempt that occupies a node.
type Holding struct {
	Run           model.RunID
	Attempt       model.AttemptID
	Node          model.NodeID
	Harness       string // empty for checks: they take no harness slot
	Model         string // empty for checks or default model
	Res           model.Resources
	Waiting       bool      // reported as waiting: holds memory only (and local GPU affinity)
	Placed        time.Time // when this attempt was placed
	Started       time.Time // when this attempt began executing
	WorkloadClass string    // pre-scheduling workload classification
}

// Want is a created attempt waiting for a node.
type Want struct {
	Run           model.RunID
	Task          model.TaskID
	Attempt       model.AttemptID
	Declared      time.Time // the task's declaration: older goes first
	Created       time.Time // this attempt's creation time (used for voluntary wait age, clamped by Cluster.Since)
	Order         int       // declaration index within the run, to break ties
	Harness       string    // empty for checks
	Model         string    // the task's single model request, empty for harness default or Models
	Models        []string  // ordered model preference list (mutually exclusive with Model)
	Res           model.Resources
	Placement     model.Placement
	Pin           model.NodeID          // origin node when the run uses deps = bind
	Near          model.NodeID          // node of the first from predecessor's winning attempt
	Avoid         map[model.NodeID]bool // nodes where an earlier attempt was lost or failed with infra error; used only when no other node could take it
	MaxParallel   int                   // the run's policy.max_parallel
	Dependents    int                   // count of non-terminal tasks in the same run that transitively depend on this task
	WorkloadClass string                // pre-scheduling workload class (code_leaf, review_ro, accept, ...)
	TimeoutClass  string                // pre-scheduling timeout bucket (short, medium, long, extended)
}

// NewCluster assembles the view Decide takes from every run and node.
func NewCluster(runs []*model.Run, nodes map[model.NodeID]*NodeState, cfg Config, since, now time.Time) *Cluster {
	cl := &Cluster{Nodes: nodes, MaxConcurrent: cfg.MaxConcurrent, Timing: cfg.timing(), Since: since}
	for _, r := range runs {
		cl.Holdings = append(cl.Holdings, cl.holdings(r, now)...)
		cl.Queue = append(cl.Queue, wants(r)...)
	}
	return cl
}

// holdings lists the run's attempts that occupy a node. A lost attempt counts
// only while a live node reports it. An expired report would otherwise
// keep the run or harness slot needed by its own replacement.
func (cl *Cluster) holdings(run *model.Run, now time.Time) []Holding {
	var out []Holding
	for _, id := range run.Order {
		t := run.Tasks[id]
		for _, a := range t.Attempts {
			if a.Phase != model.PhasePlaced && a.Phase != model.PhaseRunning {
				continue
			}
			node := cl.Nodes[a.Node]
			live := node != nil && node.Live(now, cl.Timing.Lease)
			rep, reported := node.report(a.ID)
			if a.Lost != nil && (!reported || !live) {
				continue
			}
			spec := t.SpecAt(a.SpecRev)
			modelName := modelOf(&spec)
			if spec.Kind == model.KindAgent {
				modelName = a.ResolvedModel(spec)
			}
			out = append(out, Holding{
				Run: run.ID, Attempt: a.ID, Node: a.Node, Harness: harnessOf(&spec), Model: modelName,
				Res: spec.Resources, Waiting: live && reported && rep.Waiting,
				Placed: a.Placed, Started: a.Started,
				WorkloadClass: classifyWorkload(spec, run.Spec.Workspace.Scratch),
			})
		}
	}
	return out
}

func queued(t *model.Task) bool {
	a := t.Current()
	return t.State == model.StatePending && a != nil && a.Phase == model.PhaseCreated
}

// hasQueuedAttempt checks placement eligibility without building dependency
// counts or scheduler inputs for a run that has nothing to place.
func hasQueuedAttempt(run *model.Run) bool {
	return run.Status == model.StatusOpen && slices.ContainsFunc(run.Order, func(id model.TaskID) bool {
		return queued(run.Tasks[id])
	})
}

// wants lists the run's created attempts that may still be placed.
func wants(run *model.Run) []Want {
	if !hasQueuedAttempt(run) {
		return nil
	}
	deps := downstreamDependentCounts(run)
	var out []Want
	for i, id := range run.Order {
		t := run.Tasks[id]
		if !queued(t) {
			continue
		}
		w := wantFor(run, t, i, t.Current().ID)
		w.Dependents = deps[id]
		out = append(out, w)
	}
	return out
}

// downstreamDependentCounts counts, for each task in run, how many distinct
// non-terminal tasks in the same run transitively depend on it via From, Ref,
// or OptionalRef. Ready tasks with more downstream dependents are placed ahead
// of leaf tasks within the same declaration batch to protect the critical path.
func downstreamDependentCounts(run *model.Run) map[model.TaskID]int {
	rev := map[model.TaskID][]model.TaskID{}
	for _, id := range run.Order {
		t := run.Tasks[id]
		if t == nil || t.State.Terminal() {
			continue
		}
		seenEdge := map[model.TaskID]bool{}
		for _, up := range slices.Concat(t.Spec.From, t.Spec.Ref, t.Spec.OptionalRef) {
			if up == id || seenEdge[up] {
				continue
			}
			seenEdge[up] = true
			rev[up] = append(rev[up], id)
		}
	}
	if len(rev) == 0 {
		return nil
	}
	counts := make(map[model.TaskID]int, len(rev))
	for root := range rev {
		visited := map[model.TaskID]bool{}
		stack := slices.Clone(rev[root])
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if visited[cur] {
				continue
			}
			visited[cur] = true
			stack = append(stack, rev[cur]...)
		}
		counts[root] = len(visited)
	}
	return counts
}

func wantFor(run *model.Run, t *model.Task, order int, attempt model.AttemptID) Want {
	spec := t.Spec
	var created time.Time
	if attempt != "" {
		if a := t.Current(); a != nil && a.ID == attempt {
			spec = t.SpecAt(a.SpecRev)
			created = a.Created
		}
	}
	return Want{
		Run: run.ID, Task: t.Spec.ID, Attempt: attempt, Declared: t.Declared, Created: created, Order: order,
		Harness: harnessOf(&spec), Model: spec.Model, Models: spec.Models, Res: spec.Resources, Placement: spec.Placement,
		Pin: originPin(run), Near: nearNode(run, t), Avoid: failedNodes(t),
		MaxParallel:   run.Spec.Policy.MaxParallel,
		WorkloadClass: classifyWorkload(spec, run.Spec.Workspace.Scratch),
		TimeoutClass:  classifyTimeout(spec.Resources.TimeoutSeconds),
	}
}

// candidateModels returns the task's ordered model candidates, or nil when
// using the harness default.
func (w Want) candidateModels() []string {
	if len(w.Models) > 0 {
		return w.Models
	}
	if w.Model != "" {
		return []string{w.Model}
	}
	return nil
}

// failedNodes lists nodes where an earlier attempt of t was lost or ended with
// an infrastructure error, so retries prefer a different node.
func failedNodes(t *model.Task) map[model.NodeID]bool {
	var out map[model.NodeID]bool
	for _, a := range t.Attempts {
		if a.Node == "" {
			continue
		}
		if a.Lost != nil || (a.Result != nil && a.Result.Error != nil && a.Result.Error.Infra) {
			if out == nil {
				out = map[model.NodeID]bool{}
			}
			out[a.Node] = true
		}
	}
	return out
}

func harnessOf(s *model.TaskSpec) string {
	if s.Kind == model.KindAgent {
		return s.Harness
	}
	return ""
}

func modelOf(s *model.TaskSpec) string {
	if s.Kind == model.KindAgent {
		return s.Model
	}
	return ""
}

// originPin is the node a deps = bind run must run on: the dependency
// directories exist only in the origin checkout.
func originPin(run *model.Run) model.NodeID {
	w := run.Spec.Workspace
	if w.Deps == model.DepsBind && w.Origin != nil {
		return w.Origin.Node
	}
	return ""
}

// nearNode is where the task's first from predecessor won: its result is
// already in that node's object store.
func nearNode(run *model.Run, t *model.Task) model.NodeID {
	if len(t.Spec.From) == 0 {
		return ""
	}
	aid, ok := run.FromReady(t.Spec.From[0])
	if !ok {
		return ""
	}
	if a := run.Attempt(aid); a != nil {
		return a.Node
	}
	return ""
}

// sortedNodes returns the nodes ordered by id, for deterministic output.
func sortedNodes(nodes map[model.NodeID]*NodeState) []*NodeState {
	out := make([]*NodeState, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b *NodeState) int { return cmp.Compare(a.ID, b.ID) })
	return out
}
