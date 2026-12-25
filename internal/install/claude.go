package install

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Claude Code owns its config file and rewrites it constantly, so we go
// through its CLI to change it and only read the file to skip a no-op.

func (j *job) claude(ctx context.Context, mcpArgs []string) {
	command := append([]string{j.Binary}, mcpArgs...)
	add := append([]string{"mcp", "add", "--scope", "user", "--transport", "stdio", j.server, "--"}, command...)
	remove := []string{"mcp", "remove", j.server, "--scope", "user"}
	registered, known := j.claudeRegistered()
	target := strings.Join(command, " ")

	if j.remove {
		if known && registered == "" {
			j.say("claude", "mcp", "absent "+j.server)
			return
		}
	} else if registered == target {
		j.say("claude", "mcp", fmt.Sprintf("unchanged %s -> %s", j.server, target))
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
	// Adding a name that exists fails, so an old registration goes first.
	exists := j.claudeRun(ctx, exe, "mcp", "get", j.server) == nil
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
// global config: "<command> <args>" or "", and whether the file could be
// read at all.
func (j *job) claudeRegistered() (cmdline string, known bool) {
	path := filepath.Join(j.Home, ".claude.json")
	if d := j.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		path = filepath.Join(j.expand(d), ".claude.json")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", os.IsNotExist(err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return "", false
	}
	s, ok := cfg.MCPServers[j.server]
	if !ok {
		return "", true
	}
	return strings.Join(append([]string{s.Command}, s.Args...), " "), true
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
