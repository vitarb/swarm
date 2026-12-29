package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

func TestInitializeNegotiatesVersion(t *testing.T) {
	newest := protocolVersions[len(protocolVersions)-1]
	cases := []struct{ asked, want string }{
		{"2024-11-05", "2024-11-05"},
		{"2025-03-26", "2025-03-26"},
		{"2025-06-18", "2025-06-18"},
		{"2025-11-25", "2025-11-25"},
		{"2099-01-01", newest},
		{"", newest},
	}
	for _, tc := range cases {
		t.Run(tc.asked, func(t *testing.T) {
			c := start(t, Options{Lead: &fakeLead{}, Version: "1.2.3"})
			var r struct {
				ProtocolVersion string                     `json:"protocolVersion"`
				Capabilities    map[string]json.RawMessage `json:"capabilities"`
				ServerInfo      struct{ Name, Version string }
				Instructions    string `json:"instructions"`
			}
			c.result("initialize", map[string]any{"protocolVersion": tc.asked, "capabilities": map[string]any{},
				"clientInfo": map[string]string{"name": "test", "version": "0"}}, &r)
			if r.ProtocolVersion != tc.want {
				t.Errorf("protocolVersion = %q, want %q", r.ProtocolVersion, tc.want)
			}
			if len(r.Capabilities) != 1 || string(r.Capabilities["tools"]) != "{}" {
				t.Errorf("capabilities = %v, want tools only", r.Capabilities)
			}
			if r.ServerInfo.Name != "swarm" || r.ServerInfo.Version != "1.2.3" {
				t.Errorf("serverInfo = %+v", r.ServerInfo)
			}
			if r.Instructions == "" {
				t.Error("no instructions for the lead role")
			}
			c.notify("notifications/initialized", nil)
			c.result("ping", nil, &struct{}{})
		})
	}
}

func TestStructuredContentFollowsVersion(t *testing.T) {
	for _, tc := range []struct {
		version    string
		structured bool
	}{{"2025-03-26", false}, {"2025-06-18", true}, {"2025-11-25", true}} {
		t.Run(tc.version, func(t *testing.T) {
			c := start(t, Options{Lead: &fakeLead{}})
			c.result("initialize", map[string]any{"protocolVersion": tc.version}, &struct{}{})
			r := c.callTool("cancel_agent", map[string]any{"id": "a1"})
			if got := r.StructuredContent != nil; got != tc.structured {
				t.Fatalf("structuredContent present = %v, want %v", got, tc.structured)
			}
			if tc.structured && string(r.StructuredContent) != r.text(t) {
				t.Errorf("structuredContent %s differs from text %s", r.StructuredContent, r.text(t))
			}
		})
	}
}

// TestToolsList holds names, descriptions and schemas to a golden file, so a
// wording change is a deliberate diff. Run with -update to accept one.
func TestToolsList(t *testing.T) {
	c := start(t, Options{Lead: &fakeLead{}})
	m := c.request("tools/list", nil)
	var got bytes.Buffer
	if err := json.Indent(&got, m["result"], "", "  "); err != nil {
		t.Fatal(err)
	}
	got.WriteByte('\n')
	path := filepath.Join("testdata", "tools_lead.json")
	if *update {
		if err := os.WriteFile(path, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Errorf("tools/list differs from %s (run with -update to accept):\n%s", path, got.Bytes())
	}
}

func TestProtocolErrors(t *testing.T) {
	c := start(t, Options{Lead: &fakeLead{}})
	cases := []struct {
		name, line string
		id         string
		code       int
	}{
		{"not JSON", `{"jsonrpc":`, "null", codeParse},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, "null", codeInvalidRequest},
		{"not an object", `"ping"`, "null", codeInvalidRequest},
		{"wrong version", `{"jsonrpc":"1.0","id":7,"method":"ping"}`, "7", codeInvalidRequest},
		{"method not a string", `{"jsonrpc":"2.0","id":"x","method":5}`, `"x"`, codeInvalidRequest},
		{"bad id", `{"jsonrpc":"2.0","id":{},"method":"ping"}`, "null", codeInvalidRequest},
		{"no method", `{"jsonrpc":"2.0","id":8}`, "8", codeInvalidRequest},
		{"unknown method", `{"jsonrpc":"2.0","id":9,"method":"resources/list"}`, "9", codeMethodNotFound},
		{"params not an object", `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":[1]}`, "10", codeInvalidParams},
		{"call without name", `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{}}`, "11", codeInvalidParams},
		{"unknown tool", `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"run_worker"}}`, "12", codeInvalidParams},
	}
	for _, tc := range cases {
		c.write(tc.line)
		m := c.recv()
		var e struct{ Code int }
		if err := json.Unmarshal(m["error"], &e); err != nil || e.Code != tc.code || string(m["id"]) != tc.id {
			t.Errorf("%s: got %s, want error %d with id %s", tc.name, show(m), tc.code, tc.id)
		}
	}
	// Notifications, known or not, and responses are never answered.
	c.write(`{"jsonrpc":"2.0","method":"notifications/whatever"}`)
	c.write(`{"jsonrpc":"2.0","id":99,"result":{}}`)
	c.write("")
	c.result("ping", nil, &struct{}{})
}

