// Package mcp is swarm's Model Context Protocol server: client.Lead offered
// to an agent CLI as fourteen single-verb tools over stdio.
//
// The protocol is newline-delimited JSON-RPC 2.0. Tool calls run
// concurrently, because wait_agents may block for minutes while the Lead
// keeps working; everything written to out is serialized.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"

	"github.com/vitarb/swarm/internal/client"
)

// protocolVersions are the MCP revisions this server speaks, oldest first.
var protocolVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}

// structuredSince is the first revision with structuredContent in tool
// results. Revisions are dates, so they compare as strings.
const structuredSince = "2025-06-18"

// maxLine bounds one incoming message; a task text is the largest thing a
// client sends.
const maxLine = 16 << 20

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
)

// leadInstructions reach the Lead's system prompt through initialize, so
// they state the loop once instead of every description repeating it.
const leadInstructions = "Agents on swarm run in isolated sandboxes across long-lived shared runs per repository (or scratch runs with workspace=\"none\"). " +
	"Before planning or editing repository code when concurrent sessions may be active, call swarm_status to check active repo_runs, members, roles, flows, and fleet occupancy. " +
	"If an open run is already active on this repo, call join_run(status: \"planning\", focus: \"...\", scope: [...]) to coordinate, discover overlaps, and inspect in-flight work before staging changes. " +
	"Launch code-delivery recipes with spawn_flow (implement-accept, implement-concurrent; preview: true for dry-run), a custom DAG with spawn_agents, or one agent with spawn_agent (including Depth-3 org trees via max_children and child_role); " +
	"block with wait_agents (or wait_messages: true) until agents settle, a gate is ready, a peer updates, or a message arrives (send notes or answer worker questions with message_agent); " +
	"inspect with inspect_agent (including view: \"prompt\" before releasing another member's gate with expected_rev via update_agent); " +
	"recover failures with retry_agent or accept_agent; land code with apply_patch (the only tool that edits your checkout); reuse the open repo run across tracks and call close_run only when finishing the overall project or workstream."

type Options struct {
	Lead    client.Lead
	Version string
	Log     *slog.Logger // stderr diagnostics; never stdout
}

// Serve speaks MCP on in/out until in ends or ctx is done. Either way the
// calls still running are cancelled and have finished when it returns.
func Serve(ctx context.Context, in io.Reader, out io.Writer, o Options) error {
	if o.Lead == nil {
		return errors.New("mcp: no Lead")
	}
	return newServer(o, leadTools(o.Lead), out).serve(ctx, in)
}

type server struct {
	o     Options
	log   *slog.Logger
	tools []*tool

	wmu sync.Mutex // serializes writes to out
	out io.Writer

	mu       sync.Mutex
	proto    string                        // negotiated revision
	inflight map[string]context.CancelFunc // tool calls by request id
	wg       sync.WaitGroup
}

func newServer(o Options, tools []*tool, out io.Writer) *server {
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if o.Version == "" {
		o.Version = "dev"
	}
	return &server{o: o, log: log, tools: tools, out: out,
		proto: protocolVersions[len(protocolVersions)-1], inflight: map[string]context.CancelFunc{}}
}

type line struct {
	data    []byte
	tooLong bool
}

