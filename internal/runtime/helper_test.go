package runtime

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as the program run inside units and sandboxes:
// `<test binary> rt-helper <mode> args…`.
func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "rt-helper" {
		os.Exit(helper(os.Args[2], os.Args[3:]))
	}
	// Under -race every exiting helper would otherwise sleep 1 s
	// (atexit_sleep_ms); children of this process inherit the setting.
	os.Setenv("GORACE", raceEnv[len("GORACE="):])
	os.Exit(m.Run())
}

// raceEnv goes into environments this process does not pass on itself
// (systemd units, sandboxes).
const raceEnv = "GORACE=atexit_sleep_ms=0"

func helperArgv(t *testing.T, mode string, args ...string) []string {
	t.Helper()
	return append([]string{testBinary(t), "rt-helper", mode}, args...)
}

func testBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// postRecord is one StopPost invocation, as the "post" helper appends it.
type postRecord struct {
	Result, Code, Status string
	OOM                  bool
	Args                 []string
}

func helper(mode string, args []string) int {
	switch mode {
	case "post": // post OUT args…: append what StopPost saw
		rec := postRecord{
			Result: os.Getenv("SERVICE_RESULT"), Code: os.Getenv("EXIT_CODE"), Status: os.Getenv("EXIT_STATUS"),
			Args: args[1:],
		}
		if dir, err := SelfCgroupDir(); err == nil {
			rec.OOM = OOMKilled(dir)
		}
		line, _ := json.Marshal(rec)
		f, err := os.OpenFile(args[0], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return 1
		}
		defer f.Close()
		_, _ = f.Write(append(line, '\n'))
		return 0
	case "hog": // allocate and touch memory until killed
		var keep [][]byte
		for {
			b := make([]byte, 4<<20)
			for i := range b {
				b[i] = 1
			}
			keep = append(keep, b)
		}
	case "pids": // pids OUT N: confirm caps, then fork until refused
		return helperPids(args[0], args[1])
	case "inunit": // inunit OUT WORKSPACE: cgroup helpers and a sandbox inside a real unit
		return helperInUnit(args[0], args[1])
	case "listen": // listen ADDR…: bind, say so, hold until stdin closes
		for _, a := range args {
			l, err := net.Listen("tcp", a)
			if err != nil {
				fmt.Println("error:", err)
				return 1
			}
			defer l.Close()
		}
		fmt.Println("listening")
		_, _ = bufio.NewReader(os.Stdin).ReadString(0)
		return 0
	case "dial":
		// In the sandbox DNS may need a 5s timeout to try a second nameserver.
		c, err := net.DialTimeout("tcp", args[0], 10*time.Second)
		if err != nil {
			fmt.Println("error:", err)
			return 1
		}
		c.Close()
		fmt.Println("connected")
		return 0
	}
	fmt.Fprintln(os.Stderr, "unknown helper mode", mode)
	return 2
}

func helperPids(out, nStr string) int {
	n, _ := strconv.Atoi(nStr)
	res := map[string]any{}
	dir, err := SelfCgroupDir()
	if err != nil {
		res["confirm"] = err.Error()
	} else if cpu, err := ConfirmLimits(dir, 256, 24); err != nil {
		res["confirm"] = err.Error()
	} else {
		res["confirm"], res["cpu"] = "ok", cpu
	}
	// ForkExec clones without creating Go threads, so the runtime itself is
	// not what runs into the cap.
	var pids []int
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		res["fork_err"] = err.Error()
		n = 0
	}
	for range n {
		pid, err := syscall.ForkExec(sleep, []string{"sleep", "30"}, &syscall.ProcAttr{})
		if err != nil {
			res["fork_err"] = err.Error()
			break
		}
		pids = append(pids, pid)
	}
	res["spawned"] = len(pids)
	for _, pid := range pids { // free the slots before doing anything else
		_ = syscall.Kill(pid, syscall.SIGKILL)
		_, _ = syscall.Wait4(pid, nil, 0, nil)
	}
	data, _ := json.Marshal(res)
	_ = os.WriteFile(out, data, 0o644)
	return 0
}

