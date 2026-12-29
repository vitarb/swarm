// Package install makes swarm available to the Lead harnesses on this
// machine: one MCP server registration and one skill file per harness, plus
// optionally a user service. Everything it reads from the environment is
// injected through Options, so tests never see the real home or profiles.
package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/config"
)

// Harnesses are the names --harness accepts, in the order they are handled.
var Harnesses = []string{"claude", "codex", "agy", "pi", "opencode"}

// Cmd is a vendor CLI invocation. Env holds KEY=VALUE overrides on top of the
// runner's own environment; an empty VALUE means the variable is unset, so a
// child never falls back to a profile the installer was not given.
type Cmd struct {
	Path string
	Args []string
	Env  []string
}

// Runner runs a command and returns its combined output.
type Runner func(ctx context.Context, cmd Cmd) ([]byte, error)

// Options is everything install and uninstall may touch.
type Options struct {
	Getenv          func(string) string
	Home            string
	LookPath        func(name string) (string, error)
	Run             Runner
	Binary          string   // absolute path of the swarm binary the harnesses start
	Only            []string // --harness; empty means every harness that is present
	Force           bool     // replace skill/hook files we did not write
	DryRun          bool
	Service         bool
	NoHooks         bool            // --no-hooks: skip context hook installation/removal
	HookPreferences map[string]bool // Per-assistant choices from a previous setup.
	RequireAll      bool            // Fail if any requested integration change must be skipped.
	SkipHarnesses   bool            // Manage only the binary link and optional service.
	SkipLink        bool            // Do not create, move, or remove the optional ~/.local/bin link.
	SkillOnly       bool            // --skill-only: update managed SKILL.md files only (leave MCP, hooks, link, and service untouched)
	Out             io.Writer
}

// Install registers swarm with each harness. It reports false if any action
// failed.
func Install(ctx context.Context, o Options) bool { return newJob(o, false).run(ctx) }

// Uninstall reverses Install for the same harness set.
func Uninstall(ctx context.Context, o Options) bool { return newJob(o, true).run(ctx) }

// serverName is the MCP server name. Some harnesses build tool names from it,
// so it avoids '-'.
func serverName() string { return strings.ReplaceAll(config.AppName, "-", "_") }

type job struct {
	Options
	remove     bool
	server     string
	failed     bool
	changed    bool
	conflict   string
	managedMCP mcpCommand
}

