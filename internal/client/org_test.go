package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node"
)

// Agent organizations end to end: managers inside real attempts run the real
// swarm CLI (FAKE_SH lines of the fake harness), exactly as an agent would,
// against a real server and node. The Lead is a Session.

// swarmBuilt is the swarm binary, built once per test binary: a manager's
// shell runs it as `swarm`, and the node runs it as supervisor, finalizer and
// fake harness.
var swarmBuilt struct {
	once     sync.Once
	dir, bin string
	err      error
	out      []byte
}

func swarmBinary(t *testing.T) string {
	t.Helper()
	swarmBuilt.once.Do(func() {
		if swarmBuilt.dir, swarmBuilt.err = os.MkdirTemp("", "swarm-bin-"); swarmBuilt.err != nil {
			return
		}
		swarmBuilt.bin = filepath.Join(swarmBuilt.dir, "swarm")
		cmd := exec.Command("go", "build", "-o", swarmBuilt.bin, "github.com/vitarb/swarm/cmd/swarm")
		// The build caches live under the real HOME; TestMain moved it away.
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "HOME="+buildHome, "XDG_CACHE_HOME=", "XDG_CONFIG_HOME=")
		swarmBuilt.out, swarmBuilt.err = cmd.CombinedOutput()
	})
	if swarmBuilt.err != nil {
		t.Fatalf("go build: %v\n%s", swarmBuilt.err, swarmBuilt.out)
	}
	return swarmBuilt.bin
}

// orgEnv is a test environment whose agents can run `swarm`: the built
// binary is the node's own and first on PATH, as /opt/swarm/bin is in a
// sandbox. The rest of PATH has git and sh and no agent CLI.
func orgEnv(t *testing.T, files map[string]string) (*testEnv, string) {
	t.Helper()
	bin := swarmBinary(t)
	t.Setenv("PATH", filepath.Dir(bin)+":/usr/bin:/bin")
	return newEnv(t, files), bin
}

// orgNode starts a node on the fake runtime that runs jobs with the built
// binary; edit adjusts its options.
func (e *testEnv) orgNode(name, bin string, edit func(*node.Options)) {
	e.t.Helper()
	o := e.nodeOptions(name, bin)
	if edit != nil {
		edit(&o)
	}
	e.runNode(o)
}

// script is a fake-harness prompt, one directive per line.
func script(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

// logOf is an agent's log, for failure messages.
func (e *testEnv) logOf(s *Session, id string) string {
	in, err := s.Inspect(e.ctx, InspectRequest{ID: id, View: ViewLog})
	if err != nil {
		return "(no log: " + err.Error() + ")"
	}
	return in.Text
}

// diffOf is an agent's patch as text.
func (e *testEnv) diffOf(s *Session, id string) string {
	e.t.Helper()
	in, err := s.Inspect(e.ctx, InspectRequest{ID: id, View: ViewDiff})
	if err != nil {
		e.t.Fatal(err)
	}
	return in.Text
}

// teamManager spawns two children that write different files, waits for
// both, pulls both, and adds a file of its own.
var teamManager = []string{
	`FAKE_SH:swarm spawn --harness fake "FAKE_WRITE:one.txt:from the first child" && swarm spawn --harness fake "FAKE_WRITE:two.txt:from the second child"`,
	`FAKE_SH:swarm wait --all --timeout 60`,
	`FAKE_SH:swarm pull m.1 && swarm pull m.2`,
	`FAKE_WRITE:mine.txt:from the manager`,
	`FAKE_RESULT:merged both`,
}

// TestTeam: a two-level team on the fake runtime.
func TestTeam(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "x\n"})
	e.orgNode("n1", bin, nil)
	checkTeam(e)
}

