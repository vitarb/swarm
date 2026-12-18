package client

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/node/supervisor"
)

// testHome is the HOME every test and every process they start sees.
var testHome string

// What TestMain takes away, for the few tests that need the real thing:
// HOME for `go build` alone (its module and build caches live there), and the
// user's systemd manager for the real-systemd tests.
var buildHome, userRuntimeDir, userBus string

// TestMain isolates the tests from the user's files (git config, swarm
// config, state and caches) and lets the test binary double as the programs
// the fake runtime launches for a real node: the supervisor, the finalizer
// and the fake harness.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "_supervise":
			os.Exit(supervisor.Supervise(context.Background(), spool.Dir(os.Args[2])))
		case "_finish":
			os.Exit(supervisor.Finish(spool.Dir(os.Args[2]), os.Getenv))
		case "_fake-harness":
			os.Exit(harness.RunFake(os.Stdin, os.Stdout, os.Stderr))
		}
	}
	buildHome, userRuntimeDir, userBus = os.Getenv("HOME"), os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	home, err := os.MkdirTemp("", "client-test-home-")
	if err != nil {
		panic(err)
	}
	testHome = home
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "SWARM_") || strings.HasPrefix(k, "XDG_") ||
			k == "CLAUDE_CODE_SESSION_ID" || k == "CODEX_THREAD_ID" || k == "AGY_CONVERSATION_ID" || k == "DBUS_SESSION_BUS_ADDRESS" {
			os.Unsetenv(k)
		}
	}
	for k, v := range map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, ".config"),
		"XDG_STATE_HOME":      filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME":      filepath.Join(home, ".cache"),
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_AUTHOR_NAME":     "t",
		"GIT_AUTHOR_EMAIL":    "t@example.com",
		"GIT_COMMITTER_NAME":  "t",
		"GIT_COMMITTER_EMAIL": "t@example.com",
		"SWARM_FAKE_HARNESS":  "1",
		"SWARM_NO_AUTOSTART":  "1",
		"GORACE":              "atexit_sleep_ms=0",
	} {
		os.Setenv(k, v)
	}
	sandboxSocket = filepath.Join(home, "no-such.sock")
	code := m.Run()
	os.RemoveAll(home)
	if swarmBuilt.dir != "" {
		os.RemoveAll(swarmBuilt.dir)
	}
	os.Exit(code)
}
