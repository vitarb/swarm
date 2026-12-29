package install

import (
	"context"
	"io"
	"path/filepath"
)

// Integration describes one lead assistant. Worker availability and login
// status are checked separately by the harness adapters.
type Integration struct {
	Harness       string `json:"harness"`
	Root          string `json:"-"`              // profile location used for receipt validation
	Detected      bool   `json:"detected"`       // CLI or profile exists
	Available     bool   `json:"available"`      // CLI is on PATH
	Installed     bool   `json:"installed"`      // skill and MCP registration are current
	CurrentBinary bool   `json:"current_binary"` // managed MCP uses this executable
	ManagedMCP    bool   `json:"managed_mcp"`    // owned MCP entry, even when stale
	Hooks         bool   `json:"hooks"`          // hook is current or not applicable
	Conflict      bool   `json:"conflict"`
	Detail        string `json:"detail,omitempty"`
}

// Inspect checks every assistant using the installer's own comparisons. It
// neither runs vendor tools nor writes profiles, even when Force is requested.
func Inspect(o Options) []Integration {
	o.Only, o.Out, o.SkipHarnesses = nil, io.Discard, false
	o.DryRun, o.Force, o.SkillOnly = true, false, false
	integrations := make([]Integration, 0, len(Harnesses))
	for _, h := range Harnesses {
		j := newJob(o, false)
		_, err := j.LookPath(h)
		item := Integration{Harness: h, Root: j.harnessDir(h), Available: err == nil, Detected: j.present(h)}
		if o.Home == "" || !filepath.IsAbs(o.Binary) {
			item.Conflict = true
			item.Detail = "need a home directory and absolute binary path"
		} else if !item.Detected {
			item.Hooks = h == "opencode"
		} else {
			j.register(context.Background(), h)
			item.ManagedMCP = j.managedMCP.Command != ""
			item.CurrentBinary = item.ManagedMCP && sameExecutable(j.managedMCP.Command, j.Binary)
			item.Installed = item.ManagedMCP && !j.changed && j.conflict == ""
			item.Detail = j.conflict
			j.changed, j.conflict = false, ""
			j.hook(h, item.Root)
			item.Hooks = !j.changed && j.conflict == ""
			if o.WantsHooks(h) && item.Detail == "" {
				item.Detail = j.conflict
			}
			item.Conflict = item.Detail != ""
		}
		// CLAUDE_CONFIG_DIR can move just the MCP file while leaving
		// the skill and hook directory unchanged. Track the registration.
		if h == "claude" {
			item.Root, _ = j.jsonMCPPath(h)
		}
		integrations = append(integrations, item)
	}
	return integrations
}
