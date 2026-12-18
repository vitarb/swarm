package install

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func noHooks(o *Options) { o.NoHooks = true }

// TestDiscoveryHooksRoundTrip verifies per-turn discovery hook installation:
//   - Install writes AgY PreInvocation, Claude/Codex UserPromptSubmit, and a
//     Pi before_agent_start extension, preserving unrelated user JSON keys
//     and user SessionStart hooks.
//   - Legacy Swarm SessionStart entries migrate away on install AND uninstall.
//   - Uninstall cleanly removes only Swarm's hook entries.
//   - --no-hooks skips hook installation completely.
//   - Codex approves join_run but never apply_patch.
func TestDiscoveryHooksRoundTrip(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("claude", "codex", "agy", "pi")
	r.bins = []string{"claude"}

	// Seed existing unrelated user config in AgY hooks.json, Claude
	// settings.json, and Codex hooks.json. The Codex file also carries a
	// LEGACY Swarm SessionStart entry that install must migrate away while
	// keeping the user's own SessionStart hook.
	agyUser := "{\n  \"user-lint\": {\n    \"PostToolUse\": [\n      {\"matcher\": \"run_command\", \"hooks\": [{\"type\": \"command\", \"command\": \"./lint.sh\"}]}\n    ]\n  }\n}\n"
	claudeUser := "{\n  \"theme\": \"dark\",\n  \"hooks\": {\n    \"SessionStart\": [\n      {\"matcher\": \"startup\", \"hooks\": [{\"type\": \"command\", \"command\": \"echo user-start\"}]}\n    ],\n    \"Stop\": [\n      {\"hooks\": [{\"type\": \"command\", \"command\": \"echo bye\"}]}\n    ]\n  }\n}\n"
	codexUser := "{\n  \"hooks\": {\n    \"SessionStart\": [\n" +
		"{\"matcher\": \"startup\", \"hooks\": [{\"type\": \"command\", \"command\": \"" + testBinary + " hook codex\"}]},\n" +
		"{\"matcher\": \"startup\", \"hooks\": [{\"type\": \"command\", \"command\": \"echo codex-user\"}]}\n" +
		"    ]\n  }\n}\n"
	r.write(".gemini/config/hooks.json", agyUser)
	r.write(".claude/settings.json", claudeUser)
	r.write(".codex/hooks.json", codexUser)

	// --no-hooks installs MCP + skills without touching any hook files.
	if out, ok := r.install(noHooks); !ok {
		t.Fatalf("install --no-hooks failed:\n%s", out)
	}
	if r.read(".gemini/config/hooks.json") != agyUser {
		t.Fatalf("--no-hooks modified agy hooks.json")
	}
	if _, err := os.Stat(r.path(".pi/agent/extensions/swarm-context.js")); err == nil {
		t.Fatalf("--no-hooks created pi extension")
	}

	// Full install writes all discovery hooks cleanly.
	out, ok := r.install()
	if !ok {
		t.Fatalf("install failed:\n%s", out)
	}
	if !strings.Contains(out, "approve in Codex with /hooks") {
		t.Errorf("codex install missing /hooks note:\n%s", out)
	}

	// Verify AgY hooks.json preserves user-lint verbatim and registers a
	// PreInvocation entry (not a legacy SessionStart one).
	agyGot := r.read(".gemini/config/hooks.json")
	if !strings.Contains(agyGot, `"user-lint"`) || !strings.Contains(agyGot, testBinary+" hook agy") {
		t.Fatalf("agy hooks.json unexpected:\n%s", agyGot)
	}
	var agyDoc struct {
		Swarm struct {
			SessionStart  []map[string]any `json:"SessionStart"`
			PreInvocation []map[string]any `json:"PreInvocation"`
		} `json:"swarm"`
	}
	if err := json.Unmarshal([]byte(agyGot), &agyDoc); err != nil {
		t.Fatalf("agy hooks.json invalid JSON: %v\n%s", err, agyGot)
	}
	if len(agyDoc.Swarm.PreInvocation) != 1 || len(agyDoc.Swarm.SessionStart) != 0 {
		t.Fatalf("agy swarm entry must hold PreInvocation only:\n%s", agyGot)
	}
	if cmd, _ := agyDoc.Swarm.PreInvocation[0]["command"].(string); !strings.Contains(cmd, "hook agy") {
		t.Fatalf("agy PreInvocation command unexpected:\n%s", agyGot)
	}

	// Verify Claude settings.json preserves theme, Stop, and the user's
	// SessionStart, and registers under UserPromptSubmit with no matcher.
	claudeGot := r.read(".claude/settings.json")
	if !strings.Contains(claudeGot, `"theme": "dark"`) || !strings.Contains(claudeGot, "echo user-start") ||
		!strings.Contains(claudeGot, "echo bye") || !strings.Contains(claudeGot, testBinary+" hook claude") {
		t.Fatalf("claude settings.json unexpected:\n%s", claudeGot)
	}
	var claudeDoc struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(claudeGot), &claudeDoc); err != nil {
		t.Fatalf("claude settings.json invalid JSON: %v\n%s", err, claudeGot)
	}
	ups := claudeDoc.Hooks["UserPromptSubmit"]
	if len(ups) != 1 || len(ups[0].Hooks) != 1 || !strings.Contains(ups[0].Hooks[0].Command, "hook claude") {
		t.Fatalf("claude UserPromptSubmit entry unexpected: %s", claudeGot)
	}
	assertNoPromptSubmitMatcher(t, claudeGot)
	userSS := claudeDoc.Hooks["SessionStart"]
	if len(userSS) != 1 || userSS[0].Hooks[0].Command != "echo user-start" {
		t.Fatalf("user SessionStart hook not preserved:\n%s", claudeGot)
	}

	// Verify Codex hooks.json preserves the user's SessionStart hook,
	// migrates the legacy Swarm SessionStart entry, and adds UserPromptSubmit.
	codexGot := r.read(".codex/hooks.json")
	if !strings.Contains(codexGot, "echo codex-user") || !strings.Contains(codexGot, testBinary+" hook codex") {
		t.Fatalf("codex hooks.json unexpected:\n%s", codexGot)
	}
	var codexDoc struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(codexGot), &codexDoc); err != nil {
		t.Fatalf("codex hooks.json invalid JSON: %v\n%s", err, codexGot)
	}
	if ss := codexDoc.Hooks["SessionStart"]; len(ss) != 1 || ss[0].Hooks[0].Command != "echo codex-user" {
		t.Fatalf("codex legacy Swarm SessionStart entry not migrated away (user hook kept?):\n%s", codexGot)
	}
	if ups := codexDoc.Hooks["UserPromptSubmit"]; len(ups) != 1 || !strings.Contains(ups[0].Hooks[0].Command, "hook codex") {
		t.Fatalf("codex UserPromptSubmit entry unexpected:\n%s", codexGot)
	}

	assertNoPromptSubmitMatcher(t, codexGot)

	// Verify Pi extension file uses .js (required by Pi's auto-discovery),
	// tracks fingerprints per session, resets on session_start, and probes
	// via context --json.
	piGot := r.read(".pi/agent/extensions/swarm-context.js")
	if !isOurPiHook([]byte(piGot)) ||
		!strings.Contains(piGot, `"context", "--dir", cwd, "--json"`) ||
		!strings.Contains(piGot, "fingerprint") || !strings.Contains(piGot, `pi.on("session_start"`) ||
		!strings.Contains(piGot, `pi.on("before_agent_start"`) {
		t.Fatalf("pi extension unexpected:\n%s", piGot)
	}

	// Verify Codex env_vars forwards CODEX_THREAD_ID and SWARM_INSTANCE so Codex
	// sessions keep stable member identities instead of ephemeral mcp-<hex> IDs.
	codexToml := r.read(codexFile)
	for _, wantEnv := range []string{`"CODEX_THREAD_ID"`, `"SWARM_INSTANCE"`} {
		if !strings.Contains(codexToml, wantEnv) {
			t.Errorf("codex.toml missing %s in env_vars:\n%s", wantEnv, codexToml)
		}
	}
	// Verify Codex auto-approve covers join_run but never apply_patch.
	if !strings.Contains(codexToml, "[mcp_servers.swarm.tools.join_run]") {
		t.Errorf("codex.toml missing approval for tools.join_run:\n%s", codexToml)
	}
	if strings.Contains(codexToml, "tools.apply_patch") {
		t.Errorf("codex.toml must NOT auto-apply_patch:\n%s", codexToml)
	}
	for _, wantApproved := range []string{"tools.swarm_status", "tools.spawn_flow", "tools.update_agent", "tools.close_run"} {
		if !strings.Contains(codexToml, wantApproved) {
			t.Errorf("codex.toml missing approval for %s:\n%s", wantApproved, codexToml)
		}
	}

	// Reinstalling is a no-op (byte-identical files).
	before := r.read(".codex/hooks.json") + r.read(".claude/settings.json") + r.read(".gemini/config/hooks.json")
	if out, ok := r.install(); !ok {
		t.Fatal(out)
	}
	if after := r.read(".codex/hooks.json") + r.read(".claude/settings.json") + r.read(".gemini/config/hooks.json"); after != before {
		t.Errorf("second install changed hook files")
	}

	// Uninstall removes ONLY swarm's hooks and preserves all unrelated user config!
	if out, ok := r.uninstall(); !ok {
		t.Fatalf("uninstall failed:\n%s", out)
	}
	agyAfter := r.read(".gemini/config/hooks.json")
	if strings.Contains(agyAfter, "hook agy") || !strings.Contains(agyAfter, `"user-lint"`) {
		t.Fatalf("agy hooks.json after uninstall:\n%s", agyAfter)
	}
	claudeAfter := r.read(".claude/settings.json")
	if strings.Contains(claudeAfter, "hook claude") || !strings.Contains(claudeAfter, `"theme": "dark"`) ||
		!strings.Contains(claudeAfter, "echo user-start") || !strings.Contains(claudeAfter, "echo bye") {
		t.Fatalf("claude settings.json after uninstall:\n%s", claudeAfter)
	}
	codexAfter := r.read(".codex/hooks.json")
	if strings.Contains(codexAfter, "hook codex") || !strings.Contains(codexAfter, "echo codex-user") {
		t.Fatalf("codex hooks.json after uninstall:\n%s", codexAfter)
	}
	if _, err := os.Stat(r.path(".pi/agent/extensions/swarm-context.js")); err == nil {
		t.Fatalf("pi extension not removed by uninstall")
	}
}

