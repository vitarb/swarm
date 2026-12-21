package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

var t0 = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

func dg(label string) model.Digest {
	sum := sha256.Sum256([]byte(label))
	return model.Digest(hex.EncodeToString(sum[:]))
}

func gh(label string) model.GitHash { return model.GitHash(dg(label)[:40]) }

func res(cpu float64, mib int) model.Resources {
	return model.Resources{CPU: cpu, MemoryMiB: mib, PIDs: 256, TimeoutSeconds: 3600}
}

func testSpec() model.RunSpec {
	return model.RunSpec{
		Goal: "test", Repo: "repo", Session: "s1",
		Defaults:  model.Defaults{Harness: "claude", Resources: res(1, 1024)},
		Workspace: model.Workspace{Deps: model.DepsNone},
		Policy: model.Policy{MaxParallel: 8, MaxTasks: 10, MaxDepth: 3, MaxAttempts: 3,
			PendingTimeoutSeconds: 600},
	}
}

func testBase() model.Base { return model.Base{Tree: gh("base-tree"), Commit: gh("base-commit")} }

func withCheck(s model.RunSpec, name string, required bool) model.RunSpec {
	s.Checks = append(s.Checks, model.CheckSpec{Name: name, Command: "make " + name, Required: required,
		Resources: res(1, 512)})
	return s
}

func nodeInfo(epoch uint64, cpu float64, mib, maxTasks int) api.NodeInfo {
	return api.NodeInfo{
		Protocol: api.ProtocolVersion, Version: "test", Epoch: epoch, OS: "linux", Arch: "amd64",
		CPU: cpu, MemoryMiB: mib, CPUOvercommit: 1, MaxTasks: maxTasks,
		Harnesses: map[string]api.HarnessStatus{"claude": {Installed: true, Ready: true}},
	}
}

func donePatch(label string) *model.Patch {
	return &model.Patch{Digest: dg("patch " + label), Commit: gh("commit " + label), Tree: gh("tree " + label)}
}

func errCode(err error) string {
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	if err == nil {
		return ""
	}
	return "untyped: " + err.Error()
}

// ---- in-memory store ------------------------------------------------------

// memStore keeps events as JSON, like a real store, so that a reload goes
// through the same decoding.
type memStore struct {
	mu         sync.Mutex
	order      []model.RunID
	events     map[model.RunID][][]byte
	keys       map[model.RunID]map[string]uint64
	nodes      map[model.NodeID][]byte
	leases     map[string][]byte
	placements map[string][]byte
	alertAcks  map[string][]byte
	leaseErr   error
	fail       error // when set, appends fail once allow is used up
	allow      int
	// nodeErr, when set, makes DeleteNode fail: retention keeps the node
	// until a later sweep succeeds.
	nodeErr error
	// batchCalls records the size of every AppendBatch, and appends the
	// number of single Append calls, so a test can tell one batch from many.
	batchCalls []int
	appends    int
}

func newMemStore() *memStore {
	return &memStore{
		events:     map[model.RunID][][]byte{},
		keys:       map[model.RunID]map[string]uint64{},
		nodes:      map[model.NodeID][]byte{},
		leases:     map[string][]byte{},
		placements: map[string][]byte{},
		alertAcks:  map[string][]byte{},
	}
}

func (s *memStore) Runs() ([]model.RunID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.RunID(nil), s.order...), nil
}

func (s *memStore) Append(run model.RunID, e model.Event) (uint64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appends++
	if s.fail != nil && s.allow == 0 {
		return 0, false, s.fail
	}
	if s.fail != nil {
		s.allow--
	}
	if seq, ok := s.keys[run][e.Key]; ok && e.Key != "" {
		return seq, true, nil
	}
	if want := uint64(len(s.events[run])) + 1; e.Seq != want {
		return 0, false, fmt.Errorf("seq %d, want %d", e.Seq, want)
	}
	b, err := json.Marshal(e)
	if err != nil {
		return 0, false, err
	}
	if s.events[run] == nil {
		s.order = append(s.order, run)
		s.keys[run] = map[string]uint64{}
	}
	s.events[run] = append(s.events[run], b)
	if e.Key != "" {
		s.keys[run][e.Key] = e.Seq
	}
	return e.Seq, false, nil
}

