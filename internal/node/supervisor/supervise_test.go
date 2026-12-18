package supervisor

import (
	"context"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

func TestAgentDone(t *testing.T) {
	t.Parallel()
	d, r := superviseJob(t, fakeJob(t, "FAKE_WRITE:out/a.txt:hello\nFAKE_TOOL_ERROR:nope\nFAKE_RESULT:all good\n"), testLimits())
	wantOutcome(t, r, model.OutcomeDone, "")
	if r.Exit == nil || *r.Exit != 0 || !r.Answer || r.OOM {
		t.Errorf("result %+v", r)
	}
	if got := readFile(t, d.Answer()); got != "all good\n" {
		t.Errorf("answer.md %q", got)
	}
	if r.Usage.InputTokens == nil || *r.Usage.InputTokens != 10 || *r.Usage.OutputTokens != 5 {
		t.Errorf("usage %+v", r.Usage)
	}
	if m := r.Metrics; m.ToolCalls != 2 || m.ToolErrors != 1 || m.DurationMS <= 0 {
		t.Errorf("metrics %+v", m)
	}
	if got := readFile(t, filepath.Join(d.Work(), "out", "a.txt")); got != "hello\n" {
		t.Errorf("workspace file %q", got)
	}
	var kinds []string
	for _, ev := range streamEvents(t, d) {
		kinds = append(kinds, ev.Kind)
		if ev.T.IsZero() {
			t.Errorf("event without a time: %+v", ev)
		}
	}
	for _, k := range []string{"init", "tool_start", "tool_end", "message", "result"} {
		if !slices.Contains(kinds, k) {
			t.Errorf("stream log kinds %q lack %s", kinds, k)
		}
	}
	p := readProgress(t, d)
	if p.Phase != "finishing" || p.ToolCalls != 2 || p.ToolErrors != 1 || p.Output.IsZero() || p.Usage.InputTokens == nil {
		t.Errorf("progress %+v", p)
	}
}

func TestAgentExitNonZero(t *testing.T) {
	t.Parallel()
	d, r := superviseJob(t, fakeJob(t, "FAKE_STDERR:first line\nFAKE_STDERR:boom detail\nFAKE_EXIT:3\n"), testLimits())
	wantOutcome(t, r, model.OutcomeFailed, "exit")
	if r.Exit == nil || *r.Exit != 3 {
		t.Errorf("exit %v", r.Exit)
	}
	if want := "claude exited with status 3: first line\nboom detail"; r.Error.Message != want {
		t.Errorf("message %q, want %q", r.Error.Message, want)
	}
	if got := readFile(t, d.Log(api.LogStderr)); got != "first line\nboom detail\n" {
		t.Errorf("stderr log %q", got)
	}
}

func TestAgentResultError(t *testing.T) {
	t.Parallel()
	d, r := superviseJob(t, fakeJob(t, "FAKE_RESULT_ERROR_EXIT0\n"), testLimits())
	wantOutcome(t, r, model.OutcomeFailed, "result-error")
	if !strings.Contains(r.Error.Message, "simulated error with rc=0") {
		t.Errorf("message %q", r.Error.Message)
	}
	// The partial answer is kept for whoever inspects the failure.
	if !r.Answer || readFile(t, d.Answer()) != "partial message\n" {
		t.Errorf("answer %v %q", r.Answer, readFile(t, d.Answer()))
	}
}

func TestAgentNoOutput(t *testing.T) {
	t.Parallel()
	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	d, r := superviseJob(t, cmdJob("claude", trueBin), testLimits())
	wantOutcome(t, r, model.OutcomeFailed, "no-output")
	if r.Answer {
		t.Error("answer without any text")
	}
	if _, err := os.Stat(d.Answer()); err == nil {
		t.Error("answer.md written")
	}
}

// The real drivers, fed by recorded streams.
func TestAgentFixtures(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		harness, file string
		outcome       model.Outcome
		code, answer  string
	}{
		{"claude", "claude.jsonl", model.OutcomeDone, "", "SWARM_CAPTURE_OK"},
		{"codex", "codex.jsonl", model.OutcomeDone, "", "SWARM_CAPTURE_OK"},
		{"agy", "agy.jsonl", model.OutcomeDone, "", "SWARM_CAPTURE_OK"},
		{"pi", "synthetic_pi_success.jsonl", model.OutcomeDone, "", "Pi finished."},
		{"codex", "synthetic_codex_no_turn_completed.jsonl", model.OutcomeFailed, "incomplete", "Working on it..."},
		{"pi", "pi_error.jsonl", model.OutcomeFailed, "result-error", ""},
	} {
		t.Run(c.file, func(t *testing.T) {
			t.Parallel()
			d, r := superviseJob(t, cmdJob(c.harness, "cat", fixture(t, c.file)), testLimits())
			wantOutcome(t, r, c.outcome, c.code)
			if c.answer != "" && !strings.Contains(readFile(t, d.Answer()), c.answer) {
				t.Errorf("answer %q lacks %q", readFile(t, d.Answer()), c.answer)
			}
			if c.code == "incomplete" && !strings.Contains(r.Error.Message, "turn.completed") {
				t.Errorf("message %q", r.Error.Message)
			}
			if len(streamEvents(t, d)) == 0 {
				t.Error("empty stream log")
			}
		})
	}
}

