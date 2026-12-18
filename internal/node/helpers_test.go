package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/node/supervisor"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/runtime"
	"github.com/vitarb/swarm/internal/server"
	"github.com/vitarb/swarm/internal/server/httpapi"
	"github.com/vitarb/swarm/internal/store"
)

// The test binary doubles as the programs a unit runs, so the fake runtime
// launches real supervisors: Options.Self is the test binary.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "_supervise":
			os.Exit(supervisor.Supervise(context.Background(), spool.Dir(os.Args[2])))
		case "_finish":
			os.Exit(supervisor.Finish(spool.Dir(os.Args[2]), os.Getenv))
		case "_fake-harness":
			os.Exit(fakeHarness())
		}
	}
	buildHome = os.Getenv("HOME")
	home, err := os.MkdirTemp("", "node-test-home-")
	if err != nil {
		panic(err)
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "SWARM_") ||
			(strings.HasPrefix(k, "XDG_") && k != "XDG_RUNTIME_DIR") { // the user's systemd needs that one
			os.Unsetenv(k)
		}
	}
	for k, v := range map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, ".config"),
		"XDG_STATE_HOME":      filepath.Join(home, ".local", "state"),
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"SWARM_FAKE_HARNESS":  "1",
		// Under -race every exiting helper would otherwise sleep 1 s.
		"GORACE": "atexit_sleep_ms=0",
	} {
		os.Setenv(k, v)
	}
	tick = 100 * time.Millisecond
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// fakeHarness is the fake harness CLI plus one directive for tests that act
// on a running agent through its socket: TEST_HOLD:<path> holds the worker,
// before it does anything else, until path exists.
func fakeHarness() int {
	prompt, err := io.ReadAll(os.Stdin)
	if err != nil {
		return 2
	}
	for line := range strings.Lines(string(prompt)) {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "TEST_HOLD:"); ok {
			for !exists(p) {
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
	return harness.RunFake(bytes.NewReader(prompt), os.Stdout, os.Stderr)
}

const testToken = "test-token"

// buildHome is the real HOME, for `go build` alone: its module and build
// caches live there, and a module cache in the test's HOME could not even be
// removed (its files are read-only).
var buildHome string

// env is one real server on a fixed loopback address (so it can restart in
// place), a Lead with its own object store, and one runtime the nodes share.
type env struct {
	t         *testing.T
	ctx       context.Context
	dir       string
	memory    server.Store // nil: bbolt in dir
	objects   *repo.Store  // the server's
	addr      string
	url       string
	lead      *api.Client
	leadStore *repo.Store
	rt        runtime.Runtime
	gate      atomic.Pointer[func(*http.Request) bool] // true: hold the request until it is cancelled

	srv    *httpapi.Server
	cancel context.CancelFunc
	served chan struct{}
}

func newEnv(t *testing.T, bolt bool) *env {
	t.Helper()
	e := &env{t: t, ctx: t.Context(), dir: t.TempDir()}
	if !bolt {
		e.memory = store.NewMemory()
	}
	var err error
	if e.objects, err = repo.Open(e.ctx, filepath.Join(t.TempDir(), "objects.git")); err != nil {
		t.Fatal(err)
	}
	if e.leadStore, err = repo.Open(e.ctx, filepath.Join(t.TempDir(), "lead.git")); err != nil {
		t.Fatal(err)
	}
	fake := runtime.NewFake()
	fake.StopTimeout = 2 * time.Second
	e.rt = fake
	e.startServer()
	t.Cleanup(e.stopServer)
	return e
}

func (e *env) startServer() {
	e.t.Helper()
	srv, err := httpapi.Open(e.ctx, httpapi.Options{Dir: e.dir, Objects: e.objects, Events: e.memory, Token: testToken, Version: "test"})
	if err != nil {
		e.t.Fatal(err)
	}
	addr := e.addr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	var l net.Listener
	for i := 0; ; i++ { // the old listener's port may take a moment to free
		if l, err = net.Listen("tcp", addr); err == nil || i > 50 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	e.addr, e.url = l.Addr().String(), "http://"+l.Addr().String()
	ctx, cancel := context.WithCancel(context.WithoutCancel(e.ctx))
	e.srv, e.cancel, e.served = srv, cancel, make(chan struct{})
	h := srv.Handler()
	gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g := e.gate.Load(); g != nil && (*g)(r) {
			<-r.Context().Done()
			return
		}
		h.ServeHTTP(w, r)
	})
	go func() {
		defer close(e.served)
		// Serve wraps the server's handler; reuse its lifecycle with ours.
		hs := &http.Server{Handler: gated}
		go hs.Serve(l)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				srv.Engine().Tick()
			case <-ctx.Done():
				// Close, not Shutdown: Shutdown waits 5 s for a connection
				// a client opened but never used, and the clients retry anyway.
				srv.Engine().Shutdown()
				hs.Close()
				srv.Close()
				return
			}
		}
	}()
	if e.lead, err = api.New(e.url, testToken, api.WithTimeout(10*time.Second)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) stopServer() {
	if e.cancel == nil {
		return
	}
	e.cancel()
	<-e.served
	e.cancel = nil
}

func (e *env) restartServer() {
	e.t.Helper()
	e.stopServer()
	e.startServer()
}