func (s *memStore) AppendBatch(run model.RunID, events []model.Event) ([]uint64, []bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(events) == 0 {
		return nil, nil, nil
	}
	s.batchCalls = append(s.batchCalls, len(events))
	if s.fail != nil && s.allow == 0 {
		return nil, nil, s.fail
	}
	if s.fail != nil {
		s.allow--
	}
	r := s.events[run]
	var (
		last = uint64(len(r))
		seen = map[string]uint64{}
		seqs = make([]uint64, len(events))
		dups = make([]bool, len(events))
		data [][]byte
	)
	// Plan the whole batch first: a rejected event writes nothing.
	for i, e := range events {
		if e.Key != "" {
			if seq, ok := seen[e.Key]; ok {
				seqs[i], dups[i] = seq, true
				continue
			}
			if seq, ok := s.keys[run][e.Key]; ok {
				seqs[i], dups[i] = seq, true
				continue
			}
		}
		if want := last + 1; e.Seq != want {
			return nil, nil, fmt.Errorf("seq %d, want %d", e.Seq, want)
		}
		b, err := json.Marshal(e)
		if err != nil {
			return nil, nil, err
		}
		data = append(data, b)
		seqs[i], last = e.Seq, e.Seq
		if e.Key != "" {
			seen[e.Key] = e.Seq
		}
	}
	if s.events[run] == nil {
		s.order = append(s.order, run)
		s.keys[run] = map[string]uint64{}
	}
	j := 0
	for i, e := range events {
		if dups[i] {
			continue
		}
		s.events[run] = append(s.events[run], data[j])
		j++
		if e.Key != "" {
			s.keys[run][e.Key] = e.Seq
		}
	}
	return seqs, dups, nil
}

func (s *memStore) Events(run model.RunID, after uint64) ([]model.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Event
	for _, b := range s.events[run][after:] {
		var e model.Event
		if err := json.Unmarshal(b, &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *memStore) Delete(run model.RunID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	delete(s.events, run)
	delete(s.keys, run)
	s.order = slices.DeleteFunc(s.order, func(id model.RunID) bool { return id == run })
	return nil
}

func (s *memStore) count(run model.RunID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events[run])
}

func (s *memStore) Nodes() (map[model.NodeID][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[model.NodeID][]byte, len(s.nodes))
	for id, data := range s.nodes {
		out[id] = bytes.Clone(data)
	}
	return out, nil
}

func (s *memStore) SaveNode(id model.NodeID, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodes[id] = bytes.Clone(data)
	return nil
}

func (s *memStore) DeleteNode(id model.NodeID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nodeErr != nil {
		return s.nodeErr
	}
	delete(s.nodes, id)
	return nil
}

func (s *memStore) Leases() (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]byte, len(s.leases))
	for id, data := range s.leases {
		out[id] = bytes.Clone(data)
	}
	return out, nil
}

func (s *memStore) SaveLease(id string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leaseErr != nil {
		return s.leaseErr
	}
	s.leases[id] = bytes.Clone(data)
	return nil
}

func (s *memStore) DeleteLease(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leaseErr != nil {
		return s.leaseErr
	}
	delete(s.leases, id)
	return nil
}

func (s *memStore) Placements() (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]byte, len(s.placements))
	for id, data := range s.placements {
		out[id] = bytes.Clone(data)
	}
	return out, nil
}

func (s *memStore) SavePlacement(id string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.placements[id] = bytes.Clone(data)
	return nil
}

func (s *memStore) DeletePlacement(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.placements, id)
	return nil
}

func (s *memStore) AlertAcks() (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]byte, len(s.alertAcks))
	for id, data := range s.alertAcks {
		out[id] = bytes.Clone(data)
	}
	return out, nil
}

func (s *memStore) SaveAlertAck(id string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alertAcks[id] = bytes.Clone(data)
	return nil
}

func (s *memStore) DeleteAlertAck(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.alertAcks, id)
	return nil
}

// ---- clock ----------------------------------------------------------------

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// ---- run builder for pure tests -------------------------------------------

// rb builds a run by applying events directly, stamping times from its own
// clock, the way the engine would.
type rb struct {
	tb  testing.TB
	run *model.Run
	now time.Time
}

func newRB(tb testing.TB, spec model.RunSpec) *rb {
	b := &rb{tb: tb, run: new(model.Run), now: t0}
	b.do(&model.RunCreated{Run: "r1", Spec: spec, Base: testBase()})
	return b
}

func (b *rb) do(body model.Body) *rb {
	b.tb.Helper()
	e := model.Event{Seq: b.run.Seq + 1, Time: b.now, Actor: model.ActorSystem, Body: body}
	if err := b.run.Apply(e); err != nil {
		b.tb.Fatalf("apply %s: %v", body.EventType(), err)
	}
	return b
}

func agentSpec(id model.TaskID, from ...model.TaskID) model.TaskSpec {
	return model.TaskSpec{ID: id, Kind: model.KindAgent, Harness: "claude", Prompt: dg("prompt " + string(id)),
		From: from, Resources: res(1, 1024)}
}