// TestLegacySessionStartUninstallOnly verifies uninstall strips a legacy
// Swarm SessionStart entry (from an older swarm install) even when no
// UserPromptSubmit entry exists, keeping user hooks and emptying containers.
func TestLegacySessionStartUninstallOnly(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("codex")
	r.bins = []string{"claude"}
	r.write(".codex/hooks.json", "{\n  \"hooks\": {\n    \"SessionStart\": [\n"+
		"{\"matcher\": \"startup\", \"hooks\": [{\"type\": \"command\", \"command\": \""+testBinary+" hook codex\", \"timeout\": 2}]},\n"+
		"{\"matcher\": \"startup\", \"hooks\": [{\"type\": \"command\", \"command\": \"echo keep-me\"}]}\n"+
		"    ]\n  }\n}\n")
	out, ok := r.uninstall(only("codex"))
	if !ok {
		t.Fatalf("uninstall failed:\n%s", out)
	}
	if !strings.Contains(out, "removed UserPromptSubmit from") {
		t.Errorf("uninstall should report the migration:\n%s", out)
	}
	got := r.read(".codex/hooks.json")
	if !strings.Contains(got, "echo keep-me") {
		t.Fatalf("user SessionStart hook lost:\n%s", got)
	}
	if strings.Contains(got, "hook codex") {
		t.Fatalf("legacy Swarm SessionStart entry survived:\n%s", got)
	}

	// A pure-legacy file (no user hooks) collapses away cleanly.
	r.write(".codex/hooks.json", "{\n  \"hooks\": {\n    \"SessionStart\": [\n"+
		"{\"matcher\": \"startup\", \"hooks\": [{\"type\": \"command\", \"command\": \""+testBinary+" hook codex\"}]}\n"+
		"    ]\n  }\n}\n")
	if out, ok := r.uninstall(only("codex")); !ok {
		t.Fatal(out)
	} else if !strings.Contains(out, "removed UserPromptSubmit from") {
		t.Errorf("pure-legacy uninstall silent:\n%s", out)
	}
	if !r.missing(".codex/hooks.json") {
		if got := strings.TrimSpace(r.read(".codex/hooks.json")); got != "{}" {
			t.Fatalf("legacy-only hooks container not collapsed:\n%s", got)
		}
	}
}