// base snapshots files as a Lead would and pushes them to the server.
func (e *env) base(files map[string]string) model.Base {
	e.t.Helper()
	dir := e.t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		e.t.Fatalf("git init: %v: %s", err, out)
	}
	for p, body := range files {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(body), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
	snap, err := e.leadStore.SnapshotCheckout(e.ctx, dir, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.leadStore.Push(e.ctx, e.lead, snap.Commit); err != nil {
		e.t.Fatal(err)
	}
	return model.Base{Tree: snap.Tree, Commit: snap.Commit}
}

func testSpec() model.RunSpec {
	return model.RunSpec{
		Goal: "test", Repo: "repo",
		Defaults: model.Defaults{Harness: "fake",
			Resources: model.Resources{CPU: 1, MemoryMiB: 256, PIDs: 256, TimeoutSeconds: 120}},
		Workspace: model.Workspace{Deps: model.DepsNone},
		Policy: model.Policy{MaxParallel: 8, MaxTasks: 10, MaxDepth: 1, MaxAttempts: 1,
			PendingTimeoutSeconds: 600},
	}
}

func (e *env) createRun(spec model.RunSpec) model.RunID {
	e.t.Helper()
	b := e.base(map[string]string{"README": "base\n"})
	resp, err := e.lead.CreateRun(e.ctx, api.CreateRunRequest{Spec: spec, Base: b})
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

func agent(id, prompt string, from ...model.TaskID) api.TaskRequest {
	return api.TaskRequest{ID: model.TaskID(id), Prompt: prompt, From: from}
}

// waitFor long-polls the run until cond holds for its view.
func (e *env) waitFor(run model.RunID, what string, cond func(*api.RunView) bool) *api.RunView {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var after uint64
	for time.Now().Before(deadline) {
		v, err := e.lead.Run(e.ctx, run, after, 5*time.Second)
		if err != nil {
			// The server may be restarting.
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if cond(v) {
			return v
		}
		after = v.Version
	}
	e.t.Fatalf("timed out waiting for %s", what)
	return nil
}

// waitState waits until the task is in one of states and returns the view.
func (e *env) waitState(run model.RunID, task model.TaskID, states ...model.TaskState) *api.RunView {
	e.t.Helper()
	return e.waitFor(run, string(task)+" to be "+join(states), func(v *api.RunView) bool {
		t := v.Run.Task(task)
		if t == nil {
			return false
		}
		for _, s := range states {
			if t.State == s {
				return true
			}
		}
		return false
	})
}

func join(states []model.TaskState) string {
	var s []string
	for _, x := range states {
		s = append(s, string(x))
	}
	return strings.Join(s, "|")
}

// result is the finished payload of the task's newest attempt.
func result(t *testing.T, v *api.RunView, task model.TaskID) (*model.Attempt, *model.AttemptFinished) {
	t.Helper()
	tk := v.Run.Task(task)
	a := tk.Attempts[len(tk.Attempts)-1]
	if a.Result == nil {
		t.Fatalf("attempt %s of %s has no result", a.ID, task)
	}
	return a, a.Result
}

func (e *env) artifact(sha model.Digest) string {
	e.t.Helper()
	r, err := e.lead.GetArtifact(e.ctx, sha)
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e *env) log(a model.AttemptID, name string) string {
	e.t.Helper()
	var buf bytes.Buffer
	if _, _, err := e.lead.GetLog(e.ctx, a, name, 0, 0, &buf); err != nil {
		e.t.Fatal(err)
	}
	return buf.String()
}

// agentNode is one node agent running in the background.
type agentNode struct {
	t      *testing.T
	o      Options
	cancel context.CancelFunc
	done   chan error
}

// nodeDir is a short temporary directory: socket paths must stay under
// the 108 bytes a Unix socket address allows.
func nodeDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeAll(dir) })
	return dir
}

func (e *env) nodeOptions(name, dir string) Options {
	self, err := os.Executable()
	if err != nil {
		e.t.Fatal(err)
	}
	return Options{
		Server: e.url, Token: testToken, Name: model.NodeID(name), Dir: dir,
		Runtime: e.rt, Unconfined: true, Self: self, Version: "test",
		Config: config.Node{MaxTasks: 4, CPU: 4, MemoryMiB: 4096, CPUOvercommit: 1},
		Log:    testLogger(e.t, name),
	}
}

// startNode runs a node until the test ends or stop is called.
func (e *env) startNode(o Options) *agentNode {
	e.t.Helper()
	ctx, cancel := context.WithCancel(e.ctx)
	n := &agentNode{t: e.t, o: o, cancel: cancel, done: make(chan error, 1)}
	go func() { n.done <- Run(ctx, o) }()
	e.t.Cleanup(n.stop)
	return n
}

func (e *env) node(name string) *agentNode {
	return e.startNode(e.nodeOptions(name, nodeDir(e.t)))
}

// stop ends Run and waits for it. The attempts' units keep running.
func (n *agentNode) stop() {
	if n.cancel == nil {
		return
	}
	n.cancel()
	n.cancel = nil
	select {
	case err := <-n.done:
		if err != nil {
			n.t.Errorf("node %s: %v", n.o.Name, err)
		}
	case <-time.After(30 * time.Second):
		n.t.Errorf("node %s did not stop", n.o.Name)
	}
}

func (n *agentNode) attemptDir(a model.AttemptID) spool.Dir {
	return spool.Dir(filepath.Join(n.o.Dir, "attempts", string(a)))
}

// eventually polls a condition of the file system or of a runtime that has
// no way to wait on it.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func testLogger(t *testing.T, name string) *slog.Logger {
	if os.Getenv("NODE_TEST_LOG") == "" {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(slog.NewTextHandler(&testWriter{t: t}, &slog.HandlerOptions{Level: slog.LevelDebug})).With("n", name)
}

type testWriter struct {
	mu sync.Mutex
	t  *testing.T
}

func (w *testWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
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

func gitOutput(gitDir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"--git-dir=" + gitDir}, args...)...).Output()
	return string(out), err
}
