package install

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	claudeSkill   = ".claude/skills/swarm/SKILL.md"
	codexSkill    = ".codex/skills/swarm/SKILL.md"
	agySkill      = ".gemini/config/skills/swarm/SKILL.md"
	piSkill       = ".pi/agent/skills/swarm/SKILL.md"
	opencodeSkill = ".config/opencode/skills/swarm/SKILL.md"
	codexFile     = ".codex/config.toml"
	agyFile       = ".gemini/config/mcp_config.json"
	piFile        = ".pi/agent/mcp.json"
	opencodeFile  = ".config/opencode/opencode.json"
)

var addCall = "claude mcp add --scope user --transport stdio swarm -- " + testBinary + " mcp --lead-harness claude"

func TestFreshInstall(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude", "codex", "agy", "pi", "opencode")
	r.bins = []string{"claude"}
	out, ok := r.install()
	if !ok {
		t.Fatalf("install failed:\n%s", out)
	}
	golden(t, "install.out", out)
	golden(t, "codex.toml", r.read(codexFile))
	golden(t, "agy.json", r.read(agyFile))
	golden(t, "pi.json", r.read(piFile))
	golden(t, "opencode.json", r.read(opencodeFile))
	if want := []string{addCall}; !slices.Equal(r.calls, want) {
		t.Errorf("calls = %q, want %q", r.calls, want)
	}
	// The child sees the profile the installer was given: none, so unset.
	if want := []string{"HOME=" + r.home, "CLAUDE_CONFIG_DIR="}; !slices.Equal(r.envs[0], want) {
		t.Errorf("claude env = %q, want %q", r.envs[0], want)
	}
	for _, s := range []string{claudeSkill, codexSkill, agySkill, piSkill, opencodeSkill} {
		body := r.read(s)
		if !strings.HasPrefix(body, "---\nname: swarm\n") || !strings.Contains(body, "\n---\n\n"+skillMarker+"\n\n") {
			t.Errorf("%s: frontmatter or marker wrong:\n%s", s, body[:200])
		}
		if !strings.Contains(body, "`swarm spawn`") || !strings.Contains(body, "`swarm_status()`") || !strings.Contains(body, "`spawn_flow(") || !strings.Contains(body, "`join_run(") {
			t.Errorf("%s: expected CLI/MCP tools missing", s)
		}
	}
	// Exactly the embedded text, apart from the marker.
	back := strings.Replace(r.read(piSkill), "\n"+skillMarker+"\n", "", 1)
	if back != skillText {
		t.Errorf("skill text changed beyond the marker:\n%s", back)
	}
	if fi, err := os.Stat(r.path(piFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("new MCP file mode = %v, %v; want 0600", fi.Mode(), err)
	}
}

func TestSecondInstallChangesNothing(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude", "codex", "agy", "pi", "opencode")
	r.bins = []string{"claude"}
	r.vars["PATH"] = r.path(".local/bin")
	if out, ok := r.install(); !ok {
		t.Fatal(out)
	}
	before := snapshot(t, r.home)
	r.calls = nil
	out, ok := r.install()
	if !ok {
		t.Fatal(out)
	}
	golden(t, "reinstall.out", out)
	if len(r.calls) != 0 {
		t.Errorf("second install ran %q", r.calls)
	}
	if after := snapshot(t, r.home); !mapsEqual(before, after) {
		t.Errorf("second install changed files")
	}
}

func TestUpgradeUntaggedMCP(t *testing.T) {
	r := newRig(t)
	r.harnessDirs(Harnesses...)
	r.bins = []string{"claude"}
	untagged := `{"mcpServers":{"swarm":{"command":"` + testBinary + `","args":["mcp"]}}}`
	for _, path := range []string{".claude.json", agyFile, piFile} {
		r.write(path, untagged)
	}
	r.write(codexFile, codexBlock("swarm", testBinary, []string{"mcp"}))
	r.write(opencodeFile, `{"mcp":{"servers":{"swarm":{"type":"local","command":["`+testBinary+`","mcp"]}}}}`)

	if out, ok := r.install(); !ok {
		t.Fatal(out)
	}
	if !slices.Contains(r.calls, addCall) {
		t.Errorf("Claude registration was not updated: %q", r.calls)
	}
	for path, h := range map[string]string{
		codexFile: "codex", agyFile: "agy", piFile: "pi", opencodeFile: "opencode",
	} {
		body := strings.Join(strings.Fields(r.read(path)), "")
		if !strings.Contains(body, `"mcp","--lead-harness","`+h+`"`) {
			t.Errorf("%s: missing host %q in %s", path, h, body)
		}
	}
}

func TestBinaryMoved(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude", "codex", "agy", "pi", "opencode")
	r.bins = []string{"claude"}
	r.vars["PATH"] = r.path(".local/bin")
	r.install()
	r.calls = nil
	moved := "/srv/new place/swarm"
	out, ok := r.install(binary(moved))
	if !ok {
		t.Fatal(out)
	}
	wantCalls := []string{"claude mcp remove swarm --scope user",
		"claude mcp add --scope user --transport stdio swarm -- " + moved + " mcp --lead-harness claude"}
	if !slices.Equal(r.calls, wantCalls) {
		t.Errorf("calls = %q, want %q", r.calls, wantCalls)
	}
	for _, f := range []string{codexFile, agyFile, piFile, opencodeFile} {
		if body := r.read(f); strings.Contains(body, testBinary) || !strings.Contains(body, moved) {
			t.Errorf("%s still names the old binary:\n%s", f, body)
		}
	}
	if strings.Count(r.read(codexFile), codexBegin) != 1 {
		t.Errorf("codex block duplicated:\n%s", r.read(codexFile))
	}
	if target, _ := os.Readlink(r.path(".local/bin/swarm")); target != moved {
		t.Errorf("link -> %q, want %q", target, moved)
	}
	if !strings.Contains(out, "skill   unchanged") {
		t.Errorf("skills should be unchanged:\n%s", out)
	}
}

func TestForeignSkillKeptUnlessForce(t *testing.T) {
	r := newRig(t)
	r.write(piSkill, "my own notes\n")
	out, _ := r.install(only("pi"))
	if !strings.Contains(out, "pi       skill   left alone ~/"+piSkill+": not written by swarm install (--force replaces it)") {
		t.Errorf("no note:\n%s", out)
	}
	if r.read(piSkill) != "my own notes\n" {
		t.Error("foreign skill overwritten")
	}
	if out, _ := r.uninstall(only("pi")); r.read(piSkill) != "my own notes\n" {
		t.Errorf("uninstall removed a foreign skill:\n%s", out)
	}
	r.install(only("pi"), force)
	if !isOurSkill([]byte(r.read(piSkill))) {
		t.Error("--force did not replace the skill")
	}
}

func TestBadFilesLeftAlone(t *testing.T) {
	r := newRig(t)
	r.write(piFile, "{ not json")
	r.write(agyFile, "[1, 2]\n")
	r.write(opencodeFile, "{\n  \"mcp\": {\n    \"servers\": []\n  }\n}\n")
	unmarked := "model = \"o3\"\n\n[mcp_servers.swarm]\ncommand = \"/elsewhere\"\n"
	r.write(codexFile, unmarked)
	out, ok := r.install(only("codex", "agy", "pi", "opencode"))
	if !ok {
		t.Errorf("leaving a file alone is not a failure:\n%s", out)
	}
	for _, want := range []string{
		"codex    mcp     left alone ~/.codex/config.toml: it already has an unmarked [mcp_servers.swarm]",
		"agy      mcp     left alone ~/.gemini/config/mcp_config.json: the top level is not a JSON object",
		"pi       mcp     left alone ~/.pi/agent/mcp.json: does not parse as JSON",
		"opencode mcp     left alone ~/.config/opencode/opencode.json: mcp.servers is not a JSON object",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if r.read(piFile) != "{ not json" || r.read(agyFile) != "[1, 2]\n" || r.read(codexFile) != unmarked || r.read(opencodeFile) != "{\n  \"mcp\": {\n    \"servers\": []\n  }\n}\n" {
		t.Error("a file we could not edit was changed")
	}
	r.write(codexFile, "this is = = not toml\n")
	if out, _ := r.install(only("codex")); !strings.Contains(out, "does not parse as TOML") {
		t.Errorf("bad TOML not reported:\n%s", out)
	}
}

// Files with the user's own content come back byte for byte; files we
// created go away.
func TestUninstallRestores(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude")
	r.bins = []string{"claude"}
	r.vars["PATH"] = r.path(".local/bin")
	pi := "{\n  \"mcpServers\": {\n    \"other\": {\n      \"command\": \"x\",\n      \"args\": [\"<&>\"]\n    }\n  },\n  \"theme\": \"dark\"\n}\n"
	agy := "{\n  \"zeta\": 1,\n  \"alpha\": {\"nested\": [1,2]}\n}"
	codex := "model = \"o3\"\n\n[mcp_servers.other]\ncommand = \"x\"\n"
	opencode := "{\n  \"providers\": {\n    \"local\": {}\n  },\n  \"mcp\": {\n    \"servers\": {\n      \"other\": {\n        \"type\": \"local\",\n        \"command\": [\"/opt/other\"]\n      }\n    }\n  }\n}\n"
	r.write(piFile, pi)
	r.write(agyFile, agy)
	r.write(codexFile, codex)
	r.write(opencodeFile, opencode)
	if err := os.Chmod(r.path(piFile), 0o640); err != nil {
		t.Fatal(err)
	}
	r.write(".claude.json", `{"numStartups": 3}`)
	before := snapshot(t, r.home)

	if out, ok := r.install(); !ok {
		t.Fatal(out)
	}
	if fi, _ := os.Stat(r.path(piFile)); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode not kept: %v", fi.Mode())
	}
	if body := r.read(piFile); !strings.HasPrefix(body, pi[:len(pi)-len("\n  },\n  \"theme\": \"dark\"\n}\n")]) {
		t.Errorf("other server not kept in place:\n%s", body)
	}
	golden(t, "pi-merged.json", r.read(piFile))
	golden(t, "agy-merged.json", r.read(agyFile))
	golden(t, "codex-merged.toml", r.read(codexFile))
	golden(t, "opencode-merged.json", r.read(opencodeFile))

	r.calls = nil
	out, ok := r.uninstall()
	if !ok {
		t.Fatal(out)
	}
	golden(t, "uninstall.out", out)
	if want := []string{"claude mcp remove swarm --scope user"}; !slices.Equal(r.calls, want) {
		t.Errorf("calls = %q, want %q", r.calls, want)
	}
	after := snapshot(t, r.home)
	// The fake claude rewrites its file; the installer's own files must match.
	delete(before, ".claude.json")
	delete(after, ".claude.json")
	for _, d := range []string{".local/", ".local/bin/"} {
		delete(after, d) // the link's directory stays
	}
	if !mapsEqual(before, after) {
		for k, v := range after {
			if before[k] != v {
				t.Errorf("%s: after uninstall\n%q\nbefore install\n%q", k, v, before[k])
			}
		}
		for k := range before {
			if _, ok := after[k]; !ok {
				t.Errorf("%s: removed", k)
			}
		}
	}
	// A second uninstall finds nothing to do.
	r.calls = nil
	if out, _ := r.uninstall(); strings.Contains(out, "removed") || len(r.calls) != 0 {
		t.Errorf("second uninstall acted:\n%s%q", out, r.calls)
	}
}

func TestUninstallRemovesCreatedFiles(t *testing.T) {
	r := newRig(t)
	r.install(only("codex", "agy", "pi", "opencode"))
	r.uninstall(only("codex", "agy", "pi", "opencode"))
	for _, f := range []string{codexFile, agyFile, piFile, opencodeFile, codexSkill, filepath.Dir(piSkill), filepath.Dir(opencodeSkill)} {
		if !r.missing(f) {
			t.Errorf("%s left behind", f)
		}
	}
	if r.missing(".pi/agent/skills") {
		t.Error("removed the harness's skills directory")
	}
}

func TestClaudeMissingPrintsCommand(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude")
	out, ok := r.install(only("claude"))
	if !ok {
		t.Fatal(out)
	}
	want := "claude   mcp     claude is not on PATH; run later: " + addCall + "\n"
	if !strings.Contains(out, want) {
		t.Errorf("got:\n%s\nwant line:\n%s", out, want)
	}
	if len(r.calls) != 0 {
		t.Errorf("ran %q", r.calls)
	}
}

func TestDryRun(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude", "codex", "agy", "pi", "opencode")
	r.bins = []string{"claude", "systemctl"}
	r.vars["PATH"] = r.path(".local/bin")
	before := snapshot(t, r.home)
	out, ok := r.install(dry, service)
	if !ok {
		t.Fatal(out)
	}
	golden(t, "dry-run.out", out)
	if len(r.calls) != 0 {
		t.Errorf("dry run ran %q", r.calls)
	}
	if !mapsEqual(before, snapshot(t, r.home)) {
		t.Error("dry run wrote files")
	}
	// And a dry uninstall after a real install.
	r.install(service)
	before = snapshot(t, r.home)
	r.calls = nil
	out, _ = r.uninstall(dry)
	if len(r.calls) != 0 || !mapsEqual(before, snapshot(t, r.home)) {
		t.Errorf("dry uninstall acted: %q", r.calls)
	}
	if !strings.Contains(out, "would remove") {
		t.Errorf("dry uninstall reported nothing:\n%s", out)
	}
}

func TestHarnessLimits(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude", "pi")
	r.bins = []string{"claude"}
	out, ok := r.install(only("codex"))
	if !ok {
		t.Fatal(out)
	}
	if len(r.calls) != 0 || !r.missing(piFile) || !r.missing(claudeSkill) {
		t.Errorf("touched a harness outside --harness: %q", r.calls)
	}
	// Absent, but named: set up anyway.
	if r.missing(codexFile) || r.missing(codexSkill) {
		t.Errorf("--harness codex did not set it up:\n%s", out)
	}
	if strings.Contains(out, "not found") {
		t.Errorf("harnesses outside --harness should be silent:\n%s", out)
	}
	// Present by CLI alone.
	r2 := newRig(t)
	r2.bins = []string{"pi"}
	if out, _ := r2.install(); r2.missing(piFile) || !strings.Contains(out, "codex    -       not found (pass --harness codex to set it up anyway)") {
		t.Errorf("presence by CLI:\n%s", out)
	}
}

// Unrelated tools and unmarked user-owned files are left alone by install and
// uninstall.
func TestUnrelatedToolsUntouched(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude")
	r.bins = []string{"claude"}
	r.vars["PATH"] = r.path(".local/bin")
	unrelated := map[string]string{
		piFile:       "{\n  \"mcpServers\": {\n    \"other_tool\": {\n      \"command\": \"/opt/other-mcp\",\n      \"args\": [\"--role\", \"lead\"]\n    }\n  }\n}\n",
		agyFile:      "{\n  \"mcpServers\": {\n    \"other_tool\": {\n      \"command\": \"/opt/other-mcp\"\n    }\n  }\n}\n",
		opencodeFile: "{\n  \"mcp\": {\n    \"servers\": {\n      \"other_tool\": {\n        \"type\": \"local\",\n        \"command\": [\"/opt/other-mcp\"]\n      }\n    }\n  }\n}\n",
		codexFile: "# BEGIN managed-by: other sha256=00\n[mcp_servers.other_tool]\ncommand = \"/opt/other-mcp\"\n" +
			"# END managed-by: other sha256=00\n",
		".claude/skills/other-skill/SKILL.md": "---\nname: other-skill\n---\nuser skill\n",
		".local/bin/swarm":                    "#!/bin/sh\n# user binary\n",
		".config/systemd/user/swarm.service":  "[Service]\n",
	}
	for f, body := range unrelated {
		r.write(f, body)
	}
	r.install(service)
	r.uninstall(service)
	for f, body := range unrelated {
		if got := r.read(f); got != body {
			t.Errorf("%s changed:\n%s", f, got)
		}
	}
}

func TestService(t *testing.T) {
	r := newRig(t)
	r.bins = []string{"systemctl"}
	unit := ".config/systemd/user/swarm.service"

	// Without --service nothing happens, not even to an existing unit.
	r.install()
	if !r.missing(unit) || len(r.calls) != 0 {
		t.Fatalf("service touched without --service: %q", r.calls)
	}
	out, ok := r.install(service)
	if !ok {
		t.Fatal(out)
	}
	golden(t, "service.unit", r.read(unit))
	want := []string{"systemctl --user daemon-reload", "systemctl --user enable --now swarm.service"}
	if !slices.Equal(r.calls, want) {
		t.Errorf("calls = %q, want %q", r.calls, want)
	}
	r.calls = nil
	if out, _ := r.install(service); !strings.Contains(out, "service unchanged") {
		t.Errorf("second --service install:\n%s", out)
	}
	if want := []string{"systemctl --user is-enabled --quiet swarm.service"}; !slices.Equal(r.calls, want) {
		t.Errorf("calls = %q, want %q", r.calls, want)
	}
	// Our marked unit is removed even without --service.
	r.calls = nil
	if out, ok := r.uninstall(); !ok || !r.missing(unit) {
		t.Fatalf("unit not removed:\n%s", out)
	}
	want = []string{"systemctl --user disable --now swarm.service", "systemctl --user daemon-reload"}
	if !slices.Equal(r.calls, want) {
		t.Errorf("calls = %q, want %q", r.calls, want)
	}
	// A unit we did not write is left alone.
	r.write(unit, "[Service]\nExecStart=/mine\n")
	r.calls = nil
	r.install(service)
	r.uninstall(service)
	if r.read(unit) != "[Service]\nExecStart=/mine\n" || len(r.calls) != 0 {
		t.Errorf("foreign unit touched: %q", r.calls)
	}
}

// TestNodeService: `node join` installs the node's unit and restarts it
// every time, since the configuration it reads has just changed; `node
// leave` removes it, and neither touches a unit it did not write.
func TestNodeService(t *testing.T) {
	r := newRig(t)
	r.bins = []string{"systemctl"}
	unit := ".config/systemd/user/swarm-node.service"
	node := func(remove bool) string {
		var out bytes.Buffer
		o := r.opts()
		o.Out = &out
		if !NodeService(context.Background(), o, remove) {
			t.Fatalf("failed:\n%s", out.String())
		}
		return out.String()
	}
	node(false)
	golden(t, "node.unit", r.read(unit))
	want := []string{"systemctl --user daemon-reload", "systemctl --user enable swarm-node.service",
		"systemctl --user restart swarm-node.service"}
	if !slices.Equal(r.calls, want) {
		t.Errorf("calls = %q, want %q", r.calls, want)
	}
	r.calls = nil
	if out := node(false); !strings.Contains(out, "restarted swarm-node.service") {
		t.Errorf("second join:\n%s", out)
	}
	want = []string{"systemctl --user is-enabled --quiet swarm-node.service", "systemctl --user restart swarm-node.service"}
	if !slices.Equal(r.calls, want) {
		t.Errorf("calls = %q, want %q", r.calls, want)
	}
	r.calls = nil
	node(true)
	want = []string{"systemctl --user disable --now swarm-node.service", "systemctl --user daemon-reload"}
	if !r.missing(unit) || !slices.Equal(r.calls, want) {
		t.Errorf("calls = %q, want %q", r.calls, want)
	}
	if out := node(true); !strings.Contains(out, "absent ~/.config/systemd/user/swarm-node.service") {
		t.Errorf("leave twice:\n%s", out)
	}
	r.write(unit, "[Service]\nExecStart=/mine\n")
	r.calls = nil
	node(false)
	if out := node(true); !strings.Contains(out, "not written by swarm node join") || len(r.calls) != 0 {
		t.Errorf("foreign unit touched: %q\n%s", r.calls, out)
	}
}

func TestServiceFailureExits1(t *testing.T) {
	r := newRig(t) // no systemctl on PATH
	if out, ok := r.install(service); ok || !strings.Contains(out, "failed: systemctl is not on PATH") {
		t.Errorf("ok=%v\n%s", ok, out)
	}
}

func TestEnvRelocatesHarnessDirs(t *testing.T) {
	r := newRig(t)
	r.bins = []string{"claude", "systemctl"}
	r.vars["CLAUDE_CONFIG_DIR"] = r.path("alt/claude")
	r.vars["CODEX_HOME"] = r.path("alt/codex")
	r.vars["PI_CODING_AGENT_DIR"] = r.path("alt/pi")
	r.vars["OPENCODE_CONFIG_DIR"] = r.path("alt/opencode")
	r.vars["XDG_CONFIG_HOME"] = r.path("alt/config")
	for _, d := range []string{"alt/claude", "alt/codex", "alt/pi", "alt/opencode"} {
		r.mkdir(d)
	}
	if out, ok := r.install(service); !ok {
		t.Fatal(out)
	}
	for _, f := range []string{"alt/claude/skills/swarm/SKILL.md", "alt/codex/config.toml", "alt/codex/skills/swarm/SKILL.md",
		"alt/pi/mcp.json", "alt/pi/skills/swarm/SKILL.md", "alt/opencode/opencode.json", "alt/opencode/skills/swarm/SKILL.md",
		"alt/config/systemd/user/swarm.service", "alt/claude/.claude.json"} {
		if r.missing(f) {
			t.Errorf("%s not written", f)
		}
	}
	// XDG_CONFIG_HOME alone relocates opencode when OPENCODE_CONFIG_DIR is unset.
	r2 := newRig(t)
	r2.vars["XDG_CONFIG_HOME"] = r2.path("xdg")
	r2.mkdir("xdg/opencode")
	if out, ok := r2.install(only("opencode")); !ok {
		t.Fatal(out)
	}
	if r2.missing("xdg/opencode/opencode.json") || !r2.missing(".config") {
		t.Errorf("XDG_CONFIG_HOME did not relocate opencode")
	}
	for _, f := range []string{".claude", ".codex", ".pi", ".config", ".claude.json"} {
		if !r.missing(f) {
			t.Errorf("%s written despite the override", f)
		}
	}
	if !slices.Contains(r.envs[0], "CLAUDE_CONFIG_DIR="+r.path("alt/claude")) {
		t.Errorf("claude env = %q", r.envs[0])
	}
}

// The package must read the environment only through Options.Getenv. This
// machine's real CLAUDE_CONFIG_DIR points at a live profile.
func TestIgnoresProcessEnvironment(t *testing.T) {
	leak := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		dir := filepath.Join(leak, k)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(k, dir)
	}
	t.Setenv("HOME", filepath.Join(leak, "HOME"))
	t.Setenv("PATH", filepath.Join(leak, "PATH"))
	r := newRig(t)
	r.bins = []string{"claude", "systemctl"}
	o := func(o *Options) { o.Getenv = func(string) string { return "" } }
	if out, ok := r.install(o, only(Harnesses...), service); !ok {
		t.Fatal(out)
	}
	got := snapshot(t, leak)
	if len(got) != 6 { // the root and the five empty directories
		t.Errorf("wrote outside the injected home: %v", got)
	}
	if r.missing(claudeSkill) || r.missing(".config/systemd/user/swarm.service") {
		t.Error("did not write under the injected home")
	}
}