func TestLeadToolsMapArguments(t *testing.T) {
	two := 2
	f := &fakeLead{
		wait: func(_ context.Context, r client.WaitRequest) (*client.WaitResult, error) {
			if len(r.IDs) == 0 {
				return &client.WaitResult{Note: "nothing to wait for"}, nil
			}
			return &client.WaitResult{Settled: []client.Agent{{ID: "a1", Run: "r1", State: "done", Settled: true,
				Summary: "fixed && tested <ok>", Patch: &client.Patch{SHA: "abc", Files: 1, Insertions: 2},
				Checks: []client.Check{{Name: "test", State: "failed", Exit: &two}}}}}, nil
		},
	}
	c := start(t, Options{Lead: f})
	cases := []struct {
		tool string
		args string
		call string // what the Lead got
		text string // what the model reads
	}{
		{"swarm_status", `{"run":"r1"}`, `Status {"run":"r1"}`, `{"session":"s1","agents":[]}`},
		{"join_run", `{"run":"r1","name":"metrics","status":"planning","focus":"metrics","scope":["internal/api"]}`,
			`JoinRun {"run":"r1","name":"metrics","status":"planning","focus":"metrics","scope":["internal/api"]}`,
			`{"run":"r1","primary":"main","member":{"id":"p1","status":"planning"}}`},
		{"spawn_agent",
			`{"task":"fix it","id":"fix","role":"worker","stage":"build","track":"t1","isolated":true,"skip_checks":true,"hold":true,"from":["a0"],"labels":{"gpu":"yes"},"cpu":1.5,"max_children":2.0,"child_role":"worker","harness":null}`,
			`Spawn {"task":"fix it","id":"fix","role":"worker","stage":"build","track":"t1","isolated":true,"hold":true,"from":["a0"],"skip_checks":true,"max_children":2,"child_role":"worker","cpu":1.5,"labels":{"gpu":"yes"}}`,
			`{"id":"fix","run":"r1","state":"pending","settled":false}`},
		{"spawn_agents",
			`{"goal":"ship it","new_run":true,"tasks":[{"id":"scout","task":"map repo","read_only":true},{"id":"fix","task":"apply fix","ref":["scout"],"skip_checks":true,"memory_mib":2048.0}]}`,
			`SpawnBatch {"goal":"ship it","new_run":true,"tasks":[{"id":"scout","task":"map repo","read_only":true},{"id":"fix","task":"apply fix","ref":["scout"],"skip_checks":true,"memory_mib":2048}]}`,
			`{"run":"r1","agents":[{"id":"scout","run":"r1","state":"pending","settled":false},{"id":"fix","run":"r1","state":"pending","settled":false}]}`},
		{"spawn_flow",
			`{"flow":"implement-accept","task":"add auth","prefix":"auth","harness":"codex","preview":true,"slices":[{"id":"api","task":"api"},{"id":"cli","task":"cli"}],"roles":{"accept":"architect"}}`,
			`SpawnFlow {"flow":"implement-accept","task":"add auth","prefix":"auth","harness":"codex","slices":[{"id":"api","task":"api"},{"id":"cli","task":"cli"}],"roles":{"accept":"architect"},"preview":true}`,
			`{"run":"r1","flow":"implement-accept","prefix":"auth","preview":true,"task_count":3}`},
		{"wait_agents", `{"run":"r1","ids":["a1"],"all":true,"wait_messages":true,"timeout_seconds":30}`,
			`Wait {"run":"r1","ids":["a1"],"all":true,"wait_messages":true,"timeout_seconds":30}`,
			`{"settled":[{"id":"a1","run":"r1","state":"done","settled":true,"summary":"fixed && tested <ok>",` +
				`"patch":{"sha":"abc","files":1,"insertions":2,"deletions":0},"checks":[{"name":"test","state":"failed","exit":2}]}]}`},
		{"wait_agents", `{}`, `Wait {}`, `{"note":"nothing to wait for"}`},
		{"message_agent", `{"to":"a1","text":"yes","reply_to":"q1","run":"r1"}`,
			`Message {"run":"r1","to":"a1","text":"yes","reply_to":"q1"}`,
			`{"id":"m1","from":"lead","to":"a1","kind":"note","body":"yes","time":"0001-01-01T00:00:00Z"}`},
		{"message_agent", `{"to":"a1","kind":"retraction","reply_to":"q1","run":"r1"}`,
			`Message {"run":"r1","to":"a1","kind":"retraction","text":"","reply_to":"q1"}`,
			`{"id":"m1","from":"lead","to":"a1","kind":"note","body":"","time":"0001-01-01T00:00:00Z"}`},
		{"update_agent", `{"id":"fix","expected_rev":2,"hold":false,"prompt_append":"check edge cases"}`,
			`Update {"id":"fix","expected_rev":2,"prompt_append":"check edge cases","hold":false}`,
			`{"id":"fix","run":"r1","state":"pending","settled":false}`},
		{"retry_agent", `{"id":"a1","memory_mib":4096.0,"from_conflict":"ref"}`,
			`Retry {"id":"a1","from_conflict":"ref","memory_mib":4096}`,
			`{"id":"a1","run":"r1","state":"pending","settled":false}`},
		{"accept_agent", `{"id":"a1","reason":"review report complete"}`,
			`Accept {"id":"a1","reason":"review report complete"}`,
			`{"id":"a1","run":"r1","accepted":true,"state":"timed_out","settled":true}`},
		{"cancel_agent", `{"id":"a1","reason":"wrong approach"}`,
			`Cancel {"id":"a1","reason":"wrong approach"}`,
			`{"id":"a1","run":"r1","state":"cancelled","settled":true}`},
		{"apply_patch", `{"id":"a1","expected_sha":"abc","dry_run":true}`,
			`Apply {"id":"a1","expected_sha":"abc","dry_run":true}`,
			`{"sha":"abc","paths":["a.go"],"exact":true}`},
		{"inspect_agent", `{"run":"r1","id":"a1","view":"handoff"}`,
			`Inspect {"run":"r1","id":"a1","view":"handoff"}`, `text of handoff`},
		{"inspect_agent", `{"run":"r1","id":"a1","view":"prompt"}`,
			`Inspect {"run":"r1","id":"a1","view":"prompt"}`, `text of prompt`},
		{"inspect_agent", `{"id":"a1","view":"log","attempt":2,"max_bytes":100}`,
			`Inspect {"id":"a1","view":"log","attempt":2,"max_bytes":100}`, `text of log`},
		{"inspect_agent", `{"id":"a1","view":"history","max_bytes":100}`,
			`Inspect {"id":"a1","view":"history","max_bytes":100}`, `text of history`},
		{"close_run", `{"run":"r1","reason":"done"}`,
			`CloseRun {"run":"r1","reason":"done"}`,
			`{"id":"r1","status":"closed","created":"0001-01-01T00:00:00Z","max_tasks":0,"agents":0,"budget_remaining":0}`},
	}
	for _, tc := range cases {
		before := len(f.Calls())
		var args map[string]any
		if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
			t.Fatal(err)
		}
		r := c.callTool(tc.tool, args)
		if r.IsError {
			t.Errorf("%s: error %q", tc.tool, r.text(t))
			continue
		}
		calls := f.Calls()[before:]
		if len(calls) != 1 || calls[0] != tc.call {
			t.Errorf("%s: Lead got %q, want %q", tc.tool, calls, tc.call)
		}
		if tc.text != "" && r.text(t) != tc.text {
			t.Errorf("%s: text\n got %s\nwant %s", tc.tool, r.text(t), tc.text)
		}
	}
}

