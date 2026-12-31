package client

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/runtime"
	"github.com/vitarb/swarm/internal/server"
	"github.com/vitarb/swarm/internal/server/httpapi"
)

const testToken = "test-token"

// testEnv is a real server on a fixed loopback address (so it can restart in
// place), optionally a real node on the fake runtime, and a Lead's checkout.
type testEnv struct {
	t       *testing.T
	ctx     context.Context
	dir     string // server state
	objects *repo.Store
	addr    string
	url     string
	api     *api.Client
	home    string // HOME and XDG dirs the session sees
	repo    string // the Lead's checkout

	engine server.Config
	srv    *httpapi.Server
	cancel context.CancelFunc
	served chan struct{}

	// wrap, when set, wraps the server handler on (re)start so a test can
	// observe the request stream (restartServer applies it to the new server).
	wrap func(http.Handler) http.Handler
}

// defaultProject is the swarm.toml of test checkouts: no dependency mode, so
// runs are not pinned to this machine's node name.
const defaultProject = "[workspace]\ndeps = \"none\"\n[defaults]\nharness = \"claude\"\ntimeout_seconds = 120\nmemory_mib = 256\n"

func newEnv(t *testing.T, files map[string]string) *testEnv {
	t.Helper()
	e := &testEnv{t: t, ctx: t.Context(), dir: t.TempDir(), home: t.TempDir()}
	var err error
	if e.objects, err = repo.Open(e.ctx, filepath.Join(t.TempDir(), "objects.git")); err != nil {
		t.Fatal(err)
	}
	e.startServer()
	t.Cleanup(e.stopServer)
	if _, ok := files["swarm.toml"]; !ok {
		files["swarm.toml"] = defaultProject
	}
	e.repo = gitRepo(t, files)
	return e
}

func (e *testEnv) startServer() {
	e.t.Helper()
	srv, err := httpapi.Open(e.ctx, httpapi.Options{Dir: e.dir, Objects: e.objects, Token: testToken, Version: "test", Engine: e.engine})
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
	handler := srv.Handler()
	if e.wrap != nil {
		handler = e.wrap(handler)
	}
	go func() {
		defer close(e.served)
		hs := &http.Server{Handler: handler}
		go hs.Serve(l)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				srv.Engine().Tick()
			case <-ctx.Done():
				srv.Engine().Shutdown()
				hs.Close()
				srv.Close()
				return
			}
		}
	}()
	if e.api, err = api.New(e.url, testToken, api.WithTimeout(10*time.Second)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) stopServer() {
	if e.cancel == nil {
		return
	}
	e.cancel()
	<-e.served
	e.cancel = nil
}

func (e *testEnv) restartServer() {
	e.t.Helper()
	e.stopServer()
	e.startServer()
}

// getenv is the environment the session sees: a private HOME, nothing else.
func (e *testEnv) getenv(k string) string {
	switch k {
	case "HOME":
		return e.home
	case "XDG_CONFIG_HOME":
		return filepath.Join(e.home, ".config")
	case "XDG_STATE_HOME":
		return filepath.Join(e.home, ".local", "state")
	case "XDG_CACHE_HOME":
		return filepath.Join(e.home, ".cache")
	}
	return ""
}

// session opens a Lead session on the checkout, talking to the test server.
func (e *testEnv) session(name string) *Session {
	e.t.Helper()
	s, err := Open(e.ctx, Options{Dir: e.repo, Session: name, API: e.api, Getenv: e.getenv})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { s.Close() })
	return s
}

// startNode runs a real node agent on the fake runtime until the test ends.
func (e *testEnv) startNode(name string) {
	e.t.Helper()
	self, err := os.Executable()
	if err != nil {
		e.t.Fatal(err)
	}
	e.runNode(e.nodeOptions(name, self))
}

// nodeOptions are a node on the fake runtime, running jobs unconfined with
// self as its swarm binary, in a fresh state directory.
func (e *testEnv) nodeOptions(name, self string) node.Options {
	e.t.Helper()
	dir, err := os.MkdirTemp("", "cn") // short: socket paths have a 108-byte limit
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { os.RemoveAll(dir) })
	rt := runtime.NewFake()
	rt.StopTimeout = 2 * time.Second
	return node.Options{
		Server: e.url, Token: testToken, Name: model.NodeID(name), Dir: dir, Runtime: rt, Unconfined: true,
		Self: self, Version: "test", Config: config.Node{MaxTasks: 4, CPU: 4, MemoryMiB: 4096, CPUOvercommit: 1},
		Getenv: nodeEnv(e.t),
	}
}

// runNode runs a node agent until the test ends.
func (e *testEnv) runNode(o node.Options) {
	e.t.Helper()
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() { done <- node.Run(ctx, o) }()
	e.t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				e.t.Errorf("node: %v", err)
			}
		case <-time.After(30 * time.Second):
			e.t.Error("node did not stop")
		}
	})
}

// nodeEnv is a node's view of the host: the fake harness on, and a PATH and
// HOME where no real agent CLI can be found, so probing never runs one.
func nodeEnv(t *testing.T) func(string) string {
	vars := map[string]string{"PATH": t.TempDir(), "HOME": t.TempDir(), "SWARM_FAKE_HARNESS": "1"}
	return func(k string) string { return vars[k] }
}

// gitRepo makes a committed checkout with files.
func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, "git", "init", "-q", "-b", "main")
	for p, body := range files {
		writeFile(t, filepath.Join(dir, p), body)
	}
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-q", "-m", "init")
	return dir
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func run(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// mustErr fails unless err is non-nil and mentions every part.
func mustErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error; want one mentioning %q", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not mention %q", err, p)
		}
	}
}
