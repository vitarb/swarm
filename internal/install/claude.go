package install

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/config"
)

// Claude Code owns its config file and rewrites it constantly, so we go
// through its CLI to change it and only read the file to skip a no-op.

type claudeReg struct {
	command   string
	args      []string
	customEnv bool
	exists    bool
}

func (j *job) claude(ctx context.Context, mcpArgs []string) {
	command := append([]string{j.Binary}, mcpArgs...)
	add := append([]string{"mcp", "add", "--scope", "user", "--transport", "stdio", j.server, "--"}, command...)
	remove := []string{"mcp", "remove", j.server, "--scope", "user"}
	reg, known := j.claudeRegistered()
	target := strings.Join(command, " ")

	if j.remove {
		if known && !reg.exists {
			j.say("claude", "mcp", "absent "+j.server)
			return
		}
	} else if known && reg.exists && reg.command == j.Binary && slices.Equal(reg.args, mcpArgs) && !reg.customEnv {
		j.say("claude", "mcp", fmt.Sprintf("unchanged %s -> %s", j.server, target))
		return
	}
	if known && reg.exists && !j.Force && !j.isManagedClaude(reg) {
		j.say("claude", "mcp", fmt.Sprintf("left alone %s: existing custom user-scope entry (pass --force to overwrite)", j.server))
		return
	}
	exe, err := j.LookPath("claude")
	if err != nil {
		args := add
		if j.remove {
			args = remove
		}
		j.say("claude", "mcp", "claude is not on PATH; run later: "+shellJoin(append([]string{"claude"}, args...)))
		return
	}
	if j.DryRun {
		if j.remove {
			j.did("claude", "mcp", "removed", j.server)
		} else {
			j.did("claude", "mcp", "registered", fmt.Sprintf("%s -> %s", j.server, target))
		}
		return
	}
	// Check user-scope config when readable so a project-scoped .mcp.json entry
	// does not break user-scope registration. Fall back to `claude mcp get`
	// only when the user config could not be parsed.
	exists := false
	if known {
		exists = reg.exists
	} else {
		exists = j.claudeRun(ctx, exe, "mcp", "get", j.server) == nil
	}
	if exists {
		if err := j.claudeRun(ctx, exe, remove...); err != nil {
			j.fail("claude", "mcp", err)
			return
		}
	}
	if j.remove {
		if exists {
			j.did("claude", "mcp", "removed", j.server)
		} else {
			j.say("claude", "mcp", "absent "+j.server)
		}
		return
	}
	if err := j.claudeRun(ctx, exe, add...); err != nil {
		j.fail("claude", "mcp", err)
		return
	}
	j.did("claude", "mcp", "registered", fmt.Sprintf("%s -> %s", j.server, target))
}

// isManagedClaude reports whether a user-scope Claude MCP entry matches a
// registration created by swarm install (current or legacy untagged).
func (j *job) isManagedClaude(reg claudeReg) bool {
	if !reg.exists || reg.customEnv {
		return false
	}
	if !filepath.IsAbs(reg.command) || (filepath.Base(reg.command) != config.AppName && reg.command != j.Binary) {
		return false
	}
	untagged := slices.Equal(reg.args, []string{"mcp"})
	tagged := len(reg.args) == 3 && slices.Equal(reg.args, mcpArgs(reg.args[2]))
	return untagged || tagged
}

// claudeRun runs the claude CLI against the same profile the installer was
// given: CLAUDE_CONFIG_DIR is passed through, or unset when it was not set.
func (j *job) claudeRun(ctx context.Context, exe string, args ...string) error {
	out, err := j.Run(ctx, Cmd{
		Path: exe,
		Args: args,
		Env:  []string{"HOME=" + j.Home, "CLAUDE_CONFIG_DIR=" + j.Getenv("CLAUDE_CONFIG_DIR")},
	})
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("claude %s: %v: %s", strings.Join(args[:2], " "), err, firstLine(msg))
		}
		return fmt.Errorf("claude %s: %v", strings.Join(args[:2], " "), err)
	}
	return nil
}

// claudeRegistered reads the user-scope registration from Claude Code's
// global config, reporting whether the file could be parsed (or did not exist).
func (j *job) claudeRegistered() (reg claudeReg, known bool) {
	path, _ := j.jsonMCPPath("claude")
	data, err := os.ReadFile(path)
	if err != nil {
		return claudeReg{}, os.IsNotExist(err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string         `json:"command"`
			Args    []string       `json:"args"`
			Env     map[string]any `json:"env"`
		} `json:"mcpServers"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return claudeReg{}, false
	}
	s, ok := cfg.MCPServers[j.server]
	if !ok {
		return claudeReg{}, true
	}
	return claudeReg{
		command:   s.Command,
		args:      s.Args,
		customEnv: len(s.Env) > 0,
		exists:    true,
	}, true
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// shellJoin quotes words for a command the user will paste.
func shellJoin(words []string) string {
	var b bytes.Buffer
	for i, w := range words {
		if i > 0 {
			b.WriteByte(' ')
		}
		if w != "" && !strings.ContainsAny(w, " \t\n'\"\\$`!*?[]{}()<>|&;#~") {
			b.WriteString(w)
			continue
		}
		b.WriteString("'" + strings.ReplaceAll(w, "'", `'\''`) + "'")
	}
	return b.String()
}
