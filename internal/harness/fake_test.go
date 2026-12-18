package harness

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/stream"
)

// runFake runs RunFake in-process with its directories under a temp dir.
func runFake(t *testing.T, prompt string) (code int, stdout, stderr string, work, pub string) {
	t.Helper()
	root := t.TempDir()
	work, pub = filepath.Join(root, "work"), filepath.Join(root, "publish")
	mkdir(t, work)
	t.Setenv("SWARM_FAKE_WORKSPACE", work)
	t.Setenv("SWARM_FAKE_PUBLISH", pub)
	var out, errb bytes.Buffer
	code = RunFake(strings.NewReader(prompt), &out, &errb)
	return code, out.String(), errb.String(), work, pub
}

// consume parses a transcript with the Claude stream driver.
func consume(t *testing.T, transcript string) (*stream.Tracker, stream.Outcome, []stream.Event) {
	t.Helper()
	var events []stream.Event
	c := stream.Consumer{Driver: fake{}.Driver(), Hooks: stream.Hooks{Observe: func(ev stream.Event, _ *stream.Progress) {
		events = append(events, ev)
	}}}
	tr, out, err := c.Consume(strings.NewReader(transcript), nil)
	if err != nil {
		t.Fatal(err)
	}
	return tr, out, events
}

func TestFakePrepare(t *testing.T) {
	a, _ := Get("fake", func(string) string { return "1" })
	plan, err := a.Prepare(context.Background(), Request{Prompt: "/a/prompt", Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(plan.Argv, " ") != "/opt/swarm/bin/swarm _fake-harness" || plan.Stdin != "/a/prompt" || plan.Timeout != time.Minute {
		t.Errorf("plan = %+v", plan)
	}
	if st := a.Probe(context.Background(), ProbeOptions{}); !st.Ready {
		t.Errorf("status = %+v", st)
	}
}

func TestFakeDefaultResult(t *testing.T) {
	code, out, _, _, _ := runFake(t, "just a task with no directives\n")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	tr, o, _ := consume(t, out)
	text, err := tr.Validate("events")
	if err != nil || text != "FAKE_OK" || o.FinalText != "FAKE_OK" {
		t.Errorf("final %q %q %v", text, o.FinalText, err)
	}
	if o.Usage.InputTokens.N != 10 || o.Usage.OutputTokens.N != 5 {
		t.Errorf("usage = %+v", o.Usage)
	}
}

func TestFakeWrites(t *testing.T) {
	prompt := strings.Join([]string{
		"Please do this:",
		"  FAKE_WRITE:dir/a.txt:hello: world",
		"FAKE_WRITE_HEX:bin.dat:00ff10",
		"FAKE_PUBLISH:report/out.md:published",
		"FAKE_CHMOD000",
		"FAKE_RESULT:all done",
	}, "\n")
	code, out, _, work, pub := runFake(t, prompt)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "dir", "a.txt")); string(b) != "hello: world\n" {
		t.Errorf("a.txt = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "bin.dat")); !bytes.Equal(b, []byte{0, 0xff, 0x10}) {
		t.Errorf("bin.dat = %x", b)
	}
	if b, _ := os.ReadFile(filepath.Join(pub, "report", "out.md")); string(b) != "published\n" {
		t.Errorf("out.md = %q", b)
	}
	if st, err := os.Stat(filepath.Join(work, "unreadable.txt")); err != nil || st.Mode().Perm() != 0 {
		t.Errorf("unreadable.txt: %v %v", st, err)
	}
	tr, o, events := consume(t, out)
	if text, err := tr.Validate("events"); err != nil || text != "all done" {
		t.Errorf("final %q %v", text, err)
	}
	if o.ToolCalls != 2 || o.LastToolName != "Write" {
		t.Errorf("outcome = %+v", o)
	}
	if events[0].Kind != stream.KindInit {
		t.Errorf("first event = %+v", events[0])
	}
}

func TestFakeToolError(t *testing.T) {
	code, out, _, _, _ := runFake(t, "FAKE_TOOL_ERROR:fatal: something broke\n")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	tr, _, events := consume(t, out)
	var failed *stream.Event
	for i := range events {
		if events[i].Kind == stream.KindToolEnd && events[i].IsError {
			failed = &events[i]
		}
	}
	if failed == nil || failed.ToolName != "Bash" || !strings.Contains(failed.Summary, "fatal: something broke") {
		t.Errorf("tool error event = %+v", failed)
	}
	if text, err := tr.Validate("events"); err != nil || text != "FAKE_OK" {
		t.Errorf("a tool error does not fail the run: %q %v", text, err)
	}
}

// TestFakeShell: FAKE_SH runs in the workspace with the agent's environment,
// reports each command as a Bash call, and a failing command is a tool error
// that does not end the run.
func TestFakeShell(t *testing.T) {
	t.Setenv("FAKE_SH_TEST", "from the env")
	code, out, _, work, _ := runFake(t, strings.Join([]string{
		`FAKE_SH:echo "$FAKE_SH_TEST" > sh.txt; pwd >> sh.txt; echo said: ok`,
		`FAKE_SH:echo refused >&2; exit 3`,
		`FAKE_WRITE:after.txt:still here`,
		`FAKE_RESULT:shell done`,
	}, "\n"))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := readFile(t, filepath.Join(work, "sh.txt")); got != "from the env\n"+work+"\n" {
		t.Errorf("sh.txt = %q", got)
	}
	if got := readFile(t, filepath.Join(work, "after.txt")); got != "still here\n" {
		t.Errorf("the directive after a failed command did not run: %q", got)
	}
	tr, o, events := consume(t, out)
	var ends []stream.Event
	for _, ev := range events {
		if ev.Kind == stream.KindToolEnd && ev.ToolName == "Bash" {
			ends = append(ends, ev)
		}
	}
	if len(ends) != 2 || ends[0].IsError || !ends[1].IsError || ends[1].Text != "refused\nexit status 3" {
		t.Errorf("Bash tool results = %+v", ends)
	}
	if text, err := tr.Validate("events"); err != nil || text != "shell done" || o.FinalText != "shell done" {
		t.Errorf("final %q %q %v", text, o.FinalText, err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFakeResultErrorExit0(t *testing.T) {
	code, out, _, _, _ := runFake(t, "FAKE_RESULT_ERROR_EXIT0\nFAKE_RESULT:never\n")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	tr, o, _ := consume(t, out)
	if !o.ResultIsError || o.LastErrorMsg != "simulated error with rc=0" || tr.LastMessageText != "partial message" {
		t.Errorf("outcome = %+v", o)
	}
}

func TestFakeExitStderrSleep(t *testing.T) {
	start := time.Now()
	code, out, errOut, _, _ := runFake(t, "FAKE_STDERR:warming up\nFAKE_SLEEP:0.2\nFAKE_EXIT:7\nFAKE_RESULT:unreached\n")
	if code != 7 {
		t.Errorf("exit %d", code)
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Error("FAKE_SLEEP did not sleep")
	}
	if errOut != "warming up\n" {
		t.Errorf("stderr = %q", errOut)
	}
	tr, _, _ := consume(t, out)
	if _, err := tr.Validate("events"); err == nil {
		t.Error("FAKE_EXIT still produced a result")
	}
}

func TestFakeOOM(t *testing.T) {
	old := fakeOOMBytes
	fakeOOMBytes = 1 << 20
	defer func() { fakeOOMBytes = old }()
	if code, _, _, _, _ := runFake(t, "FAKE_OOM\n"); code != 0 {
		t.Errorf("exit %d", code)
	}
}

func TestFakeConnect(t *testing.T) {
	// Port 1 on loopback is closed on any sane test machine.
	code, _, _, _, pub := runFake(t, "FAKE_CONNECT:127.0.0.1:1\n")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	b, _ := os.ReadFile(filepath.Join(pub, "net_probe.txt"))
	if !strings.HasPrefix(string(b), "127.0.0.1:1=BLOCKED:") {
		t.Errorf("net_probe.txt = %q", b)
	}
}

func TestFakeMalformed(t *testing.T) {
	code, _, errOut, _, _ := runFake(t, "FAKE_WRITE:no-content\n")
	if code != 2 || !strings.Contains(errOut, "malformed") {
		t.Errorf("exit %d stderr %q", code, errOut)
	}
}

func TestFakePublishFallback(t *testing.T) {
	if isDir("/publish") {
		t.Skip("/publish exists on this machine")
	}
	work := t.TempDir()
	t.Setenv("SWARM_FAKE_WORKSPACE", work)
	t.Setenv("SWARM_FAKE_PUBLISH", "")
	if code := RunFake(strings.NewReader("FAKE_PUBLISH:x:y\n"), &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(work, ".publish", "x")); err != nil {
		t.Error(err)
	}
}

// fakeChild starts the fake harness as a real process (see TestMain).
func fakeChild(t *testing.T, prompt string) (*exec.Cmd, *bufio.Reader) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "SWARM_FAKE_HARNESS_CHILD=1",
		"SWARM_FAKE_WORKSPACE="+t.TempDir(), "SWARM_FAKE_PUBLISH="+t.TempDir())
	cmd.Stdin = strings.NewReader(prompt)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(out)
	if _, err := r.ReadString('\n'); err != nil { // init line: handlers are installed
		t.Fatal(err)
	}
	return cmd, r
}

func TestFakeTerm(t *testing.T) {
	t.Run("default exits 143", func(t *testing.T) {
		cmd, _ := fakeChild(t, "FAKE_SLEEP:5\n")
		cmd.Process.Signal(syscall.SIGTERM)
		err := cmd.Wait()
		if cmd.ProcessState.ExitCode() != 143 {
			t.Errorf("exit = %v", err)
		}
	})
	t.Run("FAKE_IGNORE_TERM keeps running", func(t *testing.T) {
		cmd, r := fakeChild(t, "FAKE_IGNORE_TERM\nFAKE_SLEEP:0.5\nFAKE_RESULT:survived\n")
		time.Sleep(100 * time.Millisecond)
		cmd.Process.Signal(syscall.SIGTERM)
		rest, _ := r.ReadString(0)
		if err := cmd.Wait(); err != nil {
			t.Fatalf("exit = %v", err)
		}
		if !strings.Contains(rest, `"result":"survived"`) {
			t.Errorf("output = %q", rest)
		}
	})
	t.Run("FAKE_EXIT as a process", func(t *testing.T) {
		cmd, _ := fakeChild(t, "FAKE_EXIT:3\n")
		cmd.Wait()
		if cmd.ProcessState.ExitCode() != 3 {
			t.Errorf("exit = %d", cmd.ProcessState.ExitCode())
		}
	})
}
