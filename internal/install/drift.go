package install

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/BurntSushi/toml"

	"github.com/vitarb/swarm/internal/config"
)

// Drift reports outdated installer-owned pieces of one harness integration.
// Never include config values or parser errors in doctor output.
type Drift struct {
	Harness string
	Skill   string
	MCP     string
}

// CheckDrift only reads local files. Missing integrations are optional.
func CheckDrift(o Options) []Drift {
	if o.Home == "" {
		return nil
	}
	if o.Getenv == nil {
		o.Getenv = func(string) string { return "" }
	}
	if o.LookPath == nil {
		o.LookPath = PathLookup(o.Getenv)
	}
	j := newJob(o, false)
	want := renderSkill()
	var out []Drift
	for _, h := range Harnesses {
		if !j.present(h) {
			continue
		}
		d := Drift{Harness: h}
		p := filepath.Join(j.harnessDir(h), "skills", config.AppName, "SKILL.md")
		data, _, _ := readOptional(p)
		managed := isOurSkill(data)
		if managed && string(data) != want {
			d.Skill = fmt.Sprintf("%s is outdated (%.6x != %.6x)", j.short(p), sha256.Sum256(data), sha256.Sum256([]byte(want)))
		}
		if h == "codex" || managed {
			d.MCP = j.mcpDrift(h)
		}
		if d.Skill != "" || d.MCP != "" {
			out = append(out, d)
		}
	}
	return out
}

type mcpCommand struct {
	Command string   `json:"command" toml:"command"`
	Args    []string `json:"args" toml:"args"`
}

func (j *job) mcpDrift(h string) string {
	var cmd mcpCommand
	if h == "codex" {
		// Only inspect the block owned by the installer.
		b, err := os.ReadFile(filepath.Join(j.harnessDir(h), "config.toml"))
		if err != nil {
			return ""
		}
		text := string(b)
		at, end := codexBlockRange(text)
		if at < 0 {
			return ""
		}
		var cfg struct {
			Servers map[string]mcpCommand `toml:"mcp_servers"`
		}
		if _, err := toml.Decode(text[at:end], &cfg); err != nil {
			return ""
		}
		cmd = cfg.Servers[j.server]
	} else {
		// The JSON formats have no ownership marker. Require both a managed
		// skill and the installer entry shape, excluding custom args or env.
		path, keys := j.jsonMCPPath(h)
		b, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		_, servers, err := objectAt(b, keys)
		if err != nil || servers == nil {
			return ""
		}
		m := servers.find(j.server)
		if m == nil {
			return ""
		}
		raw := b[m.valStart:m.valEnd]
		if h == "opencode" {
			var e opencodeEntry
			if json.Unmarshal(raw, &e) != nil || len(e.Command) == 0 {
				return ""
			}
			cmd = mcpCommand{Command: e.Command[0], Args: e.Command[1:]}
		} else if json.Unmarshal(raw, &cmd) != nil {
			return ""
		}
		if !filepath.IsAbs(cmd.Command) || (filepath.Base(cmd.Command) != config.AppName && cmd.Command != j.Binary) {
			return ""
		}
		untagged := slices.Equal(cmd.Args, []string{"mcp"})
		tagged := len(cmd.Args) == 3 && slices.Equal(cmd.Args, mcpArgs(cmd.Args[2]))
		if (!untagged && !tagged) || !sameJSON(raw, jsonMCPEntry(h, cmd.Command, cmd.Args)) {
			return ""
		}
	}
	if cmd.Command == "" {
		return ""
	}
	if !slices.Equal(cmd.Args, mcpArgs(h)) {
		return "MCP registration needs --lead-harness " + h
	}
	if j.Binary != "" && cmd.Command != j.Binary {
		registered, err := os.Stat(cmd.Command)
		current, curErr := os.Stat(j.Binary)
		if err != nil || curErr != nil || !os.SameFile(registered, current) {
			return "MCP registration points to a different Swarm executable"
		}
	}
	return ""
}
