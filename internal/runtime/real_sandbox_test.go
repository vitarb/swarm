package runtime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests run the real `pasta -- bwrap` sandbox; no systemd involved.

// requireSandbox skips in -short mode, and where the host checks say a
// sandbox cannot start.
func requireSandbox(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("real sandbox tests are skipped in -short mode")
	}
	lookOrSkip(t, "bwrap", "pasta")
	skipUnlessHost(t, "bwrap", "pasta")
}

// testSandbox has a private workspace and home and the test binary as swarm.
func testSandbox(t *testing.T, argv ...string) Sandbox {
	t.Helper()
	k, v, _ := strings.Cut(raceEnv, "=")
	return Sandbox{
		Workspace: t.TempDir(), Home: t.TempDir(),
		SwarmBinary: testBinary(t),
		Env:         map[string]string{k: v},
		CPUs:        1,
		Argv:        argv,
	}
}

func runSandbox(t *testing.T, s Sandbox, stdin string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd, err := s.Command(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var o, e bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &o, &e
	err = cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("run: %v (stderr %q)", err, e.String())
	}
	return o.String(), e.String(), cmd.ProcessState.ExitCode()
}

func TestSandboxStdio(t *testing.T) {
	requireSandbox(t)
	t.Parallel()
	s := testSandbox(t, "/bin/sh", "-c", `read line; echo "got:$line"; echo err >&2; exit 7`)
	out, errOut, code := runSandbox(t, s, "hello\n")
	// Exact: nothing from pasta or bwrap may leak into the worker's streams.
	if out != "got:hello\n" || errOut != "err\n" || code != 7 {
		t.Fatalf("stdout %q stderr %q code %d", out, errOut, code)
	}
}

func TestSandboxSignalExit(t *testing.T) {
	requireSandbox(t)
	t.Parallel()
	// bwrap is pid 1 of the sandbox and reports a signal death as 128+signal.
	for sig, want := range map[string]int{"TERM": 143, "KILL": 137} {
		_, errOut, code := runSandbox(t, testSandbox(t, "/bin/sh", "-c", "kill -"+sig+" $$"), "")
		if code != want {
			t.Errorf("SIG%s: exit %d, want %d (stderr %q)", sig, code, want, errOut)
		}
	}
}

func TestSandboxParentDeathKillsTree(t *testing.T) {
	requireSandbox(t)
	t.Parallel()
	for _, tc := range []struct {
		name    string
		offline bool
		how     string
	}{
		{"cancel", false, "cancel"},
		{"sigterm_group", false, "sigterm_group"},
		{"offline_cancel", true, "cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := randomMarker()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sb := testSandbox(t, "/bin/sh", "-c", "sleep "+marker+" & sleep "+marker+" & wait")
			sb.Offline = tc.offline
			cmd, err := sb.Command(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pid := cmd.Process.Pid
			waitFor(t, "the sandboxed sleeps", 5*time.Second, func() bool { return sleeps(marker) == 2 })
			switch tc.how {
			case "cancel":
				cancel()
				_ = cmd.Wait()
			case "sigterm_group":
				// Mirror supervisor teardown: SIGTERM pasta first, then kill
				// its process group after exit so outer bwrap cannot survive
				// AppArmor blocking pasta -> bwrap pdeath_signal on Ubuntu.
				_ = cmd.Process.Signal(syscall.SIGTERM)
				_ = cmd.Wait()
				_ = KillProcessGroup(pid, syscall.SIGKILL)
			}
			deadline := time.Now().Add(3 * time.Second)
			for len(procsWith(marker)) > 0 {
				if time.Now().After(deadline) {
					t.Fatalf("timed out after 3s waiting for the tree to die; remaining: %v", procsWith(marker))
				}
				time.Sleep(25 * time.Millisecond)
			}
		})
	}
}

// sleeps counts running `sleep <marker>` processes; pasta, bwrap and sh
// carry the marker in their command lines too.
func sleeps(marker string) int {
	n := 0
	for _, p := range procsWith(marker) {
		if strings.Contains(p, ": sleep "+marker) {
			n++
		}
	}
	return n
}