func TestInspectViews(t *testing.T) {
	f := &fakeLead{inspect: func(_ context.Context, r client.InspectRequest) (*client.Inspection, error) {
		switch {
		case r.View == "" || r.View == client.ViewStatus:
			return &client.Inspection{Agent: &client.Agent{ID: r.ID, Run: "r1", State: "running"},
				Attempts: []client.Attempt{{N: 1, Node: "n1", Outcome: "running"}}}, nil
		case r.View == client.ViewFiles && r.Path == "":
			return &client.Inspection{}, nil
		case r.View == client.ViewDiff:
			return &client.Inspection{Text: "diff --git a b\n", Truncated: true, Bytes: 900}, nil
		case r.View == client.ViewChecks:
			return &client.Inspection{}, nil
		}
		return &client.Inspection{Text: "file body"}, nil
	}}
	c := start(t, Options{Lead: f})
	cases := []struct {
		args       map[string]any
		text       string
		structured bool
	}{
		{map[string]any{"id": "a1"}, `{"agent":{"id":"a1","run":"r1","state":"running","settled":false},"attempts":[{"n":1,"node":"n1","outcome":"running"}]}`, true},
		{map[string]any{"id": "a1", "view": "files"}, `{"files":[]}`, true},
		{map[string]any{"id": "a1", "view": "files", "path": "out/report.md"}, "file body", false},
		{map[string]any{"id": "a1", "view": "diff"}, "[truncated: showing 15 of 900 bytes]\ndiff --git a b\n", false},
		{map[string]any{"id": "a1", "view": "checks"}, "(empty)", false},
	}
	for _, tc := range cases {
		r := c.callTool("inspect_agent", tc.args)
		if r.IsError || r.text(t) != tc.text || (r.StructuredContent != nil) != tc.structured {
			t.Errorf("%v: got %+v, want text %q structured %v", tc.args, r, tc.text, tc.structured)
		}
	}
}

