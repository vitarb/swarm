package install

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Claude Code owns its config file and rewrites it constantly, so we go
// through its CLI to change it and only read the file to skip a no-op.

func (j *job) claude(ctx context.Context, mcpArgs []string) {
	command := append([]string{j.Binary}, mcpArgs...)
	add := append([]string{"mcp", "add", "--scope", "user", "--transport", "stdio", j.server, "--"}, command...)
	remove := []string{"mcp", "remove", j.server, "--scope", "user"}
	raw, err := j.claudeRegistered()
	if err != nil {
		j.fail("claude", "mcp", err)
		return
	}
	target := strings.Join(command, " ")
	j.managedMCP = j.managedJSONCommand("claude", raw)

	if j.remove {
		if raw == nil {
			j.say("claude", "mcp", "absent "+j.server)
			return
		}
	} else if j.managedMCP.Command == j.Binary && slices.Equal(j.managedMCP.Args, mcpArgs) {
		j.say("claude", "mcp", fmt.Sprintf("unchanged %s -> %s", j.server, target))
		return
	}
	if raw != nil && !j.Force && j.managedMCP.Command == "" {
		j.skip("claude", "mcp", fmt.Sprintf("left alone %s: existing custom user-scope entry (pass --force to overwrite)", j.server))
		return
	}
	exe, err := j.LookPath("claude")
	if err != nil {
		args := add
		if j.remove {
			args = remove
		}
		j.skip("claude", "mcp", "claude is not on PATH; run later: "+shellJoin(append([]string{"claude"}, args...)))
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
	if raw != nil {
		if err := j.claudeRun(ctx, exe, remove...); err != nil {
			j.fail("claude", "mcp", err)
			return
		}
	}
	if j.remove {
		j.did("claude", "mcp", "removed", j.server)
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
// global config. A missing registration returns nil without an error.
func (j *job) claudeRegistered() ([]byte, error) {
	path, keys := j.jsonMCPPath("claude")
	data, exists, err := ReadProfile(path)
	if err != nil || !exists {
		return nil, err
	}
	_, servers, err := objectAt(data, keys)
	if err != nil {
		return nil, fmt.Errorf("cannot parse %s: %w", j.short(path), err)
	}
	if servers == nil {
		return nil, nil
	}
	m := servers.find(j.server)
	if m == nil {
		return nil, nil
	}
	return data[m.valStart:m.valEnd], nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// shellJoin quotes words for a command the user will paste.
func shellJoin(words []string) string {
	var b strings.Builder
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