func TestSandboxFilesystem(t *testing.T) {
	requireSandbox(t)
	t.Parallel()
	inputs, publish := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(inputs, "in.txt"), []byte("from-input\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := testSandbox(t, "/bin/sh", "-c", `
echo "home=$HOME"
echo "uid=$(id -u)"
echo "pwd=$(pwd)"
echo "swarm=$(command -v swarm)"
echo data > /workspace/out.txt
echo pub > /publish/p.txt
touch /usr/swarm-test-x 2>/dev/null && echo usr=rw || echo usr=ro
touch /inputs/x 2>/dev/null && echo inputs=rw || echo inputs=ro
touch /tmp/x && echo tmp=rw
cat /inputs/in.txt
test -s /etc/resolv.conf && echo resolv=ok
test -r /etc/passwd && echo passwd=ok
`)
	s.Inputs, s.Publish = inputs, publish
	out, errOut, code := runSandbox(t, s, "")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	for _, want := range []string{
		"home=/worker", "uid=" + strconv.Itoa(os.Getuid()), "pwd=/workspace", "swarm=/opt/swarm/bin/swarm",
		"usr=ro", "inputs=ro", "tmp=rw", "from-input", "resolv=ok", "passwd=ok",
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if got, err := os.ReadFile(filepath.Join(s.Workspace, "out.txt")); err != nil || string(got) != "data\n" {
		t.Errorf("workspace write did not persist: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(publish, "p.txt")); err != nil || string(got) != "pub\n" {
		t.Errorf("publish write did not persist: %q, %v", got, err)
	}
	// The swarm binary works inside: same CLI, same binary.
	out, errOut, code = runSandbox(t, testSandbox(t, "swarm", "rt-helper", "nosuchmode"), "")
	if code != 2 || !strings.Contains(errOut, "unknown helper mode") {
		t.Errorf("swarm inside the sandbox: exit %d out %q err %q", code, out, errOut)
	}
}

func TestSandboxReadOnlyWorkspace(t *testing.T) {
	requireSandbox(t)
	t.Parallel()
	publish := t.TempDir()
	s := testSandbox(t, "/bin/sh", "-c", `
touch /workspace/nope 2>/dev/null && echo ws=rw || echo ws=ro
echo report > /publish/report.md
touch /tmp/scratch && echo tmp=rw
`)
	s.Publish = publish
	s.ReadOnlyWorkspace = true
	out, errOut, code := runSandbox(t, s, "")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	for _, want := range []string{"ws=ro", "tmp=rw"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if got, err := os.ReadFile(filepath.Join(publish, "report.md")); err != nil || string(got) != "report\n" {
		t.Errorf("publish write did not persist: %q, %v", got, err)
	}
}

func TestSandboxNetwork(t *testing.T) {
	requireSandbox(t)
	t.Parallel()

	t.Run("outbound", func(t *testing.T) {
		const target = "example.com:443"
		if c, err := net.DialTimeout("tcp", target, 3*time.Second); err != nil {
			t.Skipf("the host itself cannot reach %s: %v", target, err)
		} else {
			c.Close()
		}
		// Name resolution through the bound resolv.conf, then TCP through pasta.
		out, errOut, code := runSandbox(t, testSandbox(t, "swarm", "rt-helper", "dial", target), "")
		if code != 0 {
			t.Fatalf("dial from the sandbox: %s %s", out, errOut)
		}
	})

	host, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	port := strconv.Itoa(host.Addr().(*net.TCPAddr).Port)

	t.Run("host loopback unreachable", func(t *testing.T) {
		out, _, code := runSandbox(t, testSandbox(t, "swarm", "rt-helper", "dial", "127.0.0.1:"+port), "")
		if code == 0 || !strings.Contains(out, "connection refused") {
			t.Fatalf("want the sandbox's own empty loopback (refused), got exit %d: %s", code, out)
		}
	})

	t.Run("forwarded loopback port", func(t *testing.T) {
		allowed, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer allowed.Close()
		go func() {
			for {
				c, err := allowed.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		ap := allowed.Addr().(*net.TCPAddr).Port
		s := testSandbox(t, "swarm", "rt-helper", "dial", "127.0.0.1:"+strconv.Itoa(ap))
		s.LoopbackPorts = []int{ap}
		if out, errOut, code := runSandbox(t, s, ""); code != 0 {
			t.Fatalf("forwarded loopback port %d failed: exit %d %s %s", ap, code, out, errOut)
		}
		// Other host loopback ports stay unreachable.
		s2 := testSandbox(t, "swarm", "rt-helper", "dial", "127.0.0.1:"+port)
		s2.LoopbackPorts = []int{ap}
		if out, _, code := runSandbox(t, s2, ""); code == 0 || !strings.Contains(out, "connection refused") {
			t.Fatalf("unforwarded host loopback port reachable: exit %d %s", code, out)
		}
	})

	t.Run("same port twice", func(t *testing.T) {
		// The host holds the port on loopback; two sandboxes bind it on every
		// address at once.
		var stdins []io.WriteCloser
		var cmds []*exec.Cmd
		for range 2 {
			cmd, err := testSandbox(t, "swarm", "rt-helper", "listen", ":"+port).Command(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			in, _ := cmd.StdinPipe()
			outPipe, _ := cmd.StdoutPipe()
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			cmds, stdins = append(cmds, cmd), append(stdins, in)
			line, _ := bufio.NewReader(outPipe).ReadString('\n')
			if line != "listening\n" {
				t.Fatalf("sandbox %d: %q %s", len(cmds), line, stderr.String())
			}
		}
		for i, cmd := range cmds {
			stdins[i].Close()
			if err := cmd.Wait(); err != nil {
				t.Errorf("sandbox %d: %v", i+1, err)
			}
		}
	})
}

func TestSandboxOffline(t *testing.T) {
	requireSandbox(t)
	t.Parallel()
	s := testSandbox(t, "/bin/sh", "-c", `echo "cargo=$CARGO_NET_OFFLINE goproxy=$GOPROXY"; swarm rt-helper dial 1.1.1.1:443`)
	s.Offline = true
	start := time.Now()
	out, _, code := runSandbox(t, s, "")
	if code == 0 || !strings.Contains(out, "error:") {
		t.Fatalf("offline sandbox reached the network: %s", out)
	}
	if !strings.Contains(out, "cargo=true goproxy=off") {
		t.Errorf("offline hints missing: %s", out)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("offline dial took %v; it should fail at once (no route)", d)
	}
}

// TestCheckHostReal runs the real checks. A failing check is this host's
// state, not a test failure: the test asserts only that every check reports
// and that the findings are well formed.
func TestCheckHostReal(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real sandboxes; skipped in -short mode")
	}
	t.Parallel()
	findings := CheckHost(context.Background())
	seen := map[string]bool{}
	for _, f := range findings {
		t.Logf("%-4s %-9s %s", f.Level, f.Name, f.Detail)
		if f.Level != LevelOK && f.Level != LevelWarn && f.Level != LevelFail {
			t.Errorf("%s: unknown level %q", f.Name, f.Level)
		}
		if f.Name == "" || strings.TrimSpace(f.Detail) == "" {
			t.Errorf("finding without a name or detail: %+v", f)
		}
		seen[f.Name] = true
	}
	if len(findings) == 0 || findings[0].Name != "os" {
		t.Fatalf("the first finding is not the OS check: %+v", findings)
	}
	for _, name := range []string{"git", "systemd", "cgroup-v2", "dns", "bwrap"} {
		if !seen[name] {
			t.Errorf("no %s finding", name)
		}
	}
	// pasta is only probed once bwrap is present.
	if _, err := lookBwrap(); err == nil && !seen["pasta"] {
		t.Error("no pasta finding although bwrap is installed")
	}
}