// TestPiContextExtensionDeltaTurnsAndLegacyCleanup verifies:
//   - Installing cleans up a legacy swarm-context.mjs written by an older
//     swarm install, without touching an unrelated user-authored .mjs file.
//   - The generated swarm-context.js injects on turn 1, stays silent while
//     the fingerprint is unchanged, re-injects on change, emits a closure
//     notice when the repo run closes, and resets on session_start.
func TestPiContextExtensionDeltaTurnsAndLegacyCleanup(t *testing.T) {
	r := newRig(t)
	r.harnessDirs("pi")

	// Seed a legacy Swarm-written .mjs file; install must replace it with .js.
	r.write(".pi/agent/extensions/swarm-context.mjs", piHookMarker+"\nexport default function () {}\n")
	if out, ok := r.install(); !ok {
		t.Fatalf("install failed:\n%s", out)
	}
	if _, err := os.Stat(r.path(".pi/agent/extensions/swarm-context.mjs")); err == nil {
		t.Fatalf("legacy swarm-context.mjs should have been cleaned up on install")
	}
	if _, err := os.Stat(r.path(".pi/agent/extensions/swarm-context.js")); err != nil {
		t.Fatalf("swarm-context.js not created: %v", err)
	}

	// A user-authored .mjs without our marker must never be deleted.
	r.write(".pi/agent/extensions/swarm-context.mjs", "// user custom file\n")
	if out, ok := r.uninstall(); !ok {
		t.Fatalf("uninstall failed:\n%s", out)
	}
	if got := r.read(".pi/agent/extensions/swarm-context.mjs"); got != "// user custom file\n" {
		t.Fatalf("user-authored .mjs was clobbered: %q", got)
	}

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}
	dir := t.TempDir()
	// Fake swarm that serves a scripted sequence of `context --json` answers.
	fakeSwarm := filepath.Join(dir, "fake-swarm.sh")
	script := "#!/bin/sh\n" +
		"n_file=\"" + filepath.Join(dir, "count") + "\"\n" +
		"n=$(cat \"$n_file\" 2>/dev/null || echo 0)\n" +
		"n=$((n+1))\n" +
		"echo $n > \"$n_file\"\n" +
		"case $n in\n" +
		"1) echo '{\"available\":true,\"fingerprint\":\"fp1\",\"repo_runs\":[{\"id\":\"r1\"}],\"text\":\"CTX-1\"}' ;;\n" +
		"2) echo '{\"available\":true,\"fingerprint\":\"fp1\",\"repo_runs\":[{\"id\":\"r1\"}],\"text\":\"CTX-1\"}' ;;\n" +
		"3) echo '{\"available\":true,\"fingerprint\":\"fp2\",\"repo_runs\":[{\"id\":\"r1\"}],\"text\":\"CTX-2\"}' ;;\n" +
		"4) echo '{\"available\":true,\"fingerprint\":\"cluster\",\"cluster\":[{\"id\":\"other\"}],\"text\":\"other active run\"}' ;;\n" +
		"5) echo '{\"available\":false}' ;;\n" +
		"6) echo '{\"available\":true,\"fingerprint\":\"fp3\",\"repo_runs\":[{\"id\":\"r2\"}],\"text\":\"CTX-3\"}' ;;\n" +
		"esac\n"
	if err := os.WriteFile(fakeSwarm, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	extPath := filepath.Join(dir, "swarm-context.mjs") // Node ESM import requires .mjs or type:module; Pi's jiti loads .js directly
	if err := os.WriteFile(extPath, []byte(renderPiContextExtension(fakeSwarm)), 0o600); err != nil {
		t.Fatal(err)
	}
	testScript := filepath.Join(dir, "run.mjs")
	code := `
import assert from "node:assert/strict";
import init from "./swarm-context.mjs";

const handlers = {};
init({ on(ev, fn) { handlers[ev] = fn; } });
assert.equal(typeof handlers.session_start, "function");
assert.equal(typeof handlers.before_agent_start, "function");

const call = () => handlers.before_agent_start({}, { cwd: process.cwd() });

// Turn 1: run is active -> inject text.
const t1 = call();
assert.equal(t1?.message?.content, "CTX-1");
assert.equal(t1?.message?.customType, "swarm-context");

// Turn 2: same fingerprint -> nothing.
assert.equal(call(), undefined);

// Turn 3: fingerprint changed -> re-inject.
assert.equal(call()?.message?.content, "CTX-2");

// Turn 4: repo run closed -> closure notice.
assert.equal(call()?.message?.content, "Swarm update: active Swarm run on this repo has closed (repo is now idle).");

// Turn 5: server down -> nothing, and no state lost.
assert.equal(call(), undefined);

// session_start (/new, /resume) resets the closure state.
handlers.session_start();

// Turn 6: fresh fingerprint -> inject again.
assert.equal(call()?.message?.content, "CTX-3");
`
	if err := os.WriteFile(testScript, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(nodeBin, testScript).CombinedOutput(); err != nil {
		t.Fatalf("pi context extension node check failed: %v\n%s", err, out)
	}
}

func assertNoPromptSubmitMatcher(t *testing.T, raw string) {
	t.Helper()
	var doc struct {
		Hooks map[string][]map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	for _, group := range doc.Hooks["UserPromptSubmit"] {
		if _, present := group["matcher"]; present {
			t.Fatalf("UserPromptSubmit contains a matcher key: %s", raw)
		}
	}
}

func TestMatcherHookPreservesUserHandlersInMixedGroups(t *testing.T) {
	for harness, path := range map[string]string{"claude": ".claude/settings.json", "codex": ".codex/hooks.json"} {
		t.Run(harness, func(t *testing.T) {
			r := newRig(t)
			r.harnessDirs(harness)
			r.bins = []string{"claude"}
			r.write(path, strings.ReplaceAll(`{
				"hooks": {
					"SessionStart": [{"matcher":"startup","label":"legacy","hooks":[
						{"type":"command","command":"'/old path/swarm' hook HARNESS"},
						{"type":"command","command":"echo legacy-user","custom":42}
					]}],
					"UserPromptSubmit": [{"matcher":"prompt","label":"current","hooks":[
						{"type":"command","command":"swarm hook HARNESS","timeout":99},
						{"type":"command","command":"echo user hook HARNESS"},
						{"type":"command","command":"/opt/other hook HARNESS"}
					]}]
				}
			}`, "HARNESS", harness))
			assertGroups := func(installed bool) {
				t.Helper()
				var doc struct {
					Hooks map[string][]struct {
						Matcher, Label string
						Hooks          []map[string]json.RawMessage
					}
				}
				got := r.read(path)
				if err := json.Unmarshal([]byte(got), &doc); err != nil {
					t.Fatal(err)
				}
				ss, ups := doc.Hooks["SessionStart"], doc.Hooks["UserPromptSubmit"]
				if len(ss) != 1 || ss[0].Matcher != "startup" || ss[0].Label != "legacy" || len(ss[0].Hooks) != 1 ||
					string(ss[0].Hooks[0]["command"]) != `"echo legacy-user"` || string(ss[0].Hooks[0]["custom"]) != "42" {
					t.Fatalf("legacy user group changed: %s", got)
				}
				if len(ups) != 1 || ups[0].Matcher != "prompt" || ups[0].Label != "current" {
					t.Fatalf("current user group changed: %s", got)
				}
				handlers := ups[0].Hooks
				if installed {
					if len(handlers) != 3 || string(handlers[0]["command"]) != `"`+testBinary+" hook "+harness+`"` ||
						string(handlers[0]["timeout"]) != "2" {
						t.Fatalf("current Swarm handler was not updated: %s", got)
					}
					handlers = handlers[1:]
				}
				if len(handlers) != 2 || string(handlers[0]["command"]) != `"echo user hook `+harness+`"` ||
					string(handlers[1]["command"]) != `"/opt/other hook `+harness+`"` {
					t.Fatalf("user handlers changed: %s", got)
				}
			}
			if out, ok := r.install(only(harness)); !ok {
				t.Fatal(out)
			}
			assertGroups(true)
			if out, ok := r.uninstall(only(harness)); !ok {
				t.Fatal(out)
			}
			assertGroups(false)
		})
	}
}
