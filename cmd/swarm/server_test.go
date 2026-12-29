package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
)

// TestServerSmoke starts `swarm server` in temporary directories on a free
// port, calls it, and stops it with SIGTERM.
func TestServerSmoke(t *testing.T) {
	home := t.TempDir()
	vars := map[string]string{
		"HOME":            home,
		"XDG_STATE_HOME":  filepath.Join(home, "state"),
		"XDG_CONFIG_HOME": filepath.Join(home, "config"),
	}
	for k, v := range vars {
		t.Setenv(k, v) // git, run by the object store, reads the process environment
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	env := func(k string) string { return vars[k] }

	pr, pw := io.Pipe()
	exit := make(chan int, 1)
	go func() {
		exit <- run([]string{"server", "--listen", "127.0.0.1:0", "--no-node"}, io.Discard, pw, env, home)
		pw.Close()
	}()
	lines := bufio.NewScanner(pr)
	var first string
	for lines.Scan() {
		if first = lines.Text(); strings.Contains(first, "listening") {
			break
		}
		t.Log(first)
	}
	go io.Copy(io.Discard, pr)
	t.Log(first)
	url := regexp.MustCompile(`url=(http://\S+)`).FindStringSubmatch(first)
	if url == nil {
		t.Fatalf("no address in %q", first)
	}

	tokenFile := filepath.Join(home, "state", "swarm", "token")
	info, err := os.Stat(tokenFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v %v", info, err)
	}
	token, _ := os.ReadFile(tokenFile)
	c, err := api.New(url[1], strings.TrimSpace(string(token)))
	if err != nil {
		t.Fatal(err)
	}
	if h, err := c.Health(t.Context()); err != nil || !h.OK {
		t.Fatalf("health: %+v %v", h, err)
	}
	if _, err := c.Runs(t.Context(), ""); err != nil {
		t.Fatalf("runs with the token from the file: %v", err)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := <-exit; code != exitOK {
		t.Fatalf("exit %d", code)
	}
}

// TestServerStop: `swarm server stop` ends a detached server cleanly, says
// when there is none, and goes through systemd when the server is the
// user's unit. systemctl is a stub that records its calls.
func TestServerStop(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the swarm binary")
	}
	bin := filepath.Join(t.TempDir(), "swarm")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	stubs := t.TempDir()
	record := filepath.Join(stubs, "calls")
	active := filepath.Join(stubs, "active")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\ncase \"$*\" in *is-active*) test -e %q; exit $?;; esac\nexit 0\n", record, active)
	if err := os.WriteFile(filepath.Join(stubs, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stubs+string(os.PathListSeparator)+os.Getenv("PATH"))

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	home := t.TempDir()
	vars := map[string]string{
		"HOME":            home,
		"XDG_STATE_HOME":  filepath.Join(home, "state"),
		"XDG_CONFIG_HOME": filepath.Join(home, "config"),
		"XDG_CACHE_HOME":  filepath.Join(home, "cache"),
	}
	env := func(k string) string { return vars[k] }
	conf := filepath.Join(home, "config", config.AppName, "swarm.toml")
	os.MkdirAll(filepath.Dir(conf), 0o755)
	// No node: a node would launch real systemd units.
	if err := os.WriteFile(conf, fmt.Appendf(nil, "[client]\nserver = \"http://%s\"\n[server]\nlisten = %q\nnode = false\n", addr, addr), 0o644); err != nil {
		t.Fatal(err)
	}
	// SWARM_STATE_DIR and SWARM_CONFIG take precedence over XDG paths.
	// Keep the real server process isolated even when the caller sets them.
	foreign := filepath.Join(t.TempDir(), "other-state")
	t.Setenv("SWARM_STATE_DIR", foreign)
	srv := exec.Command(bin, "server")
	srv.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	for k, v := range vars {
		srv.Env = append(srv.Env, k+"="+v)
	}
	var log bytes.Buffer
	srv.Stderr = &log
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- srv.Wait() }()
	t.Cleanup(func() { srv.Process.Kill() })
	c, _ := api.New("http://"+addr, "")
	for i := 0; ; i++ {
		if _, err := c.Health(t.Context()); err == nil {
			break
		} else if i > 100 {
			t.Fatalf("the server did not come up: %v\n%s", err, log.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	if _, err := os.Lstat(foreign); !os.IsNotExist(err) {
		t.Fatalf("server touched inherited SWARM_STATE_DIR: %v", err)
	}

	stop := func() (int, string) {
		var out, errb bytes.Buffer
		code := run([]string{"server", "stop"}, &out, &errb, env, home)
		return code, out.String() + errb.String()
	}
	if code, out := stop(); code != exitOK || !strings.Contains(out, "stopped the server at http://"+addr) {
		t.Fatalf("server stop: exit %d: %s", code, out)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("the server exited with %v\n%s", err, log.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server is still running after server stop")
	}
	if code, out := stop(); code != exitOK || out != "no server is running\n" {
		t.Errorf("stop with none running: exit %d: %q", code, out)
	}

	os.WriteFile(active, nil, 0o600)
	unit := config.AppName + ".service"
	if code, out := stop(); code != exitOK || !strings.Contains(out, "stopped") {
		t.Errorf("stop through the unit: exit %d: %s", code, out)
	}
	if b, _ := os.ReadFile(record); !strings.Contains(string(b), "--user stop "+unit) {
		t.Errorf("systemctl calls:\n%s", b)
	}
}

// TestListenAll: a specific address other than loopback gets a loopback
// listener on the same port beside it; loopback and unspecified ones need
// none.
func TestListenAll(t *testing.T) {
	check := func(addr string, want int) {
		t.Helper()
		ls, local, err := listenAll(addr)
		if err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
		defer func() {
			for _, l := range ls {
				l.Close()
			}
		}()
		_, port, _ := net.SplitHostPort(ls[0].Addr().String())
		if len(ls) != want || local != "http://127.0.0.1:"+port {
			t.Errorf("%s: %d listeners, local %s; want %d, http://127.0.0.1:%s", addr, len(ls), local, want, port)
		}
		c, err := net.Dial("tcp", strings.TrimPrefix(local, "http://"))
		if err != nil {
			t.Errorf("%s: dialing %s: %v", addr, local, err)
			return
		}
		c.Close()
	}
	check("127.0.0.1:0", 1)
	check("0.0.0.0:0", 1)
	check(":0", 1)
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && ip.IP.To4() != nil && !ip.IP.IsLoopback() {
			check(net.JoinHostPort(ip.IP.String(), "0"), 2)
			return
		}
	}
	t.Log("no address other than loopback to test with")
}
