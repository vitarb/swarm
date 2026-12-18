package supervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

// The setup command runs first, in the workspace, and the worker sees what
// it left there; its output goes to the output log.
func TestSetup(t *testing.T) {
	t.Parallel()
	const setup = `echo installing; mkdir -p deps && echo ready > deps/marker`
	t.Run("agent", func(t *testing.T) {
		t.Parallel()
		// The worker gives a valid answer only if the marker is there.
		job := cmdJob("claude", "sh", "-c", `test -f deps/marker && cat "$0"`, fixture(t, "claude.jsonl"))
		job.Setup = setup
		d, r := superviseJob(t, job, testLimits())
		wantOutcome(t, r, model.OutcomeDone, "")
		if got := readFile(t, d.Log(api.LogOutput)); got != "installing\n" {
			t.Errorf("output log %q", got)
		}
		if p := readProgress(t, d); p.Phase != "finishing" {
			t.Errorf("progress after the worker: %+v", p)
		}
	})
	t.Run("check", func(t *testing.T) {
		t.Parallel()
		job := cmdJob("", "cat", "deps/marker")
		job.Setup = setup
		d, r := superviseJob(t, job, testLimits())
		wantOutcome(t, r, model.OutcomeDone, "")
		if r.Exit == nil || *r.Exit != 0 {
			t.Errorf("exit %v", r.Exit)
		}
		// One log, setup first: the check's evidence shows how it was set up.
		if got := readFile(t, d.Log(api.LogOutput)); got != "installing\nready\n" {
			t.Errorf("output log %q", got)
		}
	})
}

// A failing setup fails the attempt with code setup and the end of its
// output, scrubbed; the worker never starts.
func TestSetupFails(t *testing.T) {
	t.Parallel()
	const secret = "s3cr3t-0123456789abcdef"
	job := fakeJob(t, "FAKE_WRITE:worker-ran.txt:x\n")
	job.Setup = `echo "fetching with ` + secret + `"; echo "no such package" >&2; exit 7`
	job.Secrets = []string{secret}
	d, r := superviseJob(t, job, testLimits())
	wantOutcome(t, r, model.OutcomeFailed, model.FailSetup)
	want := "setup command failed (exit 7):\nfetching with [REDACTED:secret]\nno such package"
	if r.Error.Message != want || r.Error.Infra {
		t.Errorf("error %+v, want message %q", r.Error, want)
	}
	if r.Exit != nil || r.Answer {
		t.Errorf("result %+v: the worker never ran", r)
	}
	if _, err := os.Stat(filepath.Join(d.Work(), "worker-ran.txt")); err == nil {
		t.Error("the worker ran after a failed setup")
	}
	if strings.Contains(readFile(t, d.Log(api.LogOutput)), secret) {
		t.Error("the output log holds the secret")
	}
	if p := readProgress(t, d); p.Phase != "setup" || p.LastAction != "no such package" {
		t.Errorf("progress %+v", p)
	}
}

// A stop during setup is a stop: no outcome of the supervisor's own, and no
// worker.
func TestSetupTerminated(t *testing.T) {
	t.Parallel()
	job := fakeJob(t, "FAKE_WRITE:worker-ran.txt:x\n")
	job.Setup = "echo started; exec sleep 30"
	d := newDir(t, job)
	sup := exec.Command(testBinary(t), "_supervise", string(d))
	if err := sup.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sup.Process.Kill() })
	waitFor(t, "the setup command", 10*time.Second, func() bool {
		b, _ := os.ReadFile(d.Log(api.LogOutput))
		return string(b) == "started\n"
	})
	start := time.Now()
	if err := sup.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := sup.Wait(); err != nil {
		t.Fatalf("supervisor: %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("took %v to finish after SIGTERM", took)
	}
	r := readResult(t, d)
	if r.Outcome != "" || r.Exit != nil || r.Error != nil {
		t.Errorf("result %+v, want no outcome, exit or error", r)
	}
	if _, err := os.Stat(filepath.Join(d.Work(), "worker-ran.txt")); err == nil {
		t.Error("the worker ran after setup was stopped")
	}
	var p spool.Progress
	if spool.ReadJSON(d.Progress(), &p) != nil || p.Phase != "setup" {
		t.Errorf("progress %+v", p)
	}
}
