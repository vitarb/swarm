package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/server"
	"github.com/vitarb/swarm/internal/store"
)

// TestMain gives git a temporary HOME and no user or system config, so the
// tests never read or write the real user's files.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "httpapi-test-home-")
	if err != nil {
		panic(err)
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "XDG_") || strings.HasPrefix(k, "SWARM_") {
			os.Unsetenv(k)
		}
	}
	for k, v := range map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, ".config"),
		"XDG_STATE_HOME":      filepath.Join(home, ".local", "state"),
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   "/dev/null",
	} {
		os.Setenv(k, v)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

const testToken = "test-token"

var t0 = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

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

// env is one server on a real handler, with a Lead client.
type env struct {
	t       *testing.T
	ctx     context.Context
	dir     string
	memory  server.Store // nil: bbolt in dir
	objects *repo.Store
	clock   *clock
	cfg     server.Config
	srv     *Server
	hs      *httptest.Server
	lead    *api.Client
	base    model.Base // a snapshot already in the server's object store
}

// eachStore runs f against the in-memory store and against bbolt.
func eachStore(t *testing.T, f func(t *testing.T, memory bool)) {
	t.Run("memory", func(t *testing.T) { f(t, true) })
	t.Run("bolt", func(t *testing.T) { f(t, false) })
}

func newEnv(t *testing.T, memory bool, cfg server.Config) *env {
	t.Helper()
	e := &env{t: t, ctx: t.Context(), dir: t.TempDir(), clock: &clock{t: t0}, cfg: cfg}
	if memory {
		e.memory = store.NewMemory()
	}
	var err error
	if e.objects, err = repo.Open(e.ctx, filepath.Join(t.TempDir(), "objects.git")); err != nil {
		t.Fatal(err)
	}
	e.start()
	t.Cleanup(e.stop)
	snap, err := e.objects.SnapshotCheckout(e.ctx, gitDir(t, map[string]string{"README": "base\n"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.base = model.Base{Tree: snap.Tree, Commit: snap.Commit}
	return e
}

func (e *env) start() {
	e.t.Helper()
	srv, err := Open(e.ctx, Options{
		Dir: e.dir, Objects: e.objects, Events: e.memory, Token: testToken,
		Engine: e.cfg, Version: "test", Now: e.clock.Now,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.srv = srv
	e.hs = httptest.NewServer(srv.Handler())
	e.lead = e.client(testToken)
}

// stop ends the server the way Serve does: wake waiters, finish requests,
// close the store.
func (e *env) stop() {
	if e.srv == nil {
		return
	}
	e.srv.stop()
	e.hs.Close()
	if err := e.srv.Close(); err != nil {
		e.t.Error(err)
	}
	e.srv = nil
}

// restart stops the server and opens a new one on the same directory and
// object store, at a new address.
func (e *env) restart() {
	e.stop()
	e.start()
}

func (e *env) client(token string) *api.Client {
	e.t.Helper()
	c, err := api.New(e.hs.URL, token, api.WithTimeout(10*time.Second))
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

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

func (e *env) createRun() model.RunID {
	e.t.Helper()
	resp, err := e.lead.CreateRun(e.ctx, api.CreateRunRequest{Spec: testSpec(), Base: e.base})
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.Run
}

func (e *env) declare(run model.RunID, tasks ...api.TaskRequest) {
	e.t.Helper()
	if _, err := e.lead.Declare(e.ctx, run, api.DeclareRequest{Tasks: tasks}); err != nil {
		e.t.Fatal(err)
	}
}

func task(id string, from ...model.TaskID) api.TaskRequest {
	return api.TaskRequest{ID: model.TaskID(id), Prompt: "do " + id, From: from}
}

func (e *env) view(run model.RunID) *api.RunView {
	e.t.Helper()
	v, err := e.lead.Run(e.ctx, run, 0, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

func (e *env) state(run model.RunID, id model.TaskID) model.TaskState {
	e.t.Helper()
	t := e.view(run).Run.Task(id)
	if t == nil {
		e.t.Fatalf("no task %s", id)
	}
	return t.State
}

// ---- fake node ------------------------------------------------------------

// fakeNode is a scripted node agent that speaks only through api.Client.
type fakeNode struct {
	t     *testing.T
	ctx   context.Context
	c     *api.Client
	id    model.NodeID
	info  api.NodeInfo
	held  map[model.AttemptID]api.AttemptReport
	order []model.AttemptID
	store *repo.Store
}

func nodeInfo(cpu float64, maxTasks int, labels map[string]string) api.NodeInfo {
	return api.NodeInfo{
		Protocol: api.ProtocolVersion, Version: "test", Epoch: 1, OS: goruntime.GOOS, Arch: goruntime.GOARCH,
		CPU: cpu, MemoryMiB: 8192, CPUOvercommit: 1, MaxTasks: maxTasks, Labels: labels,
		Harnesses: map[string]api.HarnessStatus{"claude": {Installed: true, Ready: true}},
	}
}

func (e *env) node(id string, info api.NodeInfo) *fakeNode {
	e.t.Helper()
	n := &fakeNode{t: e.t, ctx: e.ctx, c: e.lead, id: model.NodeID(id), info: info,
		held: map[model.AttemptID]api.AttemptReport{}}
	n.register()
	return n
}

func (n *fakeNode) register() {
	n.t.Helper()
	if _, err := n.c.Register(n.ctx, n.id, n.info); err != nil {
		n.t.Fatal(err)
	}
}

// poll reports what the node holds and takes every assignment it is given.
func (n *fakeNode) poll(wait time.Duration) api.PollResponse {
	n.t.Helper()
	req := api.PollRequest{Epoch: n.info.Epoch, WaitSeconds: int(wait / time.Second)}
	for _, id := range n.order {
		if r, ok := n.held[id]; ok {
			req.Attempts = append(req.Attempts, r)
		}
	}
	resp, err := n.c.Poll(n.ctx, n.id, req)
	if err != nil {
		n.t.Fatal(err)
	}
	for _, a := range resp.Assignments {
		if _, ok := n.held[a.Attempt]; !ok {
			n.held[a.Attempt] = api.AttemptReport{Attempt: a.Attempt, Stage: api.StageAccepted}
			n.order = append(n.order, a.Attempt)
		}
	}
	return *resp
}

// assignment polls until the node is given one.
func (n *fakeNode) assignment() api.Assignment {
	n.t.Helper()
	resp := n.poll(5 * time.Second)
	if len(resp.Assignments) == 0 {
		n.t.Fatalf("node %s got no assignment: %+v", n.id, resp)
	}
	n.poll(0) // acknowledge it
	return resp.Assignments[0]
}

func (n *fakeNode) records(a model.AttemptID, recs ...api.Record) uint64 {
	n.t.Helper()
	resp, err := n.c.Records(n.ctx, a, api.RecordsRequest{Node: n.id, Epoch: n.info.Epoch, Records: recs})
	if err != nil {
		n.t.Fatal(err)
	}
	return resp.Acked
}

func (n *fakeNode) start(a model.AttemptID, tree model.GitHash) {
	n.t.Helper()
	n.records(a, api.Record{Seq: 1, Started: &model.AttemptStarted{StartTree: tree}})
	r := n.held[a]
	r.Stage = api.StageRunning
	n.held[a] = r
}

func (n *fakeNode) finish(a model.AttemptID, f model.AttemptFinished) {
	n.t.Helper()
	n.records(a, api.Record{Seq: 2, Finished: &f})
	delete(n.held, a)
}

// done runs an assignment to done with a made-up patch.
func (n *fakeNode) done(as api.Assignment) {
	n.t.Helper()
	n.start(as.Attempt, as.Base.Tree)
	n.finish(as.Attempt, model.AttemptFinished{Outcome: model.OutcomeDone, Patch: &model.Patch{
		Digest: digest("patch " + string(as.Attempt)), Commit: as.Base.Commit, Tree: as.Base.Tree}})
}

// ---- small helpers --------------------------------------------------------

// gitDir makes a fresh git checkout holding files.
func gitDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	for p, body := range files {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func digest(s string) model.Digest {
	sum := sha256.Sum256([]byte(s))
	return model.Digest(hex.EncodeToString(sum[:]))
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

func mustCode(t *testing.T, err error, code string) {
	t.Helper()
	if got := errCode(err); got != code {
		t.Fatalf("got %q (%v), want %s", got, err, code)
	}
}

// sameRun compares two folded runs as JSON.
func sameRun(t *testing.T, a, b *model.Run) {
	t.Helper()
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if !bytes.Equal(ja, jb) {
		t.Fatalf("runs differ:\n%s\n%s", ja, jb)
	}
}

func stat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// bundleOf is a full bundle of commit.
func bundleOf(t *testing.T, s *repo.Store, commit model.GitHash) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	if err := s.WriteBundle(t.Context(), &b, commit); err != nil {
		t.Fatal(err)
	}
	return &b
}