func TestSecretsNeverReachTheSpool(t *testing.T) {
	t.Parallel()
	// The fake's JSON output escapes "<" as a \u sequence, so on stdout the
	// secret is found only by scrubbing the decoded strings. And a secret
	// the driver cuts in half for a summary must be scrubbed before the cut:
	// look for its start too, raw and escaped.
	const secret = "tok<en>-0123456789abcdef"
	escaped := "tok\\" + "u003ce"
	check := func(t *testing.T, d spool.Dir) {
		t.Helper()
		err := filepath.WalkDir(d.Spool(), func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			if b := readFile(t, path); strings.Contains(b, secret[:5]) || strings.Contains(b, escaped) {
				t.Errorf("%s holds the secret:\n%s", path, b)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Run("agent", func(t *testing.T) {
		t.Parallel()
		// The Write tool's summary is cut at 160 characters, inside the secret.
		long := strings.Repeat("p", 145) + secret
		job := fakeJob(t, "FAKE_WRITE:"+long+":x\nFAKE_STDERR:stderr says "+secret+
			"\nFAKE_TOOL_ERROR:tool saw "+secret+"\nFAKE_RESULT:the answer is "+secret+"\n")
		job.Secrets = []string{secret}
		d, r := superviseJob(t, job, testLimits())
		wantOutcome(t, r, model.OutcomeDone, "")
		check(t, d)
		if a := readFile(t, d.Answer()); a != "the answer is [REDACTED:secret]\n" {
			t.Errorf("answer %q", a)
		}
		if s := readFile(t, d.Log(api.LogStderr)); !strings.Contains(s, "[REDACTED:secret]") {
			t.Errorf("stderr log %q", s)
		}
	})
	t.Run("failed agent", func(t *testing.T) {
		t.Parallel()
		job := fakeJob(t, "FAKE_STDERR:"+secret+"\nFAKE_EXIT:1\n")
		job.Secrets = []string{secret}
		d, r := superviseJob(t, job, testLimits())
		wantOutcome(t, r, model.OutcomeFailed, "exit")
		check(t, d)
	})
	t.Run("check", func(t *testing.T) {
		t.Parallel()
		job := cmdJob("", "sh", "-c", `echo "out $0"; echo "err $0" >&2; exit 1`, secret)
		job.Secrets = []string{secret}
		d, r := superviseJob(t, job, testLimits())
		wantOutcome(t, r, model.OutcomeFailed, "exit")
		check(t, d)
	})
}

const (
	claudeInit   = `{"type":"system","subtype":"init","session_id":"s","model":"m"}`
	claudeText   = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}`
	claudeResult = `{"type":"result","subtype":"success","is_error":false,"result":"done"}`
)

func TestOversizedLines(t *testing.T) {
	t.Parallel()
	transcript := filepath.Join(t.TempDir(), "t.jsonl")
	huge := `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("x", 100<<10) + `"}]}}`
	writeFile(t, transcript, strings.Join([]string{claudeInit, huge, claudeText, claudeResult}, "\n")+"\n")
	lim := testLimits()
	lim.maxLineBytes = 1 << 10
	d, r := superviseJob(t, cmdJob("claude", "sh", "-c", `cat "$0"; head -c 50000 /dev/zero | tr '\0' y >&2`, transcript), lim)
	wantOutcome(t, r, model.OutcomeDone, "")
	for line := range strings.Lines(readFile(t, d.Log(api.LogStream))) {
		if len(line) > 1<<10 {
			t.Errorf("stream log line of %d bytes", len(line))
		}
	}
	stderr := readFile(t, d.Log(api.LogStderr))
	if want := strings.Repeat("y", lim.lineChars) + "... [truncated]\n"; stderr != want {
		t.Errorf("stderr log has %d bytes, want one bounded line", len(stderr))
	}
}

// Past a cap a log gets one marker and nothing more, and the worker is
// still read to its end: it never blocks, and its result still counts.
func TestLogCaps(t *testing.T) {
	t.Parallel()
	lim := testLimits()
	lim.streamLog, lim.stderrLog, lim.outputLog = 4096, 4096, 4096
	capped := func(t *testing.T, path, marker string, limit int64) {
		t.Helper()
		b := readFile(t, path)
		if !strings.HasSuffix(b, marker) || strings.Count(b, marker) != 1 {
			t.Fatalf("%s does not end in one marker %q: ...%q", path, marker, b[max(0, len(b)-200):])
		}
		if int64(len(b)-len(marker)) > limit {
			t.Errorf("%s holds %d bytes past its cap", path, int64(len(b)-len(marker))-limit)
		}
	}
	t.Run("agent", func(t *testing.T) {
		t.Parallel()
		// 200 KiB of stderr: far more than a pipe holds.
		script := `yes "$0" | head -n 2000; echo "$1"; yes stderr-line | head -n 20000 >&2`
		d, r := superviseJob(t, cmdJob("claude", "sh", "-c", script, claudeText, claudeResult), lim)
		wantOutcome(t, r, model.OutcomeDone, "")
		capped(t, d.Log(api.LogStream), streamMarker(4096), 4096)
		capped(t, d.Log(api.LogStderr), textMarker(4096), 4096)
	})
	t.Run("check", func(t *testing.T) {
		t.Parallel()
		d, r := superviseJob(t, cmdJob("", "sh", "-c", "yes 0123456789 | head -n 50000"), lim)
		wantOutcome(t, r, model.OutcomeDone, "")
		capped(t, d.Log(api.LogOutput), textMarker(4096), 4096)
	})
}

func TestStdin(t *testing.T) {
	t.Parallel()
	in := filepath.Join(t.TempDir(), "in")
	writeFile(t, in, "hello stdin\n")
	job := cmdJob("", "cat")
	job.Stdin = in
	d, r := superviseJob(t, job, testLimits())
	wantOutcome(t, r, model.OutcomeDone, "")
	if got := readFile(t, d.Log(api.LogOutput)); got != "hello stdin\n" {
		t.Errorf("output %q", got)
	}
	// Without one, stdin is /dev/null: cat ends at once.
	d, r = superviseJob(t, cmdJob("", "cat"), testLimits())
	wantOutcome(t, r, model.OutcomeDone, "")
	if got := readFile(t, d.Log(api.LogOutput)); got != "" {
		t.Errorf("output %q", got)
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	d, r := superviseJob(t, cmdJob("", "sh", "-c", "echo out; echo err >&2; echo; exit 4"), testLimits())
	wantOutcome(t, r, model.OutcomeFailed, "exit")
	if r.Exit == nil || *r.Exit != 4 || r.Error.Message != "exit status 4" {
		t.Errorf("result %+v error %+v", r, r.Error)
	}
	if got := readFile(t, d.Log(api.LogOutput)); got != "out\nerr\n\n" {
		t.Errorf("output %q", got)
	}
	if p := readProgress(t, d); p.Phase != "running" || p.LastAction != "err" || p.Output.IsZero() {
		t.Errorf("progress %+v", p)
	}
	if _, err := os.Stat(d.Log(api.LogStream)); err == nil {
		t.Error("a check wrote a stream log")
	}
}

func TestCheckSignalExit(t *testing.T) {
	t.Parallel()
	_, r := superviseJob(t, cmdJob("", "sh", "-c", "kill -KILL $$"), testLimits())
	wantOutcome(t, r, model.OutcomeFailed, "exit")
	if r.Exit == nil || *r.Exit != 137 {
		t.Errorf("exit %v, want 128+9", r.Exit)
	}
}

func TestGrandchildHoldingStdout(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, pidFile))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	start := time.Now()
	_, r := superviseJob(t, cmdJob("claude", "sh", "-c", `sleep 30 & echo $! > "$0"; cat "$1"`, pidFile, fixture(t, "claude.jsonl")), testLimits())
	wantOutcome(t, r, model.OutcomeDone, "")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v: waited on the grandchild", d)
	}
}