func TestLink(t *testing.T) {
	link := ".local/bin/swarm"
	t.Run("made when only ~/.local/bin is on PATH", func(t *testing.T) {
		r := newRig(t)
		r.vars["PATH"] = "/usr/bin:" + r.path(".local/bin")
		out, _ := r.install()
		if target, _ := os.Readlink(r.path(link)); target != testBinary {
			t.Errorf("link -> %q\n%s", target, out)
		}
		r.uninstall()
		if !r.missing(link) {
			t.Error("uninstall kept the link")
		}
	})
	t.Run("skipped when the binary is on PATH", func(t *testing.T) {
		r := newRig(t)
		r.vars["PATH"] = filepath.Dir(testBinary) + ":" + r.path(".local/bin")
		out, _ := r.install()
		if !r.missing(link) || strings.Contains(out, "PATH") {
			t.Errorf("linked anyway:\n%s", out)
		}
	})
	t.Run("advice when neither is on PATH", func(t *testing.T) {
		r := newRig(t)
		r.vars["PATH"] = "/usr/bin"
		out, _ := r.install()
		if !strings.Contains(out, "bin      path    /opt/sw/bin is not on PATH") || !r.missing(link) {
			t.Errorf("got:\n%s", out)
		}
	})
	t.Run("a file of the user's is kept", func(t *testing.T) {
		r := newRig(t)
		r.vars["PATH"] = r.path(".local/bin")
		r.write(link, "#!/bin/sh\n")
		out, _ := r.install()
		r.uninstall()
		if r.read(link) != "#!/bin/sh\n" || !strings.Contains(out, "left alone") {
			t.Errorf("got:\n%s", out)
		}
	})
}

