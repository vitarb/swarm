package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/stream"
)

// agy is the Antigravity CLI. Its login lives in a private Secret Service
// (see agy_service.go) whose bus socket is bound into the sandbox.
type agy struct{}

func (agy) Name() string          { return "agy" }
func (agy) Driver() stream.Driver { return newDriver("agy") }

// Paths inside the sandbox.
const (
	agyWorkerBus         = "/run/swarm-agy/bus"
	agyWorkerBinary      = "/opt/swarm-agy/agy"
	agyWorkerSwarmBinary = "/opt/swarm/bin/swarm"
)

func (agy) Probe(ctx context.Context, o ProbeOptions) Status {
	getenv := envOrOS(o.Getenv)
	exe, err := resolveBinary("agy", o.Binary, getenv)
	if err != nil {
		return Status{Detail: err.Error()}
	}
	st := Status{Installed: true, Version: agyVersion(ctx, exe)}
	if isFile(agyPathsFor(getenv).enrolled()) {
		st.Ready = true
	} else {
		st.Detail = "AgY needs one sign-in first; run `swarm login agy`"
	}
	return st
}

type versionCacheKey struct {
	path string
	size int64
	mod  int64
}

var (
	agyVersionMu    sync.Mutex
	agyVersionCache = map[versionCacheKey]string{}
)

// agyVersion reads `agy --version`, cached by binary path, size and mtime so
// periodic node reprobes do not re-exec the CLI unless the binary changes.
func agyVersion(ctx context.Context, exe string) string {
	fi, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	key := versionCacheKey{path: exe, size: fi.Size(), mod: fi.ModTime().UnixNano()}
	agyVersionMu.Lock()
	v, ok := agyVersionCache[key]
	agyVersionMu.Unlock()
	if ok {
		return v
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, exe, "--version")
	// A child the CLI leaves holding the pipes must not outlast the timeout.
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if s := strings.TrimSpace(line); s != "" {
				v = s
				break
			}
		}
	}
	agyVersionMu.Lock()
	if len(agyVersionCache) > 32 {
		clear(agyVersionCache)
	}
	agyVersionCache[key] = v
	agyVersionMu.Unlock()
	return v
}

func (agy) Prepare(ctx context.Context, r Request) (*Plan, error) {
	getenv := envOrOS(r.Getenv)
	p := agyPathsFor(getenv)
	if !r.SingleTurn && !isFile(p.enrolled()) {
		return nil, fmt.Errorf("AgY needs one sign-in first; run `swarm login agy`")
	}
	exe, err := resolveBinary("agy", r.Binary, getenv)
	if err != nil {
		return nil, err
	}
	if r.SingleTurn {
		if _, err := os.Stat(p.bus()); err != nil {
			return nil, fmt.Errorf("turns requires the AgY login service: %w", err)
		}
	} else if err := ensureAgyService(ctx, getenv); err != nil {
		return nil, err
	}

	prompt, err := os.ReadFile(r.Prompt)
	if err != nil {
		return nil, fmt.Errorf("cannot read the prompt: %w", err)
	}
	stdin := filepath.Join(r.Dir, "agy-stdin.jsonl")
	if err := os.WriteFile(stdin, agyStdin(string(prompt)), 0o600); err != nil {
		return nil, fmt.Errorf("cannot write AgY's input: %w", err)
	}
	if r.Home != "" && !r.SingleTurn {
		if err := writeAgyWorkerHooks(r.Home); err != nil {
			return nil, fmt.Errorf("cannot write AgY's deadline hook: %w", err)
		}
	}

	argv := []string{agyWorkerBinary}
	if r.Model != "" {
		argv = append(argv, "--model", r.Model)
	}
	settings := agySettings(r.ReadPaths)
	if r.SingleTurn {
		argv = append(argv, "--no-server")
		// No tool calls are part of this protocol. Also reject any tool
		// activity in the stream, including new, unknown tool names.
		settings = `{"useG1Credits":false,"enableTerminalSandbox":false,"permissions":{"deny":["command(*)","read_file(*)","write_file(*)","edit_file(*)","list_dir(*)","grep_search(*)","find_by_name(*)","mcp(*)","invoke_subagent(*)","define_subagent(*)","manage_subagents(*)","send_message(*)","schedule(*)","run_workflow(*)","swarm(*)","web_search(*)","read_url_content(*)"]}}`
	}
	argv = append(argv,
		"--mode", "accept-edits",
		"--disable-slash-commands",
		"--settings", settings,
		"--log-file", "/dev/null",
		"--input-format", "stream-json",
		"--output-format", "stream-json")
	if r.Effort != "" {
		argv = append(argv, "--effort", r.Effort)
	}
	argv = append(argv, r.ExtraArgs...) // the prompt arrives on stdin
	return &Plan{
		Argv: argv,
		Env:  map[string]string{"DBUS_SESSION_BUS_ADDRESS": "unix:path=" + agyWorkerBus},
		Binds: []Bind{
			{Source: exe, Target: agyWorkerBinary},
			{Source: p.bus(), Target: agyWorkerBus},
		},
		Stdin:   stdin,
		Timeout: r.Timeout,
	}, nil
}

// agyStdin is the one stream-json user line AgY reads its task from.
func agyStdin(prompt string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"event": "user", "message": map[string]any{"content": prompt}})
	return buf.Bytes() // Encode ends the line with "\n"
}

// agySettings is the per-run settings JSON. AgY's own terminal sandbox
// cannot start inside the outer one (nested user namespaces), so it is off;
// tool permissions are pre-granted so the run never stops to ask.
func agySettings(readPaths []string) string {
	allow := []string{}
	// Directories outside the workspace the agent reads.
	for _, d := range []string{"/inputs", "/inbox"} {
		for _, tool := range []string{"read_file", "list_dir", "find_by_name", "grep_search"} {
			allow = append(allow, tool+"("+d+")")
		}
	}
	allow = append(allow, "write_file(/publish)", "command(*)")
	for _, p := range readPaths {
		if !strings.HasPrefix(p, "/workspace/") {
			allow = append(allow, "read_file("+p+")")
		}
	}
	deny := []string{"mcp(*)"}
	b, _ := json.Marshal(map[string]any{
		"useG1Credits":          false,
		"enableTerminalSandbox": false,
		"toolPermission":        "always-proceed",
		"permissions":           map[string]any{"allow": allow, "deny": deny},
	})
	return string(b)
}

// writeAgyWorkerHooks stages the PreInvocation hook in the attempt's isolated
// HOME (/worker/.gemini/config/hooks.json). It emits trusted soft-deadline
// systemMessage notices from /inbox/deadline.json and fixed-text unread-inbox
// userMessage notices when /inbox/messages.jsonl advances, without ever
// injecting raw peer/lead text into hook output.
func writeAgyWorkerHooks(home string) error {
	cfgDir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return err
	}
	doc := map[string]any{
		"swarm-runtime": map[string]any{
			"PreInvocation": []map[string]any{
				{
					"type":    "command",
					"command": agyWorkerSwarmBinary + " _worker-hook agy pre-invocation",
					"timeout": 2,
				},
			},
		},
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cfgDir, "hooks.json"), append(b, '\n'), 0o600)
}
