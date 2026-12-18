package client

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/config"
)

// TestAutoStart: with no server running, Open starts `swarm server` from a
// built binary, detached, and talks to it; with SWARM_NO_AUTOSTART it says
// how to start one instead.
func TestAutoStart(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the swarm binary")
	}
	bin := filepath.Join(t.TempDir(), "swarm")
	build := exec.Command("go", "build", "-o", bin, "github.com/vitarb/swarm/cmd/swarm")
	// The build caches live under the real HOME; TestMain moved it away.
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "HOME="+buildHome, "XDG_CACHE_HOME=", "XDG_CONFIG_HOME=")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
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
	writeFile(t, filepath.Join(home, ".config", config.AppName, "swarm.toml"),
		fmt.Sprintf("[client]\nserver = \"http://%s\"\n[server]\nlisten = %q\nnode = false\n", addr, addr))
	repo := gitRepo(t, map[string]string{"f": "x\n", "swarm.toml": defaultProject})

	vars["SWARM_NO_AUTOSTART"] = "1"
	_, err = Open(t.Context(), Options{Dir: repo, Getenv: getenv, Self: bin})
	mustErr(t, err, "does not answer", bin+" server")
	delete(vars, "SWARM_NO_AUTOSTART")

	start := time.Now()
	s, err := Open(t.Context(), Options{Dir: repo, Getenv: getenv, Self: bin})
	if s != nil && s.server != nil {
		t.Cleanup(func() { s.server.Kill(); s.server.Wait() })
	}
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(home, ".local", "state", config.AppName, "server.log"))
		t.Fatalf("%v\nserver log:\n%s", err, log)
	}
	if s.server == nil {
		t.Fatal("no server was started")
	}
	t.Logf("server up in %v", time.Since(start))
	ag, err := s.Spawn(t.Context(), SpawnRequest{Task: "hello", Harness: "fake"})
	if err != nil || ag.ID != "a1" || ag.State != "pending" {
		t.Fatalf("spawn through the started server: %+v %v", ag, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "state", config.AppName, "server.log")); err != nil {
		t.Errorf("no server log: %v", err)
	}

	// A second session finds the running server and starts nothing.
	s2, err := Open(t.Context(), Options{Dir: repo, Getenv: getenv, Self: bin})
	if err != nil || s2.server != nil {
		t.Fatalf("second open: started %v, %v", s2.server, err)
	}
	if agents, err := s2.Agents(t.Context()); err != nil || len(agents) != 1 {
		t.Errorf("second session sees %+v %v", agents, err)
	}
}
