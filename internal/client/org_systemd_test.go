package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/node"
	"github.com/vitarb/swarm/internal/runtime"
)

// realSystemd skips unless this machine can run real units and sandboxes,
// and gives the test back the user's systemd manager.
func realSystemd(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("real systemd tests are skipped in -short mode")
	}
	t.Setenv("XDG_RUNTIME_DIR", userRuntimeDir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", userBus)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, f := range runtime.CheckHost(ctx) {
		if f.Level == runtime.LevelFail && slices.Contains([]string{"systemd", "cgroup-v2", "bwrap", "pasta"}, f.Name) {
			t.Skipf("this host cannot run the test: %s: %s", f.Name, f.Detail)
		}
	}
}

// unitPrefix is the prefix of every unit a node with state directory dir
// launches (node.dirTag, which is not exported).
func unitPrefix(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return runtime.UnitPrefix(hex.EncodeToString(sum[:])[:8])
}

// TestTeamSystemd is TestTeam on real systemd with the real sandbox: the
// manager's shell finds the node's swarm binary at /opt/swarm/bin on PATH
// and reaches the API through /run/swarm/agent.sock, with nothing in the
// environment pointing at it.
func TestTeamSystemd(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "x\n"})
	realSystemd(t)
	rt := runtime.NewSystemd()
	var prefix string
	e.orgNode("sd", bin, func(o *node.Options) {
		o.Runtime, o.Unconfined = rt, false
		prefix = unitPrefix(o.Dir)
	})
	t.Cleanup(func() {
		units, _ := rt.Active(context.Background(), prefix)
		for _, u := range units {
			rt.Stop(context.Background(), u)
		}
	})

	checkTeam(e, `FAKE_SH:{ command -v swarm; echo "env socket: ${SWARM_AGENT_SOCKET:-none}"; test -S /run/swarm/agent.sock && echo "socket: /run/swarm/agent.sock"; } > /publish/where.txt`)
	s := e.session("lead")
	in, err := s.Inspect(e.ctx, InspectRequest{ID: "m", View: ViewFiles, Path: "where.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "/opt/swarm/bin/swarm\nenv socket: none\nsocket: /run/swarm/agent.sock\n"; in.Text != want {
		t.Errorf("inside the sandbox:\n%s\nwant:\n%s", in.Text, want)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		units, err := rt.Active(e.ctx, prefix)
		if err == nil && len(units) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("units left behind: %s %v", strings.Join(units, " "), err)
		}
		time.Sleep(100 * time.Millisecond) // systemd has nothing to wait on
	}
}
