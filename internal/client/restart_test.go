package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
)

// stubSystemctl puts a systemctl first on PATH that records its arguments
// and reports the server's unit active or not, so no test reaches the
// user's real systemd. It returns the record's path.
func stubSystemctl(t *testing.T, active bool) string {
	t.Helper()
	dir := t.TempDir()
	record := filepath.Join(dir, "calls")
	code := 1
	if active {
		code = 0
	}
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\ncase \"$*\" in *is-active*) exit %d;; *cat*) exit 1;; esac\nexit %d\n", record, code, code)
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return record
}

func calls(record string) string {
	b, _ := os.ReadFile(record)
	return string(b)
}

// buildSwarm builds the swarm binary stamped with version.
func buildSwarm(t *testing.T, version string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "swarm")
	build := exec.Command("go", "build", "-ldflags", "-X main.version="+version, "-o", bin, "github.com/vitarb/swarm/cmd/swarm")
	// The build caches live under the real HOME; TestMain moved it away.
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "HOME="+buildHome, "XDG_CACHE_HOME=", "XDG_CONFIG_HOME=")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// TestRestartStaleServer: a local server of another release is replaced by
// this build on the next call, once, with one line on stderr; `server stop`
// then stops it, and says so when there is none.
func TestRestartStaleServer(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the swarm binary twice")
	}
	record := stubSystemctl(t, false)
	v1, v2 := buildSwarm(t, "v1"), buildSwarm(t, "v2")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	home := t.TempDir()
	vars := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME":  filepath.Join(home, ".cache"),
	}
	getenv := func(k string) string { return vars[k] }
	// No node: a node inside this server would launch real systemd units.
	writeFile(t, config.MachineFile(getenv),
		fmt.Sprintf("[client]\nserver = \"http://%s\"\n[server]\nlisten = %q\nnode = false\n", addr, addr))
	repo := gitRepo(t, map[string]string{"f": "x\n", "swarm.toml": defaultProject})
	open := func(self, version string) (*Session, string) {
		t.Helper()
		var stderr bytes.Buffer
		s, err := Open(t.Context(), Options{Dir: repo, Getenv: getenv, Self: self, Version: version, Stderr: &stderr})
		if s != nil && s.server != nil {
			t.Cleanup(func() { s.server.Kill(); s.server.Wait() })
		}
		if err != nil {
			log, _ := os.ReadFile(filepath.Join(home, ".local", "state", config.AppName, "server.log"))
			t.Fatalf("%v\nserver log:\n%s", err, log)
		}
		return s, stderr.String()
	}

	s1, _ := open(v1, "v1")
	if s1.server == nil {
		t.Fatal("no server was started")
	}
	s2, notice := open(v2, "v2")
	if notice != "swarm: restarted the local server (was v1, now v2)\n" {
		t.Errorf("notice %q", notice)
	}
	if st, err := s1.server.Wait(); err != nil || !st.Exited() {
		t.Errorf("the old server: %v %v", st, err)
	}
	if h, err := s2.API().Health(t.Context()); err != nil || h.Version != "v2" || s2.server == nil {
		t.Fatalf("after the restart: %+v %v", h, err)
	}
	if _, err := s2.Spawn(t.Context(), SpawnRequest{Task: "hello", Harness: "fake"}); err != nil {
		t.Fatalf("spawn through the new server: %v", err)
	}
	// The same release, or a development build, restarts nothing.
	for _, version := range []string{"v2", "dev", ""} {
		if s, notice := open(v1, version); s.server != nil || notice != "" {
			t.Errorf("version %q restarted the server: %q", version, notice)
		}
	}

	cfg, err := config.Load(config.Options{Env: getenv})
	if err != nil {
		t.Fatal(err)
	}
	if stopped, err := StopServer(t.Context(), cfg, getenv); !stopped || err != nil {
		t.Fatalf("stop: %v %v", stopped, err)
	}
	if _, err := s2.API().Health(t.Context()); !refused(err) {
		t.Errorf("health after stop: %v", err)
	}
	if st, err := s2.server.Wait(); err != nil || !st.Success() {
		t.Errorf("the stopped server exited with %v %v", st, err)
	}
	if stopped, err := StopServer(t.Context(), cfg, getenv); stopped || err != nil {
		t.Errorf("stop with nothing running: %v %v", stopped, err)
	}
	if c := calls(record); strings.Contains(c, "stop") || strings.Contains(c, "start ") {
		t.Errorf("systemctl was asked to act without a unit: %s", c)
	}
}

// TestRestartThroughUnit: a server running as the user's unit is restarted
// and stopped through systemctl, so systemd does not bring the old one back.
func TestRestartThroughUnit(t *testing.T) {
	record := stubSystemctl(t, true)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := "v1"
		if strings.Contains(calls(record), "restart") {
			v = "v2"
		}
		fmt.Fprintf(w, `{"ok":true,"protocol":%d,"version":%q}`, api.ProtocolVersion, v)
	}))
	defer hs.Close()
	home := t.TempDir()
	getenv := func(k string) string { return map[string]string{"HOME": home}[k] }
	writeFile(t, config.MachineFile(getenv), fmt.Sprintf("[client]\nserver = %q\n", hs.URL))
	cfg, err := config.Load(config.Options{Env: getenv})
	if err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	if _, _, _, _, err := connect(t.Context(), cfg, Options{Getenv: getenv, Version: "v2", Stderr: &stderr}); err != nil {
		t.Fatal(err)
	}
	unit := config.AppName + ".service"
	if c := calls(record); !strings.Contains(c, "--user restart "+unit) || strings.Contains(c, "--user start") {
		t.Errorf("systemctl calls:\n%s", c)
	}
	if stderr.String() != "swarm: restarted the local server (was v1, now v2)\n" {
		t.Errorf("notice %q", stderr.String())
	}
	if stopped, err := StopServer(t.Context(), cfg, getenv); !stopped || err != nil || !strings.Contains(calls(record), "--user stop "+unit) {
		t.Errorf("stop: %v %v\n%s", stopped, err, calls(record))
	}
}

