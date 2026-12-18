package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
)

// The test binary doubles as the programs a unit runs: the fake agent CLI,
// the supervisor and the finalizer.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "_fake-harness":
			os.Exit(harness.RunFake(os.Stdin, os.Stdout, os.Stderr))
		case "_supervise":
			os.Exit(Supervise(context.Background(), spool.Dir(os.Args[2])))
		case "_finish":
			os.Exit(Finish(spool.Dir(os.Args[2]), os.Getenv))
		}
	}
	// Under -race every exiting helper would otherwise sleep 1 s.
	os.Setenv("GORACE", raceEnv[len("GORACE="):])
	os.Exit(m.Run())
}

// raceEnv goes into environments this process does not pass on itself.
const raceEnv = "GORACE=atexit_sleep_ms=0"

func testBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// testLimits are the defaults with short graces, so a test of a hang does
// not wait out the real ones.
func testLimits() limits {
	l := defaultLimits
	l.ioGrace = 200 * time.Millisecond
	l.killGrace = time.Second
	return l
}

// newDir makes an attempt directory holding job; an empty workspace
// defaults to the directory's own.
func newDir(t *testing.T, job spool.Job) spool.Dir {
	t.Helper()
	d := spool.Dir(t.TempDir())
	if err := d.Create(); err != nil {
		t.Fatal(err)
	}
	if job.Sandbox.Workspace == "" {
		job.Sandbox.Workspace = d.Work()
	}
	if err := spool.WriteJSON(d.Job(), job); err != nil {
		t.Fatal(err)
	}
	return d
}

// fakeJob is an unconfined agent job running the fake harness on prompt.
func fakeJob(t *testing.T, prompt string, extraArgv ...string) spool.Job {
	t.Helper()
	p := filepath.Join(t.TempDir(), "prompt")
	writeFile(t, p, prompt)
	return spool.Job{
		Attempt: "a1", Kind: model.KindAgent, Harness: "claude", Unconfined: true, Stdin: p,
		Sandbox: runtime.Sandbox{Argv: append([]string{testBinary(t), "_fake-harness"}, extraArgv...)},
	}
}

// cmdJob is an unconfined job running argv; harness "" makes it a check.
func cmdJob(harnessName string, argv ...string) spool.Job {
	j := spool.Job{Attempt: "a1", Kind: model.KindCheck, Check: "test", Unconfined: true,
		Sandbox: runtime.Sandbox{Argv: argv}}
	if harnessName != "" {
		j.Kind, j.Harness, j.Check = model.KindAgent, harnessName, ""
	}
	return j
}

// superviseJob runs a job in-process and returns its directory and result.
func superviseJob(t *testing.T, job spool.Job, lim limits) (spool.Dir, spool.Result) {
	t.Helper()
	d := newDir(t, job)
	if code := supervise(context.Background(), d, lim); code != 0 {
		t.Fatalf("supervise returned %d", code)
	}
	return d, readResult(t, d)
}

func readResult(t *testing.T, d spool.Dir) spool.Result {
	t.Helper()
	var r spool.Result
	if err := spool.ReadJSON(d.Result(), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func readProgress(t *testing.T, d spool.Dir) spool.Progress {
	t.Helper()
	var p spool.Progress
	if err := spool.ReadJSON(d.Progress(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// streamEvents decodes the stream log.
func streamEvents(t *testing.T, d spool.Dir) []api.LogEvent {
	t.Helper()
	var evs []api.LogEvent
	for line := range strings.Lines(readFile(t, d.Log(api.LogStream))) {
		var ev api.LogEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("stream log line %q: %v", line, err)
		}
		evs = append(evs, ev)
	}
	return evs
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "stream", "testdata", "streams", name))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func wantOutcome(t *testing.T, r spool.Result, outcome model.Outcome, code string) {
	t.Helper()
	if r.Outcome != outcome {
		t.Fatalf("outcome %q, want %q; result %+v error %+v", r.Outcome, outcome, r, r.Error)
	}
	got := ""
	if r.Error != nil {
		got = r.Error.Code
	}
	if got != code {
		t.Fatalf("error %+v, want code %q", r.Error, code)
	}
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// procsWith lists live processes whose command line contains marker.
func procsWith(marker string) []string {
	var found []string
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		if stat, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "stat")); bytes.Contains(stat, []byte(") Z ")) {
			continue // a zombie is already dead
		}
		if bytes.Contains(cmdline, []byte(marker)) {
			found = append(found, e.Name()+": "+string(bytes.ReplaceAll(cmdline, []byte{0}, []byte{' '})))
		}
	}
	return found
}
