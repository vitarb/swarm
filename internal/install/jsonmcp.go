package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/config"
)

// The JSON entry shapes, as structs so the keys keep a readable order.
type agyEntry struct {
	Command        string                       `json:"command"`
	Args           []string                     `json:"args"`
	TimeoutSeconds int                          `json:"timeoutSeconds"`
	Tools          map[string]map[string]string `json:"tools"`
}

type piEntry struct {
	Command  string   `json:"command"`
	Args     []string `json:"args"`
	Exposure string   `json:"exposure"`
}

type opencodeTimeout struct {
	Execution int `json:"execution"`
}

type opencodeEntry struct {
	Type    string           `json:"type"`
	Command []string         `json:"command"`
	Timeout *opencodeTimeout `json:"timeout,omitempty"`
}

// jsonMCPPath and jsonMCPEntry describe the profiles shared by install and doctor.
func (j *job) jsonMCPPath(h string) (string, []string) {
	dir := j.harnessDir(h)
	keys := []string{"mcpServers"}
	switch h {
	case "claude":
		if j.Getenv("CLAUDE_CONFIG_DIR") == "" {
			dir = j.Home
		}
		return filepath.Join(dir, ".claude.json"), keys
	case "agy":
		return filepath.Join(dir, "mcp_config.json"), keys
	case "pi":
		return filepath.Join(dir, "mcp.json"), keys
	case "opencode":
		return filepath.Join(dir, "opencode.json"), []string{"mcp", "servers"}
	}
	panic("unknown JSON MCP harness: " + h)
}

func jsonMCPEntry(h, binary string, args []string) any {
	switch h {
	case "claude":
		// The CLI writes this shape for a user-scope stdio registration.
		return map[string]any{"type": "stdio", "command": binary, "args": args, "env": map[string]any{}}
	case "agy":
		return agyEntry{
			Command: binary, Args: args, TimeoutSeconds: 3600,
			// wait_agents blocks for long stretches by design; AgY must not
			// move it to the background and lose the result.
			Tools: map[string]map[string]string{"wait_agents": {"background": "off"}},
		}
	case "pi":
		return piEntry{Command: binary, Args: args, Exposure: "direct"}
	case "opencode":
		return opencodeEntry{
			Type: "local", Command: append([]string{binary}, args...),
			// Give MCP tool execution the same one-hour ceiling as AgY.
			Timeout: &opencodeTimeout{Execution: 3600000},
		}
	}
	panic("unknown JSON MCP harness: " + h)
}

// jsonMCPAt sets or removes <keyPath>.<server> in a harness's JSON file. It
// edits the text in place rather than re-encoding the document, so every
// other byte of the user's file stays as it was.
func (j *job) jsonMCPAt(h, path string, keyPath []string, entry any) {
	old, exists, err := ReadProfile(path)
	if err != nil {
		j.fail(h, "mcp", err)
		return
	}
	if j.remove && !exists {
		j.say(h, "mcp", "absent "+j.short(path))
		return
	}
	doc := old
	if len(bytes.TrimSpace(doc)) == 0 {
		doc = []byte("{}\n")
	}
	if _, servers, err := objectAt(doc, keyPath); err == nil && servers != nil {
		if m := servers.find(j.server); m != nil {
			j.managedMCP = j.managedJSONCommand(h, doc[m.valStart:m.valEnd])
			if !j.Force && j.managedMCP.Command == "" {
				j.skip(h, "mcp", fmt.Sprintf("left alone %s: existing custom %q entry (pass --force to overwrite)", j.short(path), j.server))
				return
			}
		}
	}
	var updated []byte
	var unchanged bool
	if j.remove {
		updated, unchanged, err = removeServerAt(doc, keyPath, j.server)
	} else {
		updated, unchanged, err = setServerAt(doc, keyPath, j.server, entry)
	}
	var bad badFile
	switch {
	case errors.As(err, &bad):
		j.skip(h, "mcp", fmt.Sprintf("left alone %s: %s", j.short(path), bad.why))
		return
	case err != nil:
		j.fail(h, "mcp", err)
		return
	case unchanged && j.remove:
		j.say(h, "mcp", "absent "+j.short(path))
		return
	case unchanged:
		j.say(h, "mcp", "unchanged "+j.short(path))
		return
	}
	// A file that held only our entry goes away with it.
	if j.remove && isEmptyObject(updated) {
		updated = nil
	}
	if !j.DryRun {
		if err := writeOrRemove(path, updated, 0o600); err != nil {
			j.fail(h, "mcp", err)
			return
		}
	}
	if j.remove {
		j.did(h, "mcp", "removed", fmt.Sprintf("%s from %s", j.server, j.short(path)))
	} else {
		j.did(h, "mcp", "registered", fmt.Sprintf("%s in %s", j.server, j.short(path)))
	}
}

// badFile is a file we leave alone because we cannot edit it safely.
type badFile struct{ why string }

func (b badFile) Error() string { return b.why }