func TestCustomMCPEntryProtectedUnlessForce(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude", "agy", "pi", "opencode")
	r.bins = []string{"claude"}
	customJSON := `{"mcpServers":{"swarm":{"command":"/opt/custom-mcp","args":["serve"]}}}`
	customOpenCode := `{"mcp":{"servers":{"swarm":{"type":"local","command":["/opt/custom-mcp","serve"]}}}}`
	r.write(".claude.json", customJSON)
	r.write(agyFile, customJSON)
	r.write(piFile, customJSON)
	r.write(opencodeFile, customOpenCode)

	out, ok := r.install(only("claude", "agy", "pi", "opencode"))
	if !ok {
		t.Fatalf("install failed:\n%s", out)
	}
	for _, h := range []string{"claude", "agy", "pi", "opencode"} {
		if !strings.Contains(out, h) || !strings.Contains(out, "left alone") {
			t.Errorf("expected %s custom entry left alone:\n%s", h, out)
		}
	}
	if r.read(piFile) != customJSON || r.read(agyFile) != customJSON || r.read(opencodeFile) != customOpenCode || len(r.calls) != 0 {
		t.Fatalf("custom MCP entry overwritten without --force; calls=%q", r.calls)
	}

	// Uninstall without --force also leaves custom entries alone.
	if out, ok := r.uninstall(only("claude", "agy", "pi", "opencode")); !ok {
		t.Fatalf("uninstall failed:\n%s", out)
	}
	if r.read(piFile) != customJSON || r.read(agyFile) != customJSON || r.read(opencodeFile) != customOpenCode || len(r.calls) != 0 {
		t.Fatalf("custom MCP entry removed without --force; calls=%q", r.calls)
	}

	// Install with --force replaces them.
	if out, ok := r.install(only("claude", "agy", "pi", "opencode"), force); !ok {
		t.Fatalf("force install failed:\n%s", out)
	}
	for _, f := range []string{agyFile, piFile, opencodeFile} {
		if !strings.Contains(r.read(f), testBinary) {
			t.Errorf("%s not replaced under --force:\n%s", f, r.read(f))
		}
	}
	if !slices.Contains(r.calls, addCall) {
		t.Errorf("claude not replaced under --force: %q", r.calls)
	}

	// Re-write custom entry and verify uninstall --force removes it.
	r.calls = nil
	r.write(piFile, customJSON)
	if out, ok := r.uninstall(only("pi"), force); !ok {
		t.Fatalf("force uninstall failed:\n%s", out)
	}
	if !r.missing(piFile) {
		t.Errorf("pi custom file not removed under --force:\n%s", r.read(piFile))
	}
}

func TestClaudeProjectScopeDoesNotBreakUserScope(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude")
	r.bins = []string{"claude"}
	// User-scope .claude.json has no swarm entry (e.g. a project .mcp.json exists
	// outside user scope); installer reads .claude.json and calls `add` directly
	// without running `claude mcp get` or `claude mcp remove --scope user`.
	r.write(".claude.json", `{"mcpServers":{}}`)
	out, ok := r.install(only("claude"))
	if !ok {
		t.Fatalf("install failed:\n%s", out)
	}
	if want := []string{addCall}; !slices.Equal(r.calls, want) {
		t.Errorf("calls = %q, want %q", r.calls, want)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}