// checkTeam runs teamManager under the Lead and checks the whole round trip:
// the tree of agents, the Lead's single report with a rollup, the merged
// patch, the recorded pulls, and the apply. first are directives the
// manager runs before its work; they must not change the workspace.
func checkTeam(e *testEnv, first ...string) {
	t := e.t
	s := e.session("lead")
	task := script(append(first, teamManager...)...)
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "m", Task: task, Harness: "fake", MaxChildren: new(2)}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 120})
	if err != nil {
		t.Fatal(err)
	}
	if res.TimedOut || len(res.Settled) != 1 || len(res.Messages) != 0 {
		t.Fatalf("the Lead's wait: %+v\n%s", res, e.logOf(s, "m"))
	}
	m := res.Settled[0]
	if m.ID != "m" || m.State != "done" || m.Patch == nil || m.Patch.Files != 3 || m.Summary != "merged both" ||
		m.Children["done"] != 2 || len(m.Children) != 1 {
		t.Fatalf("manager %+v (patch %+v)\n%s", m, m.Patch, e.logOf(s, "m"))
	}
	// The children are reported in the rollup, not on their own.
	if again, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 5}); err != nil || len(again.Settled) != 0 || again.TimedOut {
		t.Errorf("a second wait: %+v %v", again, err)
	}

	agents, err := s.Agents(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	parents := map[string]string{}
	for _, ag := range agents {
		parents[ag.ID] = ag.Parent
	}
	if len(parents) != 3 || parents["m"] != "" || parents["m.1"] != "m" || parents["m.2"] != "m" {
		t.Errorf("the agents and their parents: %v", parents)
	}

	f, _, err := s.lookup(e.ctx, "m")
	if err != nil {
		t.Fatal(err)
	}
	fin := f.view.Run.Attempt(f.task.Winner).Result
	var pulled []string
	for _, p := range fin.Pulled {
		pulled = append(pulled, string(p.Task))
	}
	slices.Sort(pulled)
	if !slices.Equal(pulled, []string{"m.1", "m.2"}) {
		t.Errorf("the manager's finished record lists pulls %v", fin.Pulled)
	}

	ap, err := s.Apply(e.ctx, ApplyRequest{ID: "m", ExpectedSHA: m.Patch.SHA})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ap.Paths, []string{"mine.txt", "one.txt", "two.txt"}) {
		t.Errorf("apply: %+v", ap)
	}
	for p, want := range map[string]string{"one.txt": "from the first child\n", "two.txt": "from the second child\n", "mine.txt": "from the manager\n"} {
		if got := readFile(t, filepath.Join(e.repo, p)); got != want {
			t.Errorf("%s = %q", p, got)
		}
	}
}

// untilTask long-polls an agent's run until cond holds for it.
func (e *testEnv) untilTask(s *Session, id, what string, cond func(found) bool) found {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		f, _, err := s.lookup(e.ctx, id)
		if err != nil {
			e.t.Fatal(err)
		}
		if cond(f) {
			return f
		}
		e.api.Run(e.ctx, f.view.Run.ID, f.view.Version, 5*time.Second)
	}
	e.t.Fatalf("timed out waiting for %s to be %s", id, what)
	return found{}
}

// TestNoDeadlockOnWaits: on a node with two slots, two managers each spawn
// a child and wait for it. Waiting managers give their slots up, so the
// children run and all four finish.
func TestNoDeadlockOnWaits(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "x\n"})
	e.orgNode("n1", bin, func(o *node.Options) { o.Config.MaxTasks = 2 })
	gate := filepath.Join(t.TempDir(), "go")
	s := e.session("lead")
	for _, id := range []string{"m1", "m2"} {
		task := script(
			`FAKE_SH:swarm spawn --harness fake "FAKE_SH:while [ ! -e `+gate+` ]; do sleep 0.05; done"`,
			`FAKE_SH:swarm wait --all --timeout 60`,
			`FAKE_RESULT:`+id+` done`,
		)
		if _, err := s.Spawn(e.ctx, SpawnRequest{ID: id, Task: task, Harness: "fake", MaxChildren: new(1)}); err != nil {
			t.Fatal(err)
		}
	}
	// Both managers wait while both children hold the node's two slots.
	for _, id := range []string{"m1", "m2"} {
		ag := e.until(s, id, "waiting for a running child", func(a Agent) bool {
			return a.Activity != nil && a.Activity.Waiting && a.Children["running"] == 1
		})
		if ag.State != "running" || ag.Activity.Phase != "waiting" {
			t.Errorf("%s while it waits: %s %+v", id, ag.State, ag.Activity)
		}
	}
	agents, err := s.Agents(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ag := range agents {
		if ag.State != "running" {
			t.Errorf("%s is %s (%s) while the managers wait", ag.ID, ag.State, ag.Why)
		}
	}
	writeFile(t, gate, "")
	res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
	if err != nil || res.TimedOut || len(res.Settled) != 2 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	for _, ag := range res.Settled {
		if ag.State != "done" || ag.Children["done"] != 1 {
			t.Errorf("%s: %s, children %v\n%s", ag.ID, ag.State, ag.Children, e.logOf(s, ag.ID))
		}
	}
}

// refusal is a shell line that tries a spawn and records its stderr and
// exit code in file, in the workspace.
func refusal(file string) string {
	return `FAKE_SH:swarm spawn --harness fake FAKE_RESULT:never 2>` + file + `; echo "exit $?" >>` + file
}