// objectAt parses doc and walks keys down nested JSON objects. It returns
// the chain of parsed objects starting at the root; if every key exists,
// leaf points at the final object, otherwise leaf is nil.
func objectAt(doc []byte, keys []string) (chain []object, leaf *object, err error) {
	if !json.Valid(doc) {
		return nil, nil, badFile{"does not parse as JSON"}
	}
	at := skipWS(doc, 0)
	if doc[at] != '{' {
		return nil, nil, badFile{"the top level is not a JSON object"}
	}
	cur := parseObject(doc, at)
	chain = append(chain, cur)
	for i, k := range keys {
		m := cur.find(k)
		if m == nil {
			return chain, nil, nil
		}
		if doc[m.valStart] != '{' {
			return chain, nil, badFile{strings.Join(keys[:i+1], ".") + " is not a JSON object"}
		}
		cur = parseObject(doc, m.valStart)
		chain = append(chain, cur)
	}
	last := chain[len(chain)-1]
	return chain, &last, nil
}

func setServer(doc []byte, name string, entry any) (out []byte, unchanged bool, err error) {
	return setServerAt(doc, []string{"mcpServers"}, name, entry)
}

func setServerAt(doc []byte, keys []string, name string, entry any) (out []byte, unchanged bool, err error) {
	chain, srv, err := objectAt(doc, keys)
	if err != nil {
		return nil, false, err
	}
	for srv == nil {
		// Create the next missing object in keys; len(chain)-1 is its index.
		depth := len(chain) - 1
		parent := chain[depth]
		doc = parent.set(doc, keys[depth], map[string]any{})
		if chain, srv, err = objectAt(doc, keys); err != nil {
			return nil, false, err
		}
	}
	if m := srv.find(name); m != nil && sameJSON(doc[m.valStart:m.valEnd], entry) {
		return doc, true, nil
	}
	return srv.set(doc, name, entry), false, nil
}

func removeServer(doc []byte, name string) (out []byte, unchanged bool, err error) {
	return removeServerAt(doc, []string{"mcpServers"}, name)
}

func removeServerAt(doc []byte, keys []string, name string) (out []byte, unchanged bool, err error) {
	_, srv, err := objectAt(doc, keys)
	if err != nil {
		return nil, false, err
	}
	if srv == nil || srv.find(name) == nil {
		return doc, true, nil
	}
	doc = srv.delete(doc, name)
	// Drop any container objects in keys we leave empty, from innermost out.
	for depth := len(keys); depth > 0; depth-- {
		chain, leaf, err := objectAt(doc, keys[:depth])
		if err != nil {
			return nil, false, err
		}
		if leaf == nil || len(leaf.members) > 0 {
			break
		}
		parent := chain[depth-1]
		doc = parent.delete(doc, keys[depth-1])
	}
	return doc, false, nil
}

// sameJSON compares a raw JSON value with v by meaning, not by spelling.
func sameJSON(raw []byte, v any) bool {
	want, err := json.Marshal(v)
	if err != nil {
		return false
	}
	var a, b any
	return json.Unmarshal(raw, &a) == nil && json.Unmarshal(want, &b) == nil && reflect.DeepEqual(a, b)
}

func isEmptyObject(doc []byte) bool {
	var m map[string]any
	return json.Unmarshal(doc, &m) == nil && len(m) == 0
}

// managedJSONCommand returns the command only for MCP registrations
// created by swarm install (current or legacy untagged), without custom env or
// user-added fields.
func (j *job) managedJSONCommand(h string, raw []byte) mcpCommand {
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
		return mcpCommand{}
	}
	var cmd mcpCommand
	if h == "opencode" {
		var e opencodeEntry
		if json.Unmarshal(raw, &e) != nil || e.Type != "local" || len(e.Command) == 0 {
			return mcpCommand{}
		}
		cmd = mcpCommand{Command: e.Command[0], Args: e.Command[1:]}
	} else if json.Unmarshal(raw, &cmd) != nil {
		return mcpCommand{}
	}
	if !filepath.IsAbs(cmd.Command) || (filepath.Base(cmd.Command) != config.AppName && !sameExecutable(cmd.Command, j.Binary)) {
		return mcpCommand{}
	}
	tagged := len(cmd.Args) == 3 && slices.Equal(cmd.Args, mcpArgs(cmd.Args[2]))
	if !slices.Equal(cmd.Args, []string{"mcp"}) && !tagged {
		return mcpCommand{}
	}
	// Older registrations can omit optional defaults. An override (including
	// inside tools or timeout) makes the whole entry user-managed.
	defaults, err := json.Marshal(jsonMCPEntry(h, cmd.Command, cmd.Args))
	var want map[string]any
	if err != nil || json.Unmarshal(defaults, &want) != nil {
		return mcpCommand{}
	}
	for k, v := range fields {
		if expected, ok := want[k]; !ok || !reflect.DeepEqual(v, expected) {
			return mcpCommand{}
		}
	}
	return cmd
}