func TestBadArguments(t *testing.T) {
	f := &fakeLead{}
	c := start(t, Options{Lead: f})
	cases := []struct {
		tool string
		args any
		want string
	}{
		{"spawn_agent", map[string]any{"task": "x", "prompt": "y"},
			`unknown argument "prompt": spawn_agent takes task, id, title, role, stage, track, isolated, hold, key, harness, model, effort, from, from_conflict, ref, optional_ref, diff_base, input_files, read_only, skip_checks, max_children, child_role, timeout_seconds, cpu, memory_mib, node, labels, goal, new_run, run, max_tasks, max_parallel, workspace, dir, session`},
		{"spawn_agent", map[string]any{}, `missing required argument "task"`},
		{"spawn_agent", map[string]any{"task": ""}, `argument "task" must not be empty`},
		{"spawn_agent", map[string]any{"task": "x", "from": "a0"}, `argument "from" must be an array of strings, got a string`},
		{"spawn_agent", map[string]any{"task": "x", "labels": map[string]any{"n": 1}}, `argument "labels" must be an object of string values, got an object`},
		{"spawn_agents", map[string]any{"tasks": "not-array"}, `argument "tasks" must be an array of objects, got a string`},
		{"spawn_agents", map[string]any{"tasks": []any{"not-object"}}, `argument "tasks[0]" must be an object, got a string`},
		{"spawn_agents", map[string]any{"tasks": []any{map[string]any{"id": "a1"}}}, `missing required argument "tasks[0].task"`},
		{"spawn_agents", map[string]any{"tasks": []any{map[string]any{"task": "ok"}, map[string]any{"task": "ok"}, map[string]any{"task": "ok", "memory_mib": "big"}}},
			`argument "tasks[2].memory_mib" must be an integer, got a string`},
		{"spawn_agents", map[string]any{"tasks": []any{map[string]any{"task": "ok", "bogus": 1}}},
			`unknown argument "tasks[0].bogus": tasks[0] takes task, id, title, role, stage, track, isolated, hold, diff_base, input_files, harness, model, effort, from, from_conflict, ref, optional_ref, read_only, skip_checks, max_children, child_role, timeout_seconds, cpu, memory_mib, node, labels`},
		{"close_run", map[string]any{"force": true},
			`unknown argument "force": close_run takes run, reason, dir, session`},
		{"wait_agents", map[string]any{"timeout_seconds": "30"}, `argument "timeout_seconds" must be an integer, got a string`},
		{"wait_agents", map[string]any{"timeout_seconds": 1.5}, `argument "timeout_seconds" must be an integer, got the number 1.5`},
		{"wait_agents", map[string]any{"all": "yes"}, `argument "all" must be true or false, got a string`},
		{"inspect_agent", map[string]any{"id": "a1", "view": "patch"}, `argument "view" must be one of status, prompt, diff, result, log, checks, files, history, handoff, got "patch"`},
		{"apply_patch", map[string]any{"id": "a1"}, `missing required argument "expected_sha"`},
		{"cancel_agent", []string{"a1"}, `arguments must be a JSON object`},
	}
	for _, tc := range cases {
		r := c.callTool(tc.tool, tc.args)
		if !r.IsError || r.text(t) != tc.want {
			t.Errorf("%s %v: got %+v, want error %q", tc.tool, tc.args, r, tc.want)
		}
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Errorf("the Lead was called with bad arguments: %q", calls)
	}
}

