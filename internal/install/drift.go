package install

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"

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
	j := newJob(o, false)
	want := renderSkill()
	var out []Drift
	for _, h := range Harnesses {
		if !j.present(h) {
			continue
		}
		d := Drift{Harness: h}
		p := filepath.Join(j.harnessDir(h), "skills", config.AppName, "SKILL.md")
		data, _, _ := ReadProfile(p)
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
		b, _, err := ReadProfile(filepath.Join(j.harnessDir(h), "config.toml"))
		if err != nil {
			return ""
		}
		text := string(b)
		at, end := codexBlockRange(text)
		if at < 0 {
			return ""
		}
		cmd = j.codexCommand(text[at:end])
	} else {
		// The JSON formats have no ownership marker. Require both a managed
		// skill and the installer entry shape, excluding custom args or env.
		path, keys := j.jsonMCPPath(h)
		b, _, err := ReadProfile(path)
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
		cmd = j.managedJSONCommand(h, b[m.valStart:m.valEnd])
	}
	if cmd.Command == "" {
		return ""
	}
	if !slices.Equal(cmd.Args, mcpArgs(h)) {
		return "MCP registration needs --lead-harness " + h
	}
	if j.Binary != "" && !sameExecutable(cmd.Command, j.Binary) {
		return "MCP registration points to a different Swarm executable"
	}
	return ""
}

func sameExecutable(a, b string) bool {
	if a == b {
		return true
	}
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}