// added is the content a patch adds to path.
func added(diff, path string) string {
	_, rest, ok := strings.Cut(diff, "+++ b/"+path+"\n")
	if !ok {
		return ""
	}
	var b strings.Builder
	for line := range strings.Lines(rest) {
		if strings.HasPrefix(line, "diff --git") {
			break
		}
		if l, ok := strings.CutPrefix(line, "+"); ok {
			b.WriteString(l)
		}
	}
	return b.String()
}

// TestBudgets: a spawn beyond max_children, one by an agent that was not
// allowed to delegate, and one below max_depth are refused; the agent's shell
// sees a failed command and why on stderr.
func TestBudgets(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "x\n"})
	e.orgNode("n1", bin, nil)
	s := e.session("lead")
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "solo", Task: script(refusal("refused.txt")), Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	m := script(
		// The child may delegate too, but its child would be a third level.
		`FAKE_SH:swarm spawn --harness fake --max-children 1 '`+refusal("deep.txt")+`'`,
		refusal("over.txt"),
		`FAKE_SH:swarm wait --all --timeout 60 && swarm pull m.1`,
	)
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "m", Task: m, Harness: "fake", MaxChildren: new(1)}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60}); err != nil || len(res.Settled) != 2 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	solo, md := e.diffOf(s, "solo"), e.diffOf(s, "m")
	for _, c := range []struct{ got, want string }{
		{added(solo, "refused.txt"), "swarm: over budget: task solo.1: solo may not start agents of its own (its max_children is 0)"},
		{added(md, "over.txt"), "swarm: over budget: task m.2: m already has as many agents as its max_children = 1 allows"},
		{added(md, "deep.txt"), "swarm: over budget: task m.1.1: depth 3 exceeds policy.max_depth = 2"},
	} {
		if c.got != c.want+"; an agent cannot raise its budget, so do this part yourself\nexit 1\n" {
			t.Errorf("refused spawn:\n%s\nwant %q, the advice and exit 1", c.got, c.want)
		}
	}
	agents, _ := s.Agents(e.ctx)
	if len(agents) != 3 {
		t.Errorf("agents %+v; want solo, m and m.1", agents)
	}
}

// TestMaxTasks: the run's max_tasks counts agents at every level.
func TestMaxTasks(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "x\n", "swarm.toml": defaultProject + "[policy]\nmax_tasks = 2\n"})
	e.orgNode("n1", bin, nil)
	s := e.session("lead")
	m := script(`FAKE_SH:swarm spawn --harness fake FAKE_RESULT:first`, refusal("over.txt"))
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "m", Task: m, Harness: "fake", MaxChildren: new(2)}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60}); err != nil || len(res.Settled) != 1 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	got := added(e.diffOf(s, "m"), "over.txt")
	if want := "swarm: over budget: task m.2: the run already holds policy.max_tasks = 2 agents"; !strings.HasPrefix(got, want+"; ") || !strings.HasSuffix(got, "\nexit 1\n") {
		t.Errorf("refused spawn:\n%s\nwant it to start with %q and end with exit 1", got, want)
	}
	// The Lead is told where the limit is set; waiting would free nothing.
	_, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_RESULT:third", Harness: "fake"})
	mustErr(t, err, "over budget: task a1: the run already holds policy.max_tasks = 2 agents; raise it under [policy] in swarm.toml")
}

// waitForNode returns once the server lists the node. Registration has no
// event to wait on.
func (e *testEnv) waitForNode(name string) {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		nodes, err := e.api.Nodes(e.ctx)
		if err == nil && slices.ContainsFunc(nodes, func(n api.NodeView) bool { return string(n.ID) == name }) {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("node %s did not register: %v", name, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestUnplaceableChild: a child no node could ever run is refused when the
// manager spawns it, with the server's reason and what to do, and the
// manager goes on without it.
func TestUnplaceableChild(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "x\n"})
	e.orgNode("n1", bin, nil)
	e.waitForNode("n1")
	s := e.session("lead")
	m := script(
		`FAKE_SH:swarm spawn --harness claude FAKE_RESULT:never 2> refused.txt; echo "exit $?" >> refused.txt`,
		`FAKE_RESULT:went on without it`,
	)
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "m", Task: m, Harness: "fake", MaxChildren: new(1)}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 1 || res.Settled[0].State != "done" || len(res.Settled[0].Children) != 0 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	want := "swarm: no machine can run claude (n1: not installed); ready here: fake — pass a harness that is ready, or install claude\nexit 1\n"
	if got := added(e.diffOf(s, "m"), "refused.txt"); got != want {
		t.Errorf("the manager's spawn said %q, want %q", got, want)
	}
}

