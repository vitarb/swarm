package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/client"
)

// fakeLead records every call as "Method <request JSON>" and answers with
// its hooks, or with something plain when a hook is nil.
type fakeLead struct {
	mu    sync.Mutex
	calls []string
	log   *slog.Logger // when set, every call is logged too

	status     func(context.Context, client.StatusRequest) (*client.StatusResult, error)
	joinRun    func(context.Context, client.JoinRunRequest) (*client.JoinRunResult, error)
	spawn      func(context.Context, client.SpawnRequest) (*client.Agent, error)
	spawnBatch func(context.Context, client.SpawnBatchRequest) (*client.SpawnBatchResult, error)
	spawnFlow  func(context.Context, client.SpawnFlowRequest) (*client.SpawnFlowResult, error)
	wait       func(context.Context, client.WaitRequest) (*client.WaitResult, error)
	message    func(context.Context, client.MessageRequest) (*client.Message, error)
	inspect    func(context.Context, client.InspectRequest) (*client.Inspection, error)
	update     func(context.Context, client.UpdateRequest) (*client.Agent, error)
	retry      func(context.Context, client.RetryRequest) (*client.Agent, error)
	accept     func(context.Context, client.AcceptRequest) (*client.Agent, error)
	cancel     func(context.Context, client.CancelRequest) (*client.Agent, error)
	interrupt  func(context.Context, client.InterruptRequest) (*client.Agent, error)
	apply      func(context.Context, client.ApplyRequest) (*client.ApplyResult, error)
	closeRun   func(context.Context, client.CloseRunRequest) (*client.RunInfo, error)
}

func (f *fakeLead) record(method string, req any) {
	b, _ := json.Marshal(req)
	f.mu.Lock()
	f.calls = append(f.calls, method+" "+string(b))
	f.mu.Unlock()
	if f.log != nil {
		f.log.Info("fake lead call", "method", method, "req", string(b))
	}
}

func (f *fakeLead) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeLead) Status(ctx context.Context, r client.StatusRequest) (*client.StatusResult, error) {
	f.record("Status", r)
	if f.status != nil {
		return f.status(ctx, r)
	}
	return &client.StatusResult{Session: "s1", Agents: []client.Agent{}}, nil
}

func (f *fakeLead) JoinRun(ctx context.Context, r client.JoinRunRequest) (*client.JoinRunResult, error) {
	f.record("JoinRun", r)
	if f.joinRun != nil {
		return f.joinRun(ctx, r)
	}
	return &client.JoinRunResult{Run: r.Run, Primary: "main", Member: &client.MemberInfo{ID: "p1", Status: "planning"}}, nil
}

func (f *fakeLead) Spawn(ctx context.Context, r client.SpawnRequest) (*client.Agent, error) {
	f.record("Spawn", r)
	if f.spawn != nil {
		return f.spawn(ctx, r)
	}
	id := r.ID
	if id == "" {
		id = "a1"
	}
	return &client.Agent{ID: id, Run: "r1", State: "pending"}, nil
}

func (f *fakeLead) SpawnBatch(ctx context.Context, r client.SpawnBatchRequest) (*client.SpawnBatchResult, error) {
	f.record("SpawnBatch", r)
	if f.spawnBatch != nil {
		return f.spawnBatch(ctx, r)
	}
	ags := make([]client.Agent, len(r.Tasks))
	for i, t := range r.Tasks {
		id := t.ID
		if id == "" {
			id = fmt.Sprintf("a%d", i+1)
		}
		ags[i] = client.Agent{ID: id, Run: "r1", State: "pending"}
	}
	return &client.SpawnBatchResult{Run: "r1", Agents: ags}, nil
}

func (f *fakeLead) SpawnFlow(ctx context.Context, r client.SpawnFlowRequest) (*client.SpawnFlowResult, error) {
	f.record("SpawnFlow", r)
	if f.spawnFlow != nil {
		return f.spawnFlow(ctx, r)
	}
	return &client.SpawnFlowResult{Run: "r1", Flow: r.Flow, Prefix: r.Prefix, Preview: r.Preview, TaskCount: 3}, nil
}

func (f *fakeLead) Wait(ctx context.Context, r client.WaitRequest) (*client.WaitResult, error) {
	f.record("Wait", r)
	if f.wait != nil {
		return f.wait(ctx, r)
	}
	return &client.WaitResult{TimedOut: true}, nil
}

func (f *fakeLead) Message(ctx context.Context, r client.MessageRequest) (*client.Message, error) {
	f.record("Message", r)
	if f.message != nil {
		return f.message(ctx, r)
	}
	return &client.Message{ID: "m1", From: "lead", To: r.To, Kind: "note", Body: r.Text}, nil
}

func (f *fakeLead) Inspect(ctx context.Context, r client.InspectRequest) (*client.Inspection, error) {
	f.record("Inspect", r)
	if f.inspect != nil {
		return f.inspect(ctx, r)
	}
	return &client.Inspection{Text: "text of " + r.View}, nil
}

func (f *fakeLead) Update(ctx context.Context, r client.UpdateRequest) (*client.Agent, error) {
	f.record("Update", r)
	if f.update != nil {
		return f.update(ctx, r)
	}
	return &client.Agent{ID: r.ID, Run: "r1", State: "pending"}, nil
}

func (f *fakeLead) Retry(ctx context.Context, r client.RetryRequest) (*client.Agent, error) {
	f.record("Retry", r)
	if f.retry != nil {
		return f.retry(ctx, r)
	}
	return &client.Agent{ID: r.ID, Run: "r1", State: "pending"}, nil
}