func TestCannotStart(t *testing.T) {
	t.Parallel()
	infra := func(t *testing.T, r spool.Result, want string) {
		t.Helper()
		wantOutcome(t, r, model.OutcomeFailed, model.FailInfra)
		if !r.Error.Infra || !strings.Contains(r.Error.Message, want) {
			t.Errorf("error %+v, want an infra failure mentioning %q", r.Error, want)
		}
	}
	t.Run("no job", func(t *testing.T) {
		d := spool.Dir(t.TempDir())
		if code := supervise(t.Context(), d, testLimits()); code != 0 {
			t.Fatalf("supervise returned %d", code)
		}
		infra(t, readResult(t, d), "reading the job")
	})
	t.Run("garbled job", func(t *testing.T) {
		d := newDir(t, spool.Job{})
		writeFile(t, d.Job(), "{not json")
		if code := supervise(t.Context(), d, testLimits()); code != 0 {
			t.Fatalf("supervise returned %d", code)
		}
		infra(t, readResult(t, d), "reading the job")
	})
	t.Run("command not found", func(t *testing.T) {
		_, r := superviseJob(t, cmdJob("", "/nonexistent/check"), testLimits())
		infra(t, r, "/nonexistent/check")
		if r.Exit != nil {
			t.Errorf("exit %v for a command that never ran", *r.Exit)
		}
	})
	t.Run("unknown harness", func(t *testing.T) {
		_, r := superviseJob(t, cmdJob("nosuch", "true"), testLimits())
		infra(t, r, "nosuch")
	})
	t.Run("missing stdin", func(t *testing.T) {
		job := cmdJob("", "cat")
		job.Stdin = "/nonexistent/stdin"
		_, r := superviseJob(t, job, testLimits())
		infra(t, r, "/nonexistent/stdin")
	})
}

