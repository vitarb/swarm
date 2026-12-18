package harness

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/stream"
)

// fake is a deterministic stand-in harness for tests above this layer. Its
// CLI side is RunFake, run in the sandbox as `swarm _fake-harness`; it
// speaks Claude's stream-json so the Claude driver parses it.
type fake struct{}

func (fake) Name() string          { return "fake" }
func (fake) Driver() stream.Driver { return newDriver("claude") }

func (fake) Probe(context.Context, ProbeOptions) Status {
	return Status{Installed: true, Ready: true, Version: "fake"}
}

// Prepare ignores the configured binary and extra arguments.
func (fake) Prepare(_ context.Context, r Request) (*Plan, error) {
	return &Plan{
		Argv:    []string{"/opt/swarm/bin/swarm", "_fake-harness"},
		Stdin:   r.Prompt,
		Timeout: r.Timeout,
	}, nil
}

// fakeOOMBytes is what FAKE_OOM allocates; tests shrink it.
var fakeOOMBytes = 512 << 20

// RunFake is the fake harness CLI. It reads the prompt from stdin and obeys
// one directive per line:
//
//	FAKE_WRITE:<path>:<text>      write <text>\n to <path> in the workspace
//	FAKE_WRITE_HEX:<path>:<hex>   write raw bytes to <path> in the workspace
//	FAKE_PUBLISH:<path>:<text>    write <text>\n to <path> under the publish dir
//	FAKE_SLEEP:<seconds>          sleep
//	FAKE_STDERR:<text>            print <text> on stderr
//	FAKE_TOOL_ERROR:<text>        report a failed Bash tool call
//	FAKE_CONNECT:<host>:<port>    try a TCP connection; result in <publish>/net_probe.txt
//	FAKE_SH:<command line>        run /bin/sh -c <command line> in the workspace with the
//	                              agent's environment, reported as a Bash tool call (the
//	                              output's tail as its result, an error if it exits
//	                              non-zero); either way the next directive follows
//	FAKE_EXIT:<code>              exit at once with <code>, no result
//	FAKE_OOM                      allocate and touch 512 MiB
//	FAKE_IGNORE_TERM              (anywhere) ignore SIGTERM; otherwise SIGTERM exits 143
//	FAKE_CHMOD000                 create an unreadable unreadable.txt in the workspace
//	FAKE_RESULT:<text>            final answer (default FAKE_OK)
//	FAKE_RESULT_ERROR_EXIT0       emit a message and an error result, then exit 0
//
// Paths are relative to the working directory (/workspace in the sandbox)
// or SWARM_FAKE_WORKSPACE, and to /publish or SWARM_FAKE_PUBLISH; without
// either publish location it uses <workspace>/.publish.
func RunFake(stdin io.Reader, stdout, stderr io.Writer) int {
	raw, err := io.ReadAll(stdin)
	if err != nil {
		fmt.Fprintln(stderr, "fake harness: reading the prompt:", err)
		return 2
	}
	prompt := string(raw)
	work := os.Getenv("SWARM_FAKE_WORKSPACE")
	if work == "" {
		work = "."
	}
	pub := os.Getenv("SWARM_FAKE_PUBLISH")
	if pub == "" {
		pub = "/publish"
		if !isDir(pub) {
			pub = filepath.Join(work, ".publish")
		}
	}

	terms := make(chan os.Signal, 1)
	signal.Notify(terms, syscall.SIGTERM)
	defer signal.Stop(terms)
	ignoreTerm := strings.Contains(prompt, "FAKE_IGNORE_TERM")
	go func() {
		for range terms {
			if !ignoreTerm {
				os.Exit(143)
			}
		}
	}()

	f := &fakeRun{out: stdout}
	f.emit(map[string]any{"type": "system", "subtype": "init", "session_id": "fake", "model": "fake", "cwd": work})
	result := "FAKE_OK"
	var hold []byte
	for _, line := range strings.Split(prompt, "\n") {
		line = strings.TrimSpace(line)
		directive, arg, _ := strings.Cut(line, ":")
		var err error
		switch {
		case directive == "FAKE_WRITE":
			rel, text, ok := strings.Cut(arg, ":")
			if err = need(ok, line); err == nil {
				err = f.write(work, rel, []byte(text+"\n"))
			}
		case directive == "FAKE_WRITE_HEX":
			rel, h, ok := strings.Cut(arg, ":")
			if err = need(ok, line); err == nil {
				var b []byte
				if b, err = hex.DecodeString(h); err == nil {
					err = f.write(work, rel, b)
				}
			}
		case directive == "FAKE_PUBLISH":
			rel, text, ok := strings.Cut(arg, ":")
			if err = need(ok, line); err == nil {
				err = writeFileAll(filepath.Join(pub, rel), []byte(text+"\n"), 0o644)
			}
		case directive == "FAKE_SLEEP":
			var secs float64
			if secs, err = strconv.ParseFloat(arg, 64); err == nil {
				time.Sleep(time.Duration(secs * float64(time.Second)))
			}
		case directive == "FAKE_STDERR":
			fmt.Fprintln(stderr, arg)
		case directive == "FAKE_TOOL_ERROR":
			id := f.toolUse("Bash", map[string]any{"command": "probe"})
			f.toolResult(id, arg, true)
		case directive == "FAKE_SH":
			f.shell(work, arg)
		case directive == "FAKE_CONNECT":
			i := strings.LastIndex(arg, ":")
			if err = need(i > 0, line); err == nil {
				err = writeFileAll(filepath.Join(pub, "net_probe.txt"), []byte(arg+"="+probeTCP(arg[:i], arg[i+1:])+"\n"), 0o644)
			}
		case line == "FAKE_RESULT_ERROR_EXIT0":
			f.text("partial message")
			f.emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": "simulated error with rc=0"})
			return 0
		case directive == "FAKE_EXIT":
			var code int
			if code, err = strconv.Atoi(arg); err == nil {
				return code
			}
		case line == "FAKE_OOM":
			hold = make([]byte, fakeOOMBytes)
			for i := 0; i < len(hold); i += 4096 {
				hold[i] = 1
			}
		case directive == "FAKE_RESULT":
			result = arg
		case line == "FAKE_CHMOD000":
			p := filepath.Join(work, "unreadable.txt")
			if err = os.WriteFile(p, []byte("locked\n"), 0o644); err == nil {
				err = os.Chmod(p, 0)
			}
		}
		if err != nil {
			fmt.Fprintf(stderr, "fake harness: %q: %v\n", line, err)
			return 2
		}
	}
	runtime.KeepAlive(hold)
	f.text(result)
	f.emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": result,
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}})
	return 0
}