func (b *rb) declare(s model.TaskSpec) *rb { return b.do(&model.TaskDeclared{Spec: s}) }

func (b *rb) agent(id model.TaskID, from ...model.TaskID) *rb {
	return b.declare(agentSpec(id, from...))
}

func (b *rb) child(id, parent model.TaskID, maxChildren int) *rb {
	s := agentSpec(id)
	s.Parent, s.MaxChildren = parent, maxChildren
	return b.declare(s)
}

func (b *rb) attempt(task model.TaskID, cause string) *rb {
	from, ref, _ := b.run.WinningInputs(task)
	var rev uint64
	if t := b.run.Tasks[task]; t != nil {
		rev = t.SpecRev
	}
	return b.do(&model.AttemptCreated{Task: task, Attempt: attemptID("r1", attemptCount(b.run)+1),
		Cause: cause, SpecRev: rev, From: from, Ref: ref})
}

func (b *rb) place(a model.AttemptID, node model.NodeID) *rb {
	return b.do(&model.AttemptPlaced{Attempt: a, Node: node, Epoch: 1})
}

func (b *rb) start(a model.AttemptID) *rb {
	return b.do(&model.AttemptStarted{Attempt: a, StartTree: gh("start")})
}

func (b *rb) finish(a model.AttemptID, o model.Outcome) *rb {
	f := &model.AttemptFinished{Attempt: a, Outcome: o}
	if o == model.OutcomeDone {
		f.Patch = donePatch(string(a))
	} else {
		f.Error = &model.Failure{Code: "exit"}
	}
	return b.do(f)
}

func (b *rb) infra(a model.AttemptID) *rb {
	return b.do(&model.AttemptFinished{Attempt: a, Outcome: model.OutcomeFailed,
		Error: &model.Failure{Code: model.FailInfra, Infra: true}})
}

func (b *rb) lose(a model.AttemptID) *rb { return b.do(&model.AttemptLost{Attempt: a, Reason: "test"}) }

func (b *rb) cancel(t model.TaskID) *rb { return b.do(&model.TaskCancelled{Task: t}) }

func (b *rb) close() *rb { return b.do(&model.RunClosed{}) }

// running creates, places and starts the first attempt of a task.
func (b *rb) running(task model.TaskID, node model.NodeID) *rb {
	b.attempt(task, model.CauseInitial)
	a := b.run.Tasks[task].Current().ID
	return b.place(a, node).start(a)
}

// done runs a task to done on node n1.
func (b *rb) done(task model.TaskID) *rb {
	b.running(task, "n1")
	return b.finish(b.run.Tasks[task].Current().ID, model.OutcomeDone)
}

// ---- cluster fixtures -----------------------------------------------------

func testTiming() Timing {
	return Timing{Lease: DefaultLease, PlacedTimeout: DefaultPlacedTimeout, LostTimeout: DefaultLostTimeout}
}

// liveNode is a node seen at t0 that reports the given attempts.
func liveNode(id model.NodeID, info api.NodeInfo, reports ...api.AttemptReport) *NodeState {
	n := &NodeState{ID: id, Info: info, LastSeen: t0, Reported: true,
		Held: map[model.AttemptID]api.AttemptReport{}, Acked: map[model.AttemptID]bool{}}
	for _, r := range reports {
		n.Held[r.Attempt] = r
		n.Acked[r.Attempt] = true
	}
	return n
}

func cluster(nodes ...*NodeState) *Cluster {
	m := map[model.NodeID]*NodeState{}
	for _, n := range nodes {
		m[n.ID] = n
	}
	return &Cluster{Nodes: m, Timing: testTiming(), Since: t0}
}

// describe renders events compactly for table comparisons.
func describe(evs []model.Event) []string {
	var out []string
	for _, e := range evs {
		switch b := e.Body.(type) {
		case *model.TaskCancelled:
			out = append(out, "cancel "+string(b.Task))
		case *model.TaskDeclared:
			out = append(out, "declare "+string(b.Spec.ID))
		case *model.AttemptCreated:
			out = append(out, fmt.Sprintf("create %s %s %s", b.Attempt, b.Task, b.Cause))
		case *model.AttemptPlaced:
			out = append(out, fmt.Sprintf("place %s %s", b.Attempt, b.Node))
		case *model.AttemptLost:
			out = append(out, fmt.Sprintf("lost %s: %s", b.Attempt, b.Reason))
		case *model.AttemptFinished:
			out = append(out, fmt.Sprintf("finish %s %s %s: %s", b.Attempt, b.Outcome, b.Error.Code, b.Error.Message))
		default:
			out = append(out, string(e.Type()))
		}
	}
	return out
}

func joined(s []string) string { return strings.Join(s, "\n") }