func TestAmbiguousWorkerToolError(t *testing.T) {
	choice := &api.WorkerChoice{Eligible: []string{"claude", "codex"}, Problem: "multiple eligible worker harnesses"}
	c := start(t, Options{Lead: &fakeLead{
		spawn: func(context.Context, client.SpawnRequest) (*client.Agent, error) {
			return nil, &client.WorkerSelectionError{Worker: choice}
		},
	}})
	r := c.callTool("spawn_agent", map[string]any{"task": "inspect"})
	want, err := json.Marshal(map[string]any{"worker": choice})
	if err != nil || !r.IsError || r.text(t) != string(want) || !bytes.Equal(r.StructuredContent, want) {
		t.Fatalf("ambiguous worker response: %+v, expected %s", r, want)
	}
}

func TestLeadErrorIsToolError(t *testing.T) {
	f := &fakeLead{
		apply: func(context.Context, client.ApplyRequest) (*client.ApplyResult, error) {
			return nil, &client.ConflictError{ID: "a1", Paths: []string{"x.go", "y.go"}}
		},
		cancel: func(context.Context, client.CancelRequest) (*client.Agent, error) { return nil, nil },
	}
	c := start(t, Options{Lead: f})
	r := c.callTool("apply_patch", map[string]any{"id": "a1", "expected_sha": "abc"})
	want := (&client.ConflictError{ID: "a1", Paths: []string{"x.go", "y.go"}}).Error()
	if !r.IsError || r.text(t) != want {
		t.Errorf("got %+v, want error %q", r, want)
	}
	if r := c.callTool("cancel_agent", map[string]any{"id": "a1"}); !r.IsError {
		t.Errorf("a nil result with no error: got %+v, want an error", r)
	}
}

// blockingWait returns a fake whose Wait blocks until its context ends, and
// a channel closed when it saw that.
func blockingWait() (*fakeLead, chan struct{}, chan struct{}) {
	entered, ended := make(chan struct{}), make(chan struct{})
	f := &fakeLead{wait: func(ctx context.Context, _ client.WaitRequest) (*client.WaitResult, error) {
		close(entered)
		<-ctx.Done()
		close(ended)
		return nil, ctx.Err()
	}}
	return f, entered, ended
}

func TestBlockedWaitDoesNotDelayOtherCalls(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	f := &fakeLead{wait: func(ctx context.Context, _ client.WaitRequest) (*client.WaitResult, error) {
		close(entered)
		<-release
		return &client.WaitResult{TimedOut: true}, nil
	}}
	c := start(t, Options{Lead: f})
	waitID := c.send("tools/call", map[string]any{"name": "wait_agents", "arguments": map[string]any{}})
	<-entered
	r := c.callTool("message_agent", map[string]any{"to": "a1", "text": "hi"})
	if r.IsError {
		t.Fatalf("message_agent: %s", r.text(t))
	}
	close(release)
	m := c.recvID(waitID)
	if !strings.Contains(string(m["result"]), `\"timed_out\":true`) {
		t.Errorf("wait result = %s", m["result"])
	}
}

