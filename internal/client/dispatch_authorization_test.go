package client

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/model"
)

// A lead can declare work over MCP. Each actual dispatch, including a
// manager's delegation over the worker socket, must stand on its own.
func TestDispatchAuthorizationAcrossLaunches(t *testing.T) {
	e, bin := orgEnv(t, map[string]string{"f": "base\n"})
	e.engine.Authorize = func(_ context.Context, a authz.Action) (authz.Decision, error) {
		if a.Operation == authz.Dispatch &&
			(a.Parent == "manager" || a.Task == "single" || a.Task == "blocked" || a.Task == "flow-accept") {
			return authz.Deny, nil
		}
		return authz.Allow, nil
	}
	e.restartServer()
	e.orgNode("n1", bin, nil)

	// Exercise stdio and the same lead binary the node runs for delegated work.
	cfg := filepath.Join(e.home, "machine.toml")
	writeFile(t, cfg, fmt.Sprintf("[client]\nserver = %q\n", e.url))
	ctx, cancel := context.WithTimeout(e.ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "mcp", "--session", "lead")
	cmd.Dir = e.repo
	cmd.Env = append(os.Environ(), "SWARM_CONFIG="+cfg, "SWARM_AGENT_SOCKET=off")
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		cmd.Env = append(cmd.Env, k+"="+e.getenv(k))
	}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("swarm mcp: %v", err)
		}
	}()
	enc, dec := json.NewEncoder(in), json.NewDecoder(out)
	id := 0
	call := func(method string, params any) model.RunID {
		t.Helper()
		id++
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		var r struct {
			Error  json.RawMessage
			Result struct {
				IsError           bool
				Content           json.RawMessage
				StructuredContent struct{ Run model.RunID }
			}
		}
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		if r.Error != nil || r.Result.IsError {
			t.Fatalf("%s: %s %s", method, r.Error, r.Result.Content)
		}
		return r.Result.StructuredContent.Run
	}
	call("initialize", map[string]any{"protocolVersion": "2025-11-25"})
	if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		t.Fatal(err)
	}
	tool := func(name string, args map[string]any) model.RunID {
		t.Helper()
		return call("tools/call", map[string]any{"name": name, "arguments": args})
	}

	const work = "FAKE_WRITE:output:ran"
	runID := tool("spawn_agent", map[string]any{"id": "single", "harness": "fake", "task": work})
	tool("spawn_agents", map[string]any{"tasks": []map[string]any{
		{"id": "allowed", "harness": "fake", "task": work},
		{"id": "blocked", "harness": "fake", "task": work},
	}})
	tool("spawn_flow", map[string]any{"prefix": "flow", "flow": "implement-accept", "harness": "fake", "task": work})
	tool("spawn_agent", map[string]any{"id": "manager", "harness": "fake", "max_children": 1, "task": script(
		"FAKE_SH:swarm spawn --harness fake "+work,
		"FAKE_SH:swarm wait --all --timeout 30",
		work,
	)})
	tool("wait_agents", map[string]any{"all": true, "timeout_seconds": 45})

	view, err := e.api.Run(ctx, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []model.TaskID{"single", "blocked", "flow-accept", "manager.1", "allowed", "flow-impl", "manager"} {
		task := view.Run.Tasks[id]
		if task == nil || len(task.Attempts) != 1 || task.Current().Result == nil {
			t.Errorf("%s: expected one finished attempt, got %+v", id, task)
			continue
		}
		a := task.Current()
		fin := a.Result
		switch id {
		case "allowed", "flow-impl", "manager":
			if a.Started.IsZero() || fin.Outcome != model.OutcomeDone || fin.Patch == nil {
				t.Errorf("%s did not run: %+v", id, fin)
			}
		default:
			if !a.Started.IsZero() || fin.Outcome != model.OutcomeFailed || fin.Error == nil ||
				fin.Error.Code != model.FailAuthorization || fin.Error.Infra || fin.Patch != nil {
				t.Errorf("%s should have been denied before starting: %+v, %+v", id, a, fin)
			}
		}
	}
}