func (s *server) serve(ctx context.Context, in io.Reader) error {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		s.wg.Wait()
	}()

	lines := make(chan line)
	readErr := make(chan error, 1)
	go func() {
		r := bufio.NewReaderSize(in, 64<<10)
		for {
			l, err := readLine(r)
			if len(l.data) > 0 || l.tooLong {
				select {
				case lines <- l:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case l := <-lines:
			if l.tooLong {
				s.sendError(nil, codeInvalidRequest, fmt.Sprintf("message exceeds %d bytes", maxLine))
				continue
			}
			s.handle(ctx, l.data)
		case err := <-readErr:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// readLine reads up to and including '\n', or to the end of input. A line
// over maxLine is consumed and reported, not kept.
func readLine(r *bufio.Reader) (line, error) {
	var l line
	for {
		chunk, err := r.ReadSlice('\n')
		if !l.tooLong {
			if len(l.data)+len(chunk) > maxLine {
				l = line{tooLong: true}
			} else {
				l.data = append(l.data, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return l, err
	}
}

// message is any incoming JSON-RPC message, with every field kept raw so a
// malformed one can still be answered with its id.
type message struct {
	JSONRPC json.RawMessage `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  json.RawMessage `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

func (s *server) handle(ctx context.Context, data []byte) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return
	}
	if !json.Valid(data) {
		s.sendError(nil, codeParse, "parse error: not valid JSON")
		return
	}
	if data[0] == '[' {
		s.sendError(nil, codeInvalidRequest, "batches are not supported")
		return
	}
	var m message
	if data[0] != '{' || json.Unmarshal(data, &m) != nil {
		s.sendError(nil, codeInvalidRequest, "a message must be a JSON object")
		return
	}
	id := m.ID
	if id != nil && !validID(id) {
		s.sendError(nil, codeInvalidRequest, "id must be a string or a number")
		return
	}
	var method string
	if string(m.JSONRPC) != `"2.0"` || m.Method != nil && json.Unmarshal(m.Method, &method) != nil {
		if id != nil {
			s.sendError(id, codeInvalidRequest, `want "jsonrpc": "2.0" and a string method`)
		}
		return
	}
	if m.Method == nil {
		// A response to a request this server never sends, or nothing.
		if id != nil && m.Result == nil && m.Error == nil {
			s.sendError(id, codeInvalidRequest, "missing method")
		}
		return
	}
	params := bytes.TrimSpace(m.Params)
	if string(params) == "null" {
		params = nil
	}
	if len(params) > 0 && params[0] != '{' {
		if id != nil {
			s.sendError(id, codeInvalidParams, "params must be an object")
		}
		return
	}
	if id == nil {
		s.notification(method, params)
		return
	}

	switch method {
	case "initialize":
		s.initialize(id, params)
	case "ping":
		s.sendResult(id, struct{}{})
	case "tools/list":
		defs := make([]toolDef, len(s.tools))
		for i, t := range s.tools {
			defs[i] = t.def()
		}
		s.sendResult(id, map[string]any{"tools": defs})
	case "tools/call":
		s.call(ctx, id, params)
	default:
		s.sendError(id, codeMethodNotFound, "method not found: "+method)
	}
}

func validID(id json.RawMessage) bool {
	var v any
	if json.Unmarshal(id, &v) != nil {
		return false
	}
	switch v.(type) {
	case string, float64:
		return true
	}
	return false
}

func (s *server) notification(method string, params json.RawMessage) {
	if method != "notifications/cancelled" {
		return // notifications/initialized and anything else need nothing
	}
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(params, &p) != nil || p.RequestID == nil {
		return
	}
	s.mu.Lock()
	cancel := s.inflight[idKey(p.RequestID)]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func idKey(id json.RawMessage) string { return string(bytes.TrimSpace(id)) }

func (s *server) initialize(id, params json.RawMessage) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p) // missing or odd params: answer with the newest
	v := protocolVersions[len(protocolVersions)-1]
	if slices.Contains(protocolVersions, p.ProtocolVersion) {
		v = p.ProtocolVersion
	}
	s.mu.Lock()
	s.proto = v
	s.mu.Unlock()

	result := map[string]any{
		"protocolVersion": v,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]string{"name": "swarm", "version": s.o.Version},
		"instructions":    leadInstructions,
	}
	s.sendResult(id, result)
}

func (s *server) structured() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proto >= structuredSince
}

func (s *server) call(ctx context.Context, id, params json.RawMessage) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      struct {
			ProgressToken json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
	}
	if json.Unmarshal(params, &p) != nil || p.Name == "" {
		s.sendError(id, codeInvalidParams, "tools/call needs params.name, a string")
		return
	}
	t := s.tool(p.Name)
	if t == nil {
		s.sendError(id, codeInvalidParams, fmt.Sprintf("unknown tool %q", p.Name))
		return
	}

	key := idKey(id)
	s.mu.Lock()
	if _, dup := s.inflight[key]; dup {
		s.mu.Unlock()
		s.sendError(id, codeInvalidRequest, "a call with this id is still running")
		return
	}
	cctx, cancel := context.WithCancel(ctx)
	s.inflight[key] = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		res := s.run(cctx, t, p.Arguments, s.progress(p.Meta.ProgressToken))
		cancelled := cctx.Err() != nil
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
		cancel()
		// A cancelled request gets no response (MCP cancellation), and after
		// the input ended there is nobody to read one.
		if cancelled {
			s.log.Info("tool call cancelled", "tool", t.name, "id", key)
			return
		}
		s.sendResult(id, res)
	}()
}

func (s *server) tool(name string) *tool {
	for _, t := range s.tools {
		if t.name == name {
			return t
		}
	}
	return nil
}

// progress returns a function that sends notifications/progress for token,
// or does nothing when the client asked for none.
func (s *server) progress(token json.RawMessage) func(string) {
	if token == nil || string(token) == "null" {
		return func(string) {}
	}
	var mu sync.Mutex
	n := 0
	return func(msg string) {
		mu.Lock()
		n++
		p := n
		mu.Unlock()
		s.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress",
			"params": map[string]any{"progressToken": token, "progress": p, "message": msg}})
	}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // nil marshals as null
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (s *server) sendResult(id json.RawMessage, result any) {
	s.send(response{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *server) sendError(id json.RawMessage, code int, msg string) {
	s.log.Warn("rpc error", "code", code, "message", msg)
	s.send(response{JSONRPC: "2.0", ID: id, Error: &rpcError{code, msg}})
}

func (s *server) send(msg any) {
	b, err := compact(msg)
	if err != nil {
		s.log.Error("encode message", "err", err)
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if _, err := s.out.Write(append(b, '\n')); err != nil {
		s.log.Error("write message", "err", err)
	}
}

// compact is json.Marshal without HTML escaping: the text a model reads
// should say && and <, not && and <.
func compact(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
