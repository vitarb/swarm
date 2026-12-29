package install

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/vitarb/swarm/internal/config"
)

// Codex reads MCP servers from config.toml, which users edit by hand, so our
// table lives in a marked block that is replaced or removed as a whole.

var (
	codexBegin = "# BEGIN " + config.AppName + " install (`" + config.AppName + " uninstall` removes this block)"
	codexEnd   = "# END " + config.AppName + " install"
)

// codexEnv is what Codex passes through from its own environment to the MCP
// server; it starts servers with a cleaned environment otherwise.
var codexEnv = []string{
	"CLAUDE_CONFIG_DIR", "CODEX_HOME", "CODEX_THREAD_ID", "HOME", "PI_CODING_AGENT_DIR", "PI_RUNTIME_ROOT",
	"SWARM_CONFIG", "SWARM_INSTANCE", "SWARM_SESSION", "SWARM_STATE_DIR",
	"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "XDG_STATE_HOME",
}

// codexApproved are the tools that change nothing in the user's repository,
// so Codex may call them without asking. Per-turn discovery joins a run with
// focus/scope metadata only, so join_run is approved too; apply_patch — the
// one tool that writes code — is never among them.
var codexApproved = []string{
	"swarm_status",
	"join_run",
	"spawn_agent",
	"spawn_agents",
	"spawn_flow",
	"wait_agents",
	"message_agent",
	"inspect_agent",
	"update_agent",
	"retry_agent",
	"accept_agent",
	"cancel_agent",
	"interrupt_agent",
	"close_run",
}

// CodexApproved returns the MCP tool names auto-approved in Codex's config.toml.
func CodexApproved() []string { return slices.Clone(codexApproved) }

func codexBlock(server, binary string, args []string) string {
	var b strings.Builder
	fmt.Fprintln(&b, codexBegin)
	fmt.Fprintf(&b, "[mcp_servers.%s]\n", server)
	fmt.Fprintf(&b, "command = %s\n", tomlString(binary))
	fmt.Fprintf(&b, "args = %s\n", tomlArray(args))
	fmt.Fprintf(&b, "env_vars = %s\n", tomlArray(codexEnv))
	fmt.Fprintln(&b, "startup_timeout_sec = 30")
	fmt.Fprintln(&b, "tool_timeout_sec = 3600")
	for _, tool := range codexApproved {
		fmt.Fprintf(&b, "\n[mcp_servers.%s.tools.%s]\napproval_mode = \"approve\"\n", server, tool)
	}
	fmt.Fprintln(&b, codexEnd)
	return b.String()
}

// tomlString quotes s as a TOML basic string; JSON's escapes are a subset.
func tomlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func tomlArray(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = tomlString(v)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// codexBlockRange locates the installer-owned block or returns (-1,-1).
func codexBlockRange(text string) (start, end int) {
	start = -1
	if strings.HasPrefix(text, codexBegin+"\n") {
		start = 0
	} else if i := strings.Index(text, "\n"+codexBegin+"\n"); i >= 0 {
		start = i + 1
	}
	if start < 0 {
		return -1, -1
	}
	n := strings.Index(text[start:], "\n"+codexEnd)
	if n < 0 {
		return -1, -1
	}
	end = start + n + 1 + len(codexEnd)
	if end < len(text) {
		if text[end] != '\n' {
			return -1, -1
		}
		end++
	}
	return start, end
}

func (j *job) codexCommand(block string) mcpCommand {
	var cfg struct {
		Servers map[string]mcpCommand `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(block, &cfg); err != nil {
		return mcpCommand{}
	}
	return cfg.Servers[j.server]
}

func (j *job) codex(dir string, args []string) {
	path := filepath.Join(dir, "config.toml")
	data, exists, err := ReadProfile(path)
	if err != nil {
		j.fail("codex", "mcp", err)
		return
	}
	text := string(data)
	at, end := codexBlockRange(text)
	rest := text
	if at >= 0 {
		j.managedMCP = j.codexCommand(text[at:end])
		if j.managedMCP.Command == "" {
			j.skip("codex", "mcp", fmt.Sprintf("left alone %s: invalid managed block", j.short(path)))
			return
		}
		rest = text[:at] + text[end:]
	}
	var parsed struct {
		MCPServers map[string]any `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(rest, &parsed); err != nil {
		j.skip("codex", "mcp", fmt.Sprintf("left alone %s: does not parse as TOML", j.short(path)))
		return
	}
	if _, ok := parsed.MCPServers[j.server]; ok {
		j.skip("codex", "mcp", fmt.Sprintf("left alone %s: it already has an unmarked [mcp_servers.%s]; remove it and rerun", j.short(path), j.server))
		return
	}
	if j.remove {
		if at < 0 {
			j.say("codex", "mcp", "absent "+j.short(path))
			return
		}
		// Undo the blank line install put before the block.
		if at > 0 && strings.HasSuffix(rest[:at], "\n\n") {
			rest = rest[:at-1] + rest[at:]
		}
		var out []byte
		if strings.TrimSpace(rest) != "" {
			out = []byte(rest)
		}
		j.writeCodex(path, out, "removed", "from")
		return
	}
	block := codexBlock(j.server, j.Binary, args)
	var out string
	switch {
	case at >= 0:
		out = rest[:at] + block + rest[at:]
	case strings.TrimSpace(text) == "":
		out = block
	default:
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		out = text + "\n" + block
	}
	if exists && out == string(data) {
		j.say("codex", "mcp", "unchanged "+j.short(path))
		return
	}
	j.writeCodex(path, []byte(out), "registered", "in")
}

func (j *job) writeCodex(path string, out []byte, verb, prep string) {
	if !j.DryRun {
		if err := writeOrRemove(path, out, 0o600); err != nil {
			j.fail("codex", "mcp", err)
			return
		}
	}
	j.did("codex", "mcp", verb, fmt.Sprintf("%s %s %s", j.server, prep, j.short(path)))
}