func need(ok bool, line string) error {
	if !ok {
		return errors.New("malformed directive")
	}
	return nil
}

func writeFileAll(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, b, mode)
}

// probeTCP reports REACHABLE or BLOCKED:<reason>.
func probeTCP(host, port string) string {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 800*time.Millisecond)
	if err == nil {
		c.Close()
		return "REACHABLE"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return "BLOCKED:" + strconv.Itoa(int(errno))
	}
	return "BLOCKED:timeout"
}

// fakeRun writes Claude stream-json lines.
type fakeRun struct {
	out   io.Writer
	tools int
}

func (f *fakeRun) emit(v map[string]any) {
	b, _ := json.Marshal(v)
	f.out.Write(append(b, '\n'))
}

func (f *fakeRun) assistant(content ...map[string]any) {
	f.emit(map[string]any{"type": "assistant", "session_id": "fake",
		"message": map[string]any{"role": "assistant", "content": content}})
}

func (f *fakeRun) text(s string) {
	f.assistant(map[string]any{"type": "text", "text": s})
}

func (f *fakeRun) toolUse(name string, input map[string]any) string {
	f.tools++
	id := fmt.Sprintf("toolu_fake_%d", f.tools)
	f.assistant(map[string]any{"type": "tool_use", "id": id, "name": name, "input": input})
	return id
}

func (f *fakeRun) toolResult(id, content string, isErr bool) {
	f.emit(map[string]any{"type": "user", "session_id": "fake", "message": map[string]any{"role": "user",
		"content": []map[string]any{{"type": "tool_result", "tool_use_id": id, "content": content, "is_error": isErr}}}})
}

// fakeShellTail bounds the output a FAKE_SH tool result keeps: its end,
// where a failing command says why.
const fakeShellTail = 4 << 10

// shell runs a command line as a Bash tool call. A command that fails is the
// agent's business, as it would be for a real agent, so it never ends the run.
func (f *fakeRun) shell(work, line string) {
	id := f.toolUse("Bash", map[string]any{"command": line})
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Dir = work
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	b := out.Bytes()
	if len(b) > fakeShellTail {
		b = b[len(b)-fakeShellTail:]
	}
	text := string(b)
	if err != nil {
		text = strings.TrimSuffix(text, "\n") + "\n" + err.Error()
	}
	f.toolResult(id, text, err != nil)
}

// write performs a workspace write as a Write tool call.
func (f *fakeRun) write(work, rel string, b []byte) error {
	id := f.toolUse("Write", map[string]any{"file_path": rel})
	if err := writeFileAll(filepath.Join(work, rel), b, 0o644); err != nil {
		f.toolResult(id, err.Error(), true)
		return err
	}
	f.toolResult(id, "wrote "+rel, false)
	return nil
}
