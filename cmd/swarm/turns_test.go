package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/runtime"
	"github.com/vitarb/swarm/internal/stream"
)

const agyReply = `{"event":"step_update","step_update":{"state":"DONE","step_index":3,"step_type":"agent_response","usage":{"input_tokens":5,"output_tokens":7}}}
{"event":"result","result":{"status":"SUCCESS","response":"ready","usage":{"input_tokens":5,"output_tokens":7}}}
`

func TestTurnStream(t *testing.T) {
	const piMsg = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"hello"}],"usage":{"input":8,"cacheRead":15,"output":2}}}
`
	const piEnd = `{"type":"agent_end","messages":[{"role":"assistant","content":"hello"}]}
`
	for _, tt := range []struct {
		name, driver, raw, status, text string
		calls, tokens                   int
	}{
		{"one", "pi", piMsg + piEnd, "ok", "hello", 1, 2},
		{"second", "pi", piMsg + piMsg + piEnd, "invalid", "", 2, 4},
		{"tool", "pi", piMsg + `{"type":"tool_execution_start","name":"unexpected"}` + "\n" + piEnd, "invalid", "", 1, 2},
		{"abrupt", "pi", piMsg, "invalid", "", 1, 2},
		{"deduplicate agy", "agy", strings.Split(agyReply, "\n")[0] + "\n" + agyReply, "ok", "ready", 1, 7},
		{"error", "agy", `{"event":"error","message":"sensitive"}` + "\n" + agyReply, "error", "", 1, 7},
		{"terminal only", "agy", strings.Split(agyReply, "\n")[1], "invalid", "", 0, 7},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "cat")
			cmd.Stdin = strings.NewReader(tt.raw)
			driver, _ := stream.NewDriver(tt.driver)
			var got turnOutput
			executeTurn(ctx, cmd, driver, &got)
			if got.Status != tt.status || got.Text != tt.text || got.Calls != tt.calls || got.Usage["output_tokens"] != int64(tt.tokens) || got.Partial != (tt.status != "ok") || strings.Contains(got.Error, "sensitive") {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestTurnProcessGroupTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 8 & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return runtime.KillProcessGroup(cmd.Process.Pid, syscall.SIGKILL) }
	driver, _ := stream.NewDriver("pi")
	var got turnOutput
	start := time.Now()
	executeTurn(ctx, cmd, driver, &got)
	if time.Since(start) > 2*time.Second || got.Status != "late" || !got.Partial {
		t.Fatalf("after %s: %+v", time.Since(start), got)
	}
}

func TestTurnsRepeatedSandbox(t *testing.T) {
	if testing.Short() {
		t.Skip("requires bubblewrap")
	}
	for _, finding := range runtime.CheckHost(t.Context()) {
		if finding.Name == "bwrap" && finding.Level == runtime.LevelFail {
			t.Skip(finding.Detail)
		}
	}
	base := t.TempDir()
	bus := filepath.Join(base, "swarm-agy", "bus")
	if err := os.MkdirAll(filepath.Dir(bus), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bus, nil, 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
test ! -e "$HOME/last-turn"
touch "$HOME/last-turn"
test ! -e /run/swarm/agent.sock
test ! -e /inputs
read -r prompt
case "$prompt" in *"private inputs"*) ;; *) exit 2;; esac
cat <<'EOF_REPLY'
` + agyReply + "EOF_REPLY\n"
	if err := os.WriteFile(filepath.Join(base, "agy"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var in, out, diagnostics bytes.Buffer
	fmt.Fprintln(&in, `{"window":-1,"prompt":"","timeout_ms":1}`)
	for i := 0; i < 2; i++ {
		fmt.Fprintf(&in, "{\"window\":%d,\"prompt\":\"private inputs\",\"timeout_ms\":5000}\n", i)
	}
	c := &cli{stdin: &in, stdout: &out, stderr: &diagnostics, env: func(k string) string {
		return map[string]string{"HOME": base, "PATH": base, "XDG_RUNTIME_DIR": base}[k]
	}}
	if runTurns(c, []string{"--harness", "agy", "--id", "Q1", "--model", "fake", "--effort", "low"}) != 0 {
		t.Fatal(diagnostics.String())
	}
	decoder := json.NewDecoder(&out)
	for i := -1; i < 2; i++ {
		var reply turnOutput
		if err := decoder.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if i != reply.Window || reply.ID != "Q1" || i < 0 && reply.Status != "invalid" || i >= 0 && (reply.Status != "ok" || reply.Text != "ready" || reply.Partial || reply.Calls != 1) {
			t.Fatalf("window %d: %+v", i, reply)
		}
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("extra output: %v", err)
	}
}
