package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
)

// TestPrepareBindDeps: on the origin node, deps = bind mounts the existing
// dependency directories read-only into the workspace, excludes every named
// one, and points VIRTUAL_ENV at the bound .venv.
func TestPrepareBindDeps(t *testing.T) {
	origin := t.TempDir()
	for _, d := range []string{".venv", "node_modules"} {
		if err := os.Mkdir(filepath.Join(origin, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	n := &Node{o: Options{Self: "/bin/swarm", Getenv: os.Getenv}, id: "n1", root: t.TempDir(), ctx: context.Background(), log: testLogger(t, "n1")}
	as := api.Assignment{Run: "r-1", Attempt: "r-1-1",
		Task: model.TaskSpec{ID: "t1", Kind: model.KindCheck, Command: "true", Resources: model.Resources{CPU: 2, TimeoutSeconds: 60}},
		Workspace: model.Workspace{Deps: model.DepsBind, BindDirs: []string{".venv", "node_modules", "target"},
			Origin: &model.Origin{Node: "n1", Path: origin}},
	}
	a := n.newAttempt(as)
	if err := a.create(); err != nil {
		t.Fatal(err)
	}
	d, err := a.deps()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.excludes, []string{".venv", "node_modules", "target"}) || d.env["VIRTUAL_ENV"] != "/workspace/.venv" {
		t.Fatalf("deps %+v", d)
	}
	job, unit, err := a.prepare(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	want := []runtime.Bind{
		{Source: filepath.Join(origin, ".venv"), Target: "/workspace/.venv"},
		{Source: filepath.Join(origin, "node_modules"), Target: "/workspace/node_modules"},
	}
	if !slices.Equal(job.Sandbox.Binds, want) {
		t.Fatalf("binds %+v", job.Sandbox.Binds)
	}
	env := job.Sandbox.Env
	if env[spool.RunEnv] != "r-1" || env[spool.TaskEnv] != "t1" || env[spool.AttemptEnv] != "r-1-1" || env[spool.SocketEnv] != "" {
		t.Fatalf("identity env %v", env)
	}
	if unit.Resources.TimeoutSeconds != 60 || unit.Argv[1] != "_supervise" || unit.StopPost[1] != "_finish" {
		t.Fatalf("unit %+v", unit)
	}

	// Another node runs the task without the bind.
	n.id = "n2"
	if d, err := a.deps(); err != nil || len(d.binds) != 0 {
		t.Fatalf("binds on a node that is not the origin: %+v err=%v", d.binds, err)
	}

	// Symlinked bind_dir escaping origin must be rejected.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(origin, "escape")); err != nil {
		t.Fatal(err)
	}
	n.id = "n1"
	aEsc := n.newAttempt(api.Assignment{
		Run: "r-1", Attempt: "r-1-2",
		Task:      as.Task,
		Workspace: model.Workspace{Deps: model.DepsBind, BindDirs: []string{"escape"}, Origin: &model.Origin{Node: "n1", Path: origin}},
	})
	if _, err := aEsc.deps(); err == nil || !strings.Contains(err.Error(), "outside the repository root") {
		t.Fatalf("expected outside-root error for symlinked bind_dir, got %v", err)
	}
}

func TestPrepareWrapsHarnessFailureAsPrepareError(t *testing.T) {
	n := &Node{
		o:    Options{Self: "/bin/swarm", Getenv: func(string) string { return "" }},
		id:   "n1",
		root: t.TempDir(),
		ctx:  context.Background(),
		log:  testLogger(t, "n1"),
	}
	as := api.Assignment{
		Run: "r-1", Attempt: "r-1-1",
		Task: model.TaskSpec{ID: "t1", Kind: model.KindAgent, Harness: "nonexistent-harness"},
	}
	a := n.newAttempt(as)
	if err := a.create(); err != nil {
		t.Fatal(err)
	}
	_, _, err := a.prepare(context.Background(), deps{})
	var pe *prepareError
	if !errors.As(err, &pe) {
		t.Fatalf("prepare err = %T (%v), want *prepareError", err, err)
	}
}

func TestPrepareIsolateCachesOmitsHostCacheMounts(t *testing.T) {
	fakeHome := t.TempDir()
	for _, rel := range []string{"go/pkg/mod", ".cache/go-build"} {
		if err := os.MkdirAll(filepath.Join(fakeHome, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", fakeHome)

	makeJob := func(isolate bool) runtime.Sandbox {
		n := &Node{
			o:    Options{Self: "/bin/swarm", Config: config.Node{Caches: true}, Getenv: os.Getenv},
			id:   "n1",
			root: t.TempDir(),
			ctx:  context.Background(),
			log:  testLogger(t, "n1"),
		}
		as := api.Assignment{
			Run: "r-1", Attempt: "r-1-1",
			Task:      model.TaskSpec{ID: "t1", Kind: model.KindCheck, Command: "true", Resources: model.Resources{CPU: 1, TimeoutSeconds: 60}},
			Workspace: model.Workspace{Deps: model.DepsNone, IsolateCaches: isolate},
		}
		a := n.newAttempt(as)
		if err := a.create(); err != nil {
			t.Fatal(err)
		}
		d, err := a.deps()
		if err != nil {
			t.Fatal(err)
		}
		job, _, err := a.prepare(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		return job.Sandbox
	}

	hasCacheBind := func(sb runtime.Sandbox) bool {
		for _, b := range sb.Binds {
			if strings.HasPrefix(b.Target, "/opt/caches/") {
				return true
			}
		}
		return false
	}

	shared := makeJob(false)
	if !hasCacheBind(shared) || shared.Env["GOMODCACHE"] != "/opt/caches/gomod" {
		t.Fatalf("expected host caches when IsolateCaches=false; binds=%+v env=%v", shared.Binds, shared.Env)
	}

	isolated := makeJob(true)
	if hasCacheBind(isolated) {
		t.Fatalf("expected zero /opt/caches/* binds when IsolateCaches=true; got %+v", isolated.Binds)
	}
	for _, k := range []string{"GOMODCACHE", "GOCACHE", "CCACHE_DIR", "CARGO_HOME", "UV_CACHE_DIR", "PIP_CACHE_DIR", "npm_config_cache"} {
		if v := isolated.Env[k]; v != "" {
			t.Fatalf("expected empty %s when IsolateCaches=true; got %q", k, v)
		}
	}
}

func TestPrepareRunBuildCacheAndPrune(t *testing.T) {
	fakeHome := t.TempDir()
	for _, rel := range []string{"go/pkg/mod", ".cache/go-build", ".cache/ccache"} {
		if err := os.MkdirAll(filepath.Join(fakeHome, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", fakeHome)

	stateDir := t.TempDir()
	makeNode := func(caches bool) *Node {
		return &Node{
			o:        Options{Dir: stateDir, Self: "/bin/swarm", Config: config.Node{Caches: caches}, Getenv: os.Getenv},
			id:       "n1",
			root:     filepath.Join(stateDir, "attempts"),
			ctx:      context.Background(),
			log:      testLogger(t, "n1"),
			attempts: map[model.AttemptID]*attempt{},
		}
	}

	// Isolated + RunBuildCache mounts per-run go-build (and ccache when installed) outside attempts/, never host GOMODCACHE.
	n := makeNode(true)
	as := api.Assignment{
		Run: "r-run1", Attempt: "r-run1-1",
		Task:      model.TaskSpec{ID: "t1", Kind: model.KindCheck, Command: "true", Resources: model.Resources{CPU: 1, TimeoutSeconds: 60}},
		Workspace: model.Workspace{Deps: model.DepsNone, IsolateCaches: true, RunBuildCache: true},
	}
	a := n.newAttempt(as)
	if err := a.create(); err != nil {
		t.Fatal(err)
	}
	dRun, err := a.deps()
	if err != nil {
		t.Fatal(err)
	}
	job, _, err := a.prepare(context.Background(), dRun)
	if err != nil {
		t.Fatal(err)
	}
	sb := job.Sandbox
	if sb.Env["GOCACHE"] != "/opt/caches/gobuild" || sb.Env["GOMODCACHE"] != "" {
		t.Fatalf("run build cache env mismatch: GOCACHE=%q GOMODCACHE=%q", sb.Env["GOCACHE"], sb.Env["GOMODCACHE"])
	}
	wantPrefix := filepath.Join(stateDir, "build-cache", "r-run1")
	foundRunBind := false
	for _, b := range sb.Binds {
		if b.Target == "/opt/caches/gobuild" && strings.HasPrefix(b.Source, wantPrefix) {
			foundRunBind = true
		}
		if strings.HasPrefix(b.Source, fakeHome) {
			t.Fatalf("isolated run_build_cache must never mount host home cache: %+v", b)
		}
	}
	if !foundRunBind {
		t.Fatalf("expected run-scoped go-build bind under %s; binds=%+v", wantPrefix, sb.Binds)
	}
	if wrap := runtime.CCacheWrapperDir(); wrap != "" {
		if sb.Env["CCACHE_DIR"] != "/opt/caches/ccache" || sb.Env["CCACHE_TEMPDIR"] != "/tmp/ccache-tmp" {
			t.Fatalf("expected ccache env when installed; env=%v", sb.Env)
		}
		if len(sb.PrependPathDirs) == 0 || sb.PrependPathDirs[0] != wrap {
			t.Fatalf("expected PrependPathDirs=[%s], got %v", wrap, sb.PrependPathDirs)
		}
	}

	// Node-wide Caches=false overrides RunBuildCache.
	nOff := makeNode(false)
	aOff := nOff.newAttempt(as)
	if err := aOff.create(); err != nil {
		t.Fatal(err)
	}
	dOff, err := aOff.deps()
	if err != nil {
		t.Fatal(err)
	}
	jobOff, _, err := aOff.prepare(context.Background(), dOff)
	if err != nil {
		t.Fatal(err)
	}
	if jobOff.Sandbox.Env["GOCACHE"] != "" || jobOff.Sandbox.Env["CCACHE_DIR"] != "" {
		t.Fatalf("node Caches=false must suppress run_build_cache; env=%v", jobOff.Sandbox.Env)
	}

	// Prune removes expired inactive run caches while preserving active run caches.
	staleDir := filepath.Join(stateDir, "build-cache", "r-stale")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * runBuildCacheTTL)
	_ = os.Chtimes(staleDir, oldTime, oldTime)
	_ = os.Chtimes(wantPrefix, oldTime, oldTime)
	n.attempts[a.id] = a
	n.pruneRunBuildCaches()
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("expected stale inactive run cache to be pruned, err=%v", err)
	}
	if _, err := os.Stat(wantPrefix); err != nil {
		t.Fatalf("active run cache must NOT be pruned: %v", err)
	}

	// Simulate a long-running builder (> runBuildCacheTTL) finishing: touching
	// mtime before removing the attempt keeps the cache alive for downstream stages.
	_ = os.Chtimes(wantPrefix, oldTime, oldTime)
	n.touchRunBuildCache(as.Run)
	delete(n.attempts, a.id)
	n.pruneRunBuildCaches()
	if _, err := os.Stat(wantPrefix); err != nil {
		t.Fatalf("recently-finished run cache must survive handoff prune: %v", err)
	}

	// touchRunBuildCache must not create a directory for a run without one.
	n.touchRunBuildCache("r-never-cached")
	if _, err := os.Stat(filepath.Join(stateDir, "build-cache", "r-never-cached")); !os.IsNotExist(err) {
		t.Fatalf("touchRunBuildCache should not create missing cache dir, err=%v", err)
	}
}

func TestPrepareLoopbackPorts(t *testing.T) {
	n := &Node{
		o: Options{
			Self:   "/bin/swarm",
			Config: config.Node{LoopbackPorts: []int{9000, 9001}},
			Getenv: os.Getenv,
		},
		id:   "n1",
		root: t.TempDir(),
		ctx:  context.Background(),
		log:  testLogger(t, "n1"),
	}
	as := api.Assignment{
		Run:     "r-1",
		Attempt: "r-1-1",
		Task:    model.TaskSpec{ID: "t1", Kind: model.KindAgent, Harness: "fake", Resources: model.Resources{CPU: 1, TimeoutSeconds: 60}},
	}
	a := n.newAttempt(as)
	if err := a.create(); err != nil {
		t.Fatal(err)
	}
	dRun, err := a.deps()
	if err != nil {
		t.Fatal(err)
	}
	job, _, err := a.prepare(context.Background(), dRun)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{9000, 9001} {
		if !slices.Contains(job.Sandbox.LoopbackPorts, want) {
			t.Fatalf("LoopbackPorts = %v, missing %d", job.Sandbox.LoopbackPorts, want)
		}
	}
}