// TestVersionChecks: which servers are replaced, and what a mismatch with a
// server on another machine says.
func TestVersionChecks(t *testing.T) {
	p := api.ProtocolVersion
	for _, c := range []struct {
		server  api.Health
		version string
		stale   bool
	}{
		{api.Health{Protocol: p, Version: "v1"}, "v1", false},
		{api.Health{Protocol: p, Version: "v1"}, "v2", true},
		{api.Health{Protocol: p, Version: "dev"}, "v2", false},
		{api.Health{Protocol: p, Version: "v1"}, "dev", false},
		{api.Health{Protocol: p, Version: "3e5bd06"}, "3e5bd06-dirty", false},
		{api.Health{Protocol: p, Version: "3e5bd06-dirty"}, "3e5bd06", false},
		{api.Health{Protocol: p + 1, Version: "3e5bd06"}, "3e5bd06-dirty", true},
		{api.Health{Protocol: p, Version: ""}, "v2", false},
		{api.Health{Protocol: p + 1, Version: "dev"}, "dev", true},
	} {
		if got := stale(&c.server, c.version); got != c.stale {
			t.Errorf("server %+v, client %q: stale %v", c.server, c.version, got)
		}
	}
	err := protocolErr("http://h:1", &api.Health{Protocol: p + 1, Version: "v9"}, "v2", false)
	mustErr(t, err, "v9", fmt.Sprintf("protocol %d", p+1), "v2", fmt.Sprintf("protocol %d", p), "upgrade the older side")
	mustErr(t, protocolErr("http://127.0.0.1:1", &api.Health{Protocol: p + 1}, "", true), "swarm server stop")
}

// TestWaitAcrossServerStop: `swarm server stop` under a wait does not leave
// it sitting on stale state until its timeout. The local server is started
// again, as any call would, and the wait carries on and sees what happens.
func TestWaitAcrossServerStop(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the swarm binary")
	}
	stubSystemctl(t, false)
	bin := buildSwarm(t, "v1")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	home := t.TempDir()
	vars := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME":  filepath.Join(home, ".cache"),
	}
	getenv := func(k string) string { return vars[k] }
	// No node: a node inside this server would launch real systemd units.
	writeFile(t, config.MachineFile(getenv),
		fmt.Sprintf("[client]\nserver = \"http://%s\"\n[server]\nlisten = %q\nnode = false\n", addr, addr))
	repo := gitRepo(t, map[string]string{"f": "x\n", "swarm.toml": defaultProject})
	cfg, err := config.Load(config.Options{Env: getenv})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { StopServer(context.Background(), cfg, getenv) })
	open := func() *Session {
		t.Helper()
		s, err := Open(t.Context(), Options{Dir: repo, Getenv: getenv, Self: bin, Version: "v1", Stderr: io.Discard})
		if err != nil {
			log, _ := os.ReadFile(filepath.Join(home, ".local", "state", config.AppName, "server.log"))
			t.Fatalf("%v\nserver log:\n%s", err, log)
		}
		return s
	}
	s := open()
	if _, err := s.Spawn(t.Context(), SpawnRequest{Task: "x", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	type out struct {
		res *WaitResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := s.Wait(t.Context(), WaitRequest{TimeoutSeconds: 60})
		done <- out{res, err}
	}()
	time.Sleep(500 * time.Millisecond) // the wait is long-polling by now
	if stopped, err := StopServer(t.Context(), cfg, getenv); !stopped || err != nil {
		t.Fatalf("stop: %v %v", stopped, err)
	}
	// The wait starts the server again; a second Lead then cancels the
	// agent, and the wait hears of it.
	deadline := time.Now().Add(20 * time.Second)
	for _, err := s.API().Health(t.Context()); err != nil; _, err = s.API().Health(t.Context()) {
		if time.Now().After(deadline) {
			t.Fatalf("the wait did not start the server again: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := open().Cancel(t.Context(), CancelRequest{ID: "a1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case o := <-done:
		if o.err != nil || o.res.TimedOut || len(o.res.Settled) != 1 || o.res.Settled[0].State != "cancelled" {
			t.Fatalf("wait across a stop: %+v %v", o.res, o.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the wait did not see the cancel")
	}
}

// TestWaitSaysWhenServerIsGone: a server the session cannot start again
// (here one it was handed) that stays out of reach is reported as such,
// not as agents still going.
func TestWaitSaysWhenServerIsGone(t *testing.T) {
	defer func(g time.Duration) { lostGrace = g }(lostGrace)
	lostGrace = 2 * time.Second
	e := newEnv(t, map[string]string{"f": "x\n"})
	s := e.session("lead")
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "x", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
		done <- err
	}()
	time.Sleep(500 * time.Millisecond)
	e.stopServer()
	select {
	case err := <-done:
		mustErr(t, err, "cannot be reached", "nothing is known about the agents")
	case <-time.After(30 * time.Second):
		t.Fatal("the wait sat on a server that is gone")
	}
	// A wait that starts with the server gone says so too.
	_, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	mustErr(t, err, "cannot be reached")
}