// TestCancelManager: cancelling a manager stops its running children.
func TestCancelManager(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "x\n"})
	e.orgNode("n1", bin, nil)
	s := e.session("lead")
	m := script(`FAKE_SH:swarm spawn --harness fake FAKE_SLEEP:60`, `FAKE_SH:swarm wait --all --timeout 60`)
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "m", Task: m, Harness: "fake", MaxChildren: new(1)}); err != nil {
		t.Fatal(err)
	}
	e.until(s, "m", "running with a running child", func(a Agent) bool { return a.Children["running"] == 1 })
	if _, err := s.Cancel(e.ctx, CancelRequest{ID: "m"}); err != nil {
		t.Fatal(err)
	}
	// The child is stopped where it runs. The manager may beat its own stop:
	// its wait returns as soon as the child is cancelled, and it has nothing
	// left to do.
	for _, id := range []string{"m", "m.1"} {
		f := e.untilTask(s, id, "ended", func(f found) bool {
			a := f.task.Current()
			return a != nil && a.Result != nil
		})
		a := f.task.Current()
		if f.task.State != model.StateCancelled || (id == "m.1" && a.Result.Outcome != model.OutcomeStopped) {
			t.Errorf("%s: %s, its attempt %s", id, f.task.State, a.Result.Outcome)
		}
	}
}

// TestQuestionUpTheTree: a child asks its manager, which is waiting for it;
// the manager reads the question from its wait, answers it, and the child's
// ask returns the answer.
func TestQuestionUpTheTree(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "x\n"})
	e.orgNode("n1", bin, nil)
	s := e.session("lead")
	child := `FAKE_SH:swarm ask --to parent which file should I edit > answer.txt`
	m := script(
		`FAKE_SH:swarm spawn --harness fake '`+child+`'`,
		`FAKE_SH:swarm wait --timeout 60 > asked.txt`,
		// The wait prints a ready-made reply line; fill in the answer.
		`FAKE_SH:reply=$(sed -n "s/^  answer with: \(.*\) '\.\.\.'$/\1/p" asked.txt) && test -n "$reply" && $reply "edit main.go"`,
		`FAKE_SH:swarm wait --all --timeout 60 && swarm pull m.1`,
		`FAKE_RESULT:answered`,
	)
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "m", Task: m, Harness: "fake", MaxChildren: new(1)}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 1 || len(res.Messages) != 0 {
		t.Fatalf("wait: %+v %v; the question was for m, not the Lead", res, err)
	}
	diff := e.diffOf(s, "m")
	if got := added(diff, "answer.txt"); got != "edit main.go\n" {
		t.Errorf("the child's ask returned %q\n%s\n%s", got, diff, e.logOf(s, "m"))
	}
	if asked := added(diff, "asked.txt"); !strings.Contains(asked, "question from m.1: which file should I edit") {
		t.Errorf("the manager's wait said:\n%s", asked)
	}
}

// TestManagerMixedChildOutcomes verifies that a concurrent writable owner
// accounts for done, failed, and empty-diff children cleanly while preserving
// its own concurrent work and pulling the successful child.
func TestManagerMixedChildOutcomes(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "x\n"})
	e.orgNode("n1", bin, nil)
	s := e.session("lead")
	m := script(
		`FAKE_SH:swarm spawn --harness fake "FAKE_WRITE:good.txt:ok" && swarm spawn --harness fake "FAKE_RESULT:empty-noop" && swarm spawn --harness fake "FAKE_EXIT:1"`,
		`FAKE_WRITE:owner.txt:from owner`,
		`FAKE_SH:swarm wait --all --timeout 60`,
		`FAKE_SH:swarm pull m.1`,
		`FAKE_RESULT:handled mixed children`,
	)
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "m", Task: m, Harness: "fake", MaxChildren: new(3)}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 90})
	if err != nil || res.TimedOut || len(res.Settled) != 1 {
		t.Fatalf("wait: %+v %v\n%s", res, err, e.logOf(s, "m"))
	}
	ag := res.Settled[0]
	if ag.State != "done" || ag.Children["done"] != 2 || ag.Children["failed"] != 1 {
		t.Fatalf("unexpected manager rollup: state=%s children=%v\n%s", ag.State, ag.Children, e.logOf(s, "m"))
	}
	diff := e.diffOf(s, "m")
	if got := added(diff, "good.txt"); got != "ok\n" {
		t.Errorf("good.txt = %q", got)
	}
	if got := added(diff, "owner.txt"); got != "from owner\n" {
		t.Errorf("owner.txt = %q", got)
	}
}