func (f *fakeLead) Accept(ctx context.Context, r client.AcceptRequest) (*client.Agent, error) {
	f.record("Accept", r)
	if f.accept != nil {
		return f.accept(ctx, r)
	}
	return &client.Agent{ID: r.ID, Run: "r1", State: "timed_out", Accepted: true, Settled: true}, nil
}

func (f *fakeLead) Cancel(ctx context.Context, r client.CancelRequest) (*client.Agent, error) {
	f.record("Cancel", r)
	if f.cancel != nil {
		return f.cancel(ctx, r)
	}
	return &client.Agent{ID: r.ID, Run: "r1", State: "cancelled", Settled: true}, nil
}

func (f *fakeLead) Interrupt(ctx context.Context, r client.InterruptRequest) (*client.Agent, error) {
	f.record("Interrupt", r)
	if f.interrupt != nil {
		return f.interrupt(ctx, r)
	}
	return &client.Agent{ID: r.ID, Run: "r1", State: "running"}, nil
}

func (f *fakeLead) Apply(ctx context.Context, r client.ApplyRequest) (*client.ApplyResult, error) {
	f.record("Apply", r)
	if f.apply != nil {
		return f.apply(ctx, r)
	}
	return &client.ApplyResult{SHA: r.ExpectedSHA, Paths: []string{"a.go"}, Exact: true}, nil
}

func (f *fakeLead) CloseRun(ctx context.Context, r client.CloseRunRequest) (*client.RunInfo, error) {
	f.record("CloseRun", r)
	if f.closeRun != nil {
		return f.closeRun(ctx, r)
	}
	id := r.Run
	if id == "" {
		id = "r1"
	}
	return &client.RunInfo{ID: id, Status: "closed"}, nil
}

// conn is a scripted MCP client talking to Serve over in-memory pipes.
// Every line the server writes must be a JSON-RPC 2.0 message.
type conn struct {
	t    *testing.T
	in   *io.PipeWriter
	msgs chan map[string]json.RawMessage
	done chan error // Serve's return
	next int
}

const patience = 10 * time.Second // a guard against hangs, never a logic delay

func start(t *testing.T, o Options) *conn {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &conn{t: t, in: inW, msgs: make(chan map[string]json.RawMessage, 100), done: make(chan error, 1)}
	go func() {
		c.done <- Serve(context.Background(), inR, outW, o)
		outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, maxLine)
		for sc.Scan() {
			var m map[string]json.RawMessage
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil || string(m["jsonrpc"]) != `"2.0"` {
				t.Errorf("server wrote a line that is not JSON-RPC 2.0: %q", sc.Text())
				continue
			}
			c.msgs <- m
		}
		close(c.msgs)
	}()
	t.Cleanup(func() {
		inW.Close()
		select {
		case <-c.done:
		case <-time.After(patience):
			t.Error("Serve did not return after input ended")
			return
		}
		for range c.msgs { // the reader checks every last line before the test ends
		}
	})
	return c
}

func (c *conn) write(s string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, s+"\n"); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

func (c *conn) notify(method string, params any) {
	c.t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	c.write(string(b))
}

// send writes a request and returns its id.
func (c *conn) send(method string, params any) int {
	c.t.Helper()
	c.next++
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.next, "method": method, "params": params})
	c.write(string(b))
	return c.next
}

func (c *conn) recv() map[string]json.RawMessage {
	c.t.Helper()
	select {
	case m, ok := <-c.msgs:
		if !ok {
			c.t.Fatal("server closed its output")
		}
		return m
	case <-time.After(patience):
		c.t.Fatal("no message from the server")
	}
	return nil
}

// recvID returns the next message, which must be the response to id.
func (c *conn) recvID(id int) map[string]json.RawMessage {
	c.t.Helper()
	m := c.recv()
	if string(m["id"]) != fmt.Sprint(id) {
		c.t.Fatalf("got %s, want the response to %d", show(m), id)
	}
	return m
}

func (c *conn) request(method string, params any) map[string]json.RawMessage {
	c.t.Helper()
	return c.recvID(c.send(method, params))
}

// result is a request's result, failing on a JSON-RPC error.
func (c *conn) result(method string, params any, v any) {
	c.t.Helper()
	m := c.request(method, params)
	if m["error"] != nil {
		c.t.Fatalf("%s: error %s", method, m["error"])
	}
	if err := json.Unmarshal(m["result"], v); err != nil {
		c.t.Fatalf("%s: result %s: %v", method, m["result"], err)
	}
}

type callResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

// text is the single text item of a tool result.
func (r callResult) text(t *testing.T) string {
	t.Helper()
	if len(r.Content) != 1 || r.Content[0].Type != "text" {
		t.Fatalf("want one text item, got %+v", r.Content)
	}
	return r.Content[0].Text
}

func (c *conn) callTool(name string, args any) callResult {
	c.t.Helper()
	var r callResult
	c.result("tools/call", map[string]any{"name": name, "arguments": args}, &r)
	return r
}

func show(m map[string]json.RawMessage) string {
	b, _ := json.Marshal(m)
	return string(b)
}

// logBuffer is a logger whose output tests can check stayed off out.
func logBuffer() (*slog.Logger, *syncBuffer) {
	var b syncBuffer
	return slog.New(slog.NewTextHandler(&b, nil)), &b
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