// A SIGTERM from systemd ends the run promptly with a result but no
// outcome, and takes the worker with it, also one that ignores SIGTERM.
func TestTerminated(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, prompt string
		within       time.Duration
	}{
		{"worker exits on TERM", "FAKE_SLEEP:30\n", 2 * time.Second},
		{"worker ignores TERM", "FAKE_IGNORE_TERM\nFAKE_SLEEP:30\n", defaultLimits.killGrace + 2*time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			marker := "marker-" + strconv.FormatInt(time.Now().UnixNano(), 36)
			d := newDir(t, fakeJob(t, c.prompt, marker))
			sup := exec.Command(testBinary(t), "_supervise", string(d))
			if err := sup.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sup.Process.Kill() })
			waitFor(t, "the worker's init event", 10*time.Second, func() bool {
				var p spool.Progress
				return spool.ReadJSON(d.Progress(), &p) == nil && p.Phase == "running"
			})
			start := time.Now()
			if err := sup.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if err := sup.Wait(); err != nil {
				t.Fatalf("supervisor: %v", err)
			}
			if took := time.Since(start); took > c.within {
				t.Errorf("took %v to finish after SIGTERM", took)
			}
			r := readResult(t, d)
			if r.Outcome != "" || r.Exit != nil || r.Error != nil || r.Finished.IsZero() {
				t.Errorf("result %+v, want no outcome, exit or error", r)
			}
			if left := procsWith(marker); len(left) != 0 {
				t.Errorf("worker still running: %q", left)
			}
		})
	}
}

// A Setpgid sandbox command (pasta + outer bwrap) must tear down its full
// process group on cancellation, both when the leader exits on SIGTERM while a
// same-PGID child holds stdout open (Ubuntu AppArmor blocking pdeath_signal)
// and when the leader ignores SIGTERM past killGrace.
func TestRunCommandKillsProcessGroupOnCancel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		script func(sleepArg string) string
	}{
		{
			name: "leader exits leaving same-pgid child holding stdout",
			script: func(sleepArg string) string {
				return "sleep " + sleepArg + " & echo ready; wait"
			},
		},
		{
			name: "leader ignores SIGTERM past killGrace",
			script: func(sleepArg string) string {
				return "trap '' TERM; sleep " + sleepArg + " & echo ready; wait"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sleepArg := "300." + strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", tc.script(sleepArg))
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = 100 * time.Millisecond

			r := &run{
				job: spool.Job{Unconfined: true},
				lim: limits{killGrace: 100 * time.Millisecond, ioGrace: 4 * time.Second},
			}
			ready := make(chan struct{})
			go func() {
				<-ready
				cancel()
			}()
			start := time.Now()
			_, terminated, err := r.runCommand(ctx, cmd, func(rd io.Reader) {
				buf := make([]byte, 64)
				for {
					n, err := rd.Read(buf)
					if n > 0 && strings.Contains(string(buf[:n]), "ready") {
						select {
						case <-ready:
						default:
							close(ready)
						}
					}
					if err != nil {
						return
					}
				}
			}, nil)
			if err != nil {
				t.Fatalf("runCommand: %v", err)
			}
			if !terminated {
				t.Errorf("terminated = false, want true")
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("runCommand took %v (stalled on surviving child / ioGrace)", took)
			}
			waitFor(t, "process group children to die", 2*time.Second, func() bool {
				return len(procsWith(sleepArg)) == 0
			})
		})
	}
}