func helperInUnit(out, workspace string) int {
	res := map[string]any{}
	dir, err := SelfCgroupDir()
	if err != nil {
		res["cgroup_err"] = err.Error()
	}
	res["cgroup"] = dir
	if _, err := ConfirmLimits(dir, 512, 64); err != nil {
		res["confirm"] = err.Error()
	} else {
		res["confirm"] = "ok"
	}
	var samples []Sample
	s := StartSampler(dir, 50*time.Millisecond, func(x Sample) { samples = append(samples, x) })
	cmd, err := Sandbox{Workspace: workspace, CPUs: 1, Argv: []string{"/bin/sh", "-c",
		"cat /proc/self/oom_score_adj; echo inside > /workspace/from-unit"}}.Command(context.Background())
	if err != nil {
		res["sandbox_err"] = err.Error()
	} else {
		var buf strings.Builder
		cmd.Stdout, cmd.Stderr = &buf, &buf
		if err := StartOOMTarget(cmd); err != nil {
			res["sandbox_err"] = err.Error()
		} else {
			err := cmd.Wait()
			res["sandbox_out"] = buf.String()
			if err != nil {
				res["sandbox_err"] = err.Error()
			}
		}
	}
	time.Sleep(120 * time.Millisecond)
	s.Stop()
	res["samples"] = samples
	own, _ := os.ReadFile("/proc/self/oom_score_adj")
	res["own_oom_adj"] = strings.TrimSpace(string(own))
	data, _ := json.Marshal(res)
	_ = os.WriteFile(out, data, 0o644)
	return 0
}

// testTag is a fresh node tag: unit names become swarm-test-<random>-….
func testTag(t *testing.T) string {
	t.Helper()
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return "test-" + hex.EncodeToString(b)
}

func readPosts(t *testing.T, path string) []postRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var recs []postRecord
	for line := range strings.Lines(string(data)) {
		var r postRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("post record %q: %v", line, err)
		}
		recs = append(recs, r)
	}
	return recs
}

// onePost asserts StopPost ran exactly once and returns what it saw.
func onePost(t *testing.T, path string) postRecord {
	t.Helper()
	recs := readPosts(t, path)
	if len(recs) != 1 {
		t.Fatalf("StopPost ran %d times, want exactly once: %+v", len(recs), recs)
	}
	return recs[0]
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(25 * time.Millisecond)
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
		stat, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if strings.Contains(string(stat), ") Z ") {
			continue // a zombie is already dead
		}
		if strings.Contains(string(cmdline), marker) {
			found = append(found, e.Name()+": "+strings.ReplaceAll(string(cmdline), "\x00", " "))
		}
	}
	return found
}

func randomMarker() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	// A sleep duration nobody else uses, so /proc can be searched for it.
	return fmt.Sprintf("3%d.%d", int(b[0])+100, int(b[1])<<8|int(b[2]))
}

func lookOrSkip(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			t.Skipf("%s not available: %v", n, err)
		}
	}
}

// hostFindings runs the production host checks (the ones `swarm doctor`
// reports) once per test binary.
var hostFindings = sync.OnceValue(func() []Finding {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return CheckHost(ctx)
})

// skipUnlessHost skips t when one of the named host checks failed, such as
// "bwrap" where user namespaces are blocked (Ubuntu 24.04 AppArmor, Docker's
// default seccomp profile) or "systemd" where there is no user manager.
func skipUnlessHost(t *testing.T, names ...string) {
	t.Helper()
	for _, f := range hostFindings() {
		if f.Level == LevelFail && slices.Contains(names, f.Name) {
			t.Skipf("this host cannot run the test: %s: %s", f.Name, f.Detail)
		}
	}
}

// sleepBinary is sleep's absolute path, for units and fork-execs that do
// not search PATH.
func sleepBinary(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	return p
}