func newJob(o Options, remove bool) *job {
	if o.Getenv == nil {
		o.Getenv = func(string) string { return "" }
	}
	if o.LookPath == nil {
		o.LookPath = PathLookup(o.Getenv)
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	return &job{Options: o, remove: remove, server: serverName()}
}

func mcpArgs(h string) []string {
	return []string{"mcp", "--lead-harness", h}
}

func (o Options) WantsHooks(h string) bool {
	enabled, recorded := o.HookPreferences[h]
	return !o.NoHooks && (!recorded || enabled)
}

func (j *job) run(ctx context.Context) bool {
	if !j.SkillOnly && (j.Binary == "" || !filepath.IsAbs(j.Binary)) {
		j.fail("-", "-", fmt.Errorf("the swarm binary path %q is not absolute", j.Binary))
		return false
	}
	if j.Home == "" {
		j.fail("-", "-", errors.New("no home directory (HOME is not set)"))
		return false
	}
	for _, h := range Harnesses {
		if !j.present(h) {
			if !j.remove && !j.SkipHarnesses && len(j.Only) == 0 {
				j.say(h, "-", fmt.Sprintf("not found (pass --harness %s to set it up anyway)", h))
			}
			continue
		}
		j.register(ctx, h)
		if !j.SkillOnly && j.WantsHooks(h) {
			j.hook(h, j.harnessDir(h))
		}
	}
	if !j.SkillOnly {
		if !j.SkipLink {
			j.link()
		}
		j.service(ctx)
	}
	if j.changed && !j.DryRun {
		if j.remove {
			fmt.Fprintln(j.Out, "Restart running harness sessions to drop the tools.")
		} else if j.SkillOnly {
			fmt.Fprintln(j.Out, "Updated managed SKILL.md files.")
		} else {
			fmt.Fprintf(j.Out, "Restart running harness sessions to load the tools; `%s doctor` checks this machine.\n", config.AppName)
		}
	}
	return !j.failed
}

func (j *job) register(ctx context.Context, h string) {
	dir := j.harnessDir(h)
	if !j.SkillOnly {
		// The host may clear its environment or inherit another harness's
		// session IDs. Identify it directly in the MCP registration.
		args := mcpArgs(h)
		switch h {
		case "claude":
			j.claude(ctx, args)
		case "codex":
			j.codex(dir, args)
		default:
			path, keys := j.jsonMCPPath(h)
			j.jsonMCPAt(h, path, keys, jsonMCPEntry(h, j.Binary, args))
		}
	}
	j.skill(h, filepath.Join(dir, "skills", config.AppName, "SKILL.md"))
}

// present says whether to handle harness h: named by --harness, or (with no
// --harness) its profile exists or its CLI is on PATH.
func (j *job) present(h string) bool {
	if j.SkipHarnesses {
		return false
	}
	if len(j.Only) > 0 {
		return slices.Contains(j.Only, h)
	}
	if _, err := os.Lstat(j.harnessDir(h)); err == nil {
		return true
	}
	// The default user-scope registration lives outside ~/.claude. A
	// missing CLI or removed skill directory can leave it behind.
	if h == "claude" {
		path, _ := j.jsonMCPPath(h)
		if _, err := os.Lstat(path); err == nil {
			return true
		}
	}
	_, err := j.LookPath(h)
	return err == nil
}

func (j *job) harnessDir(h string) string {
	switch h {
	case "claude":
		return j.envDir("CLAUDE_CONFIG_DIR", ".claude")
	case "codex":
		return j.envDir("CODEX_HOME", ".codex")
	case "agy":
		return filepath.Join(j.Home, ".gemini", "config")
	case "pi":
		return j.envDir("PI_CODING_AGENT_DIR", filepath.Join(".pi", "agent"))
	case "opencode":
		if v := j.Getenv("OPENCODE_CONFIG_DIR"); v != "" {
			return j.expand(v)
		}
		if v := j.Getenv("XDG_CONFIG_HOME"); v != "" {
			return filepath.Join(j.expand(v), "opencode")
		}
		return filepath.Join(j.Home, ".config", "opencode")
	}
	return ""
}

func (j *job) envDir(name, homeRel string) string {
	if v := j.Getenv(name); v != "" {
		return j.expand(v)
	}
	return filepath.Join(j.Home, homeRel)
}

func (j *job) expand(p string) string { return expandHome(j.Home, p) }

func expandHome(home, p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[1:])
	}
	return p
}

// say prints one aligned action line.
func (j *job) say(harness, what, msg string) {
	fmt.Fprintf(j.Out, "%-8s %-7s %s\n", harness, what, msg)
}

// Record skipped changes separately from messages so inspection never relies on
// parsing terminal output.
func (j *job) skip(harness, what, msg string) {
	if j.RequireAll {
		j.failed = true
	}
	if j.conflict == "" {
		j.conflict = msg
	}
	j.say(harness, what, msg)
}

func (j *job) fail(harness, what string, err error) {
	j.failed = true
	j.skip(harness, what, "failed: "+err.Error())
}

// did reports a change, or the change a dry run would make.
func (j *job) did(harness, what, verb, rest string) {
	j.changed = true
	if j.DryRun {
		verb = "would " + dryVerb(verb)
	}
	j.say(harness, what, verb+" "+rest)
}

var dryVerbs = map[string]string{
	"wrote": "write", "registered": "register", "removed": "remove",
	"linked": "link", "enabled": "enable",
}

// dryVerb turns a past-tense report verb into the infinitive.
func dryVerb(v string) string {
	if d, ok := dryVerbs[v]; ok {
		return d
	}
	return v
}

// short abbreviates paths under the home directory for display.
func (j *job) short(p string) string {
	if rel, err := filepath.Rel(j.Home, p); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		return "~/" + rel
	}
	return p
}

// PathLookup finds executables on the PATH that getenv reports rather than
// the process's own, so a test's PATH is the only one consulted.
func PathLookup(getenv func(string) string) func(string) (string, error) {
	return func(name string) (string, error) {
		for _, dir := range filepath.SplitList(getenv("PATH")) {
			if dir == "" {
				continue
			}
			p := filepath.Join(dir, name)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
				return p, nil
			}
		}
		return "", fmt.Errorf("%s: not found on PATH", name)
	}
}