func TestCancelledNotificationCancelsCall(t *testing.T) {
	log, logs := logBuffer()
	// start's cleanup waits for all handlers. A ping can beat the cancelled
	// handler to the log even after the underlying wait has returned.
	t.Cleanup(func() {
		if !strings.Contains(logs.String(), "cancelled") {
			t.Errorf("cancellation not logged: %q", logs.String())
		}
	})
	f, entered, ended := blockingWait()
	c := start(t, Options{Lead: f, Log: log})
	waitID := c.send("tools/call", map[string]any{"name": "wait_agents"})
	<-entered
	c.notify("notifications/cancelled", map[string]any{"requestId": waitID, "reason": "user"})
	select {
	case <-ended:
	case <-time.After(patience):
		t.Fatal("the blocked call was not cancelled")
	}
	// A cancelled request gets no response: the next message is the ping's.
	c.result("ping", nil, &struct{}{})
}

func TestEndOfInputCancelsCalls(t *testing.T) {
	f, entered, ended := blockingWait()
	inR, inW := io.Pipe()
	var out syncBuffer
	done := make(chan error, 1)
	go func() { done <- Serve(context.Background(), inR, &out, Options{Lead: f}) }()
	io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait_agents"}}`+"\n")
	<-entered
	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve = %v, want nil at end of input", err)
		}
	case <-time.After(patience):
		t.Fatal("Serve did not return at end of input")
	}
	select {
	case <-ended:
	default:
		t.Error("Serve returned before the call ended")
	}
	if out.String() != "" {
		t.Errorf("wrote %q after input ended", out.String())
	}
}

func TestContextEndStopsServe(t *testing.T) {
	f, entered, ended := blockingWait()
	inR, inW := io.Pipe()
	defer inW.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, inR, io.Discard, Options{Lead: f}) }()
	io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait_agents"}}`+"\n")
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Serve = %v, want context.Canceled", err)
	}
	<-ended
}

func TestLogsStayOffOutput(t *testing.T) {
	log, logs := logBuffer()
	f := &fakeLead{log: log}
	c := start(t, Options{Lead: f, Log: log})
	c.result("initialize", map[string]any{"protocolVersion": "2025-11-25"}, &struct{}{})
	c.callTool("spawn_agent", map[string]any{"task": "x"})
	c.callTool("wait_agents", nil)
	c.write("not json")
	c.recv()
	if !strings.Contains(logs.String(), "fake lead call") {
		t.Errorf("the fake did not log: %q", logs.String())
	}
	// conn fails the test on any line that is not JSON-RPC.
}

func TestServeRejectsBadOptions(t *testing.T) {
	if err := Serve(context.Background(), strings.NewReader(""), io.Discard, Options{}); err == nil {
		t.Error("nil Lead accepted")
	}
}

func TestWaitAgentsSendsProgress(t *testing.T) {
	prev := waitProgressEvery
	waitProgressEvery = 25 * time.Millisecond
	t.Cleanup(func() { waitProgressEvery = prev })

	release := make(chan struct{})
	f := &fakeLead{
		wait: func(ctx context.Context, r client.WaitRequest) (*client.WaitResult, error) {
			select {
			case <-release:
				return &client.WaitResult{Settled: []client.Agent{{ID: "a1", State: "done", Settled: true}}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	c := start(t, Options{Lead: f})
	id := c.send("tools/call", map[string]any{
		"name":  "wait_agents",
		"_meta": map[string]any{"progressToken": "tok-1"},
	})
	m := c.recv()
	if string(m["method"]) != `"notifications/progress"` {
		t.Fatalf("first message = %s, want notifications/progress", show(m))
	}
	if !strings.Contains(string(m["params"]), `"progressToken":"tok-1"`) {
		t.Errorf("progress params = %s", m["params"])
	}
	close(release)
	for {
		m = c.recv()
		if string(m["method"]) == `"notifications/progress"` {
			continue
		}
		if string(m["id"]) != string(mustJSON(id)) {
			t.Fatalf("unexpected message %s", show(m))
		}
		if !strings.Contains(string(m["result"]), `"id":"a1"`) {
			t.Errorf("wait_agents result = %s", m["result"])
		}
		break
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestOversizedLineIsRejected(t *testing.T) {
	c := start(t, Options{Lead: &fakeLead{}})
	c.write(`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", maxLine) + `"}}`)
	m := c.recv()
	if m["error"] == nil {
		t.Fatalf("got %s, want an error", show(m))
	}
	c.result("ping", nil, &struct{}{})
}
