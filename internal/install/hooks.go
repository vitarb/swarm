package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vitarb/swarm/internal/config"
)

type agyHookCommand struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

type agyHookEntry struct {
	PreInvocation []agyHookCommand `json:"PreInvocation"`
}

type promptSubmitHookCmd struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
}

type promptSubmitMatcher struct {
	Hooks []promptSubmitHookCmd `json:"hooks"`
}

func shellQuoteBin(bin string) string {
	if !strings.ContainsAny(bin, " \t\n'\"\\$`!&|;<>()?*[]") {
		return bin
	}
	return "'" + strings.ReplaceAll(bin, "'", `'\''`) + "'"
}

func (j *job) hook(h, dir string) {
	switch h {
	case "agy":
		j.agyHook(filepath.Join(dir, "hooks.json"))
	case "claude":
		j.matcherHook("claude", filepath.Join(dir, "settings.json"), shellQuoteBin(j.Binary)+" hook claude")
	case "codex":
		j.matcherHook("codex", filepath.Join(dir, "hooks.json"), shellQuoteBin(j.Binary)+" hook codex")
	case "pi":
		j.piHook(filepath.Join(dir, "extensions", config.AppName+"-context.js"))
	}
}

// agyHook manages the top-level "<appName>" key in ~/.gemini/config/hooks.json
// using byte-preserving JSON editing so all other user hooks stay verbatim.
func (j *job) agyHook(path string) {
	old, exists, err := ReadProfile(path)
	if err != nil {
		j.fail("agy", "hook", err)
		return
	}
	if j.remove && !exists {
		j.say("agy", "hook", "absent "+j.short(path))
		return
	}
	doc := old
	if len(bytes.TrimSpace(doc)) == 0 {
		doc = []byte("{}\n")
	}
	entry := agyHookEntry{
		PreInvocation: []agyHookCommand{
			{
				Type:    "command",
				Command: shellQuoteBin(j.Binary) + " hook agy",
				Timeout: 2,
			},
		},
	}
	if !j.Force {
		if _, root, err := objectAt(doc, nil); err == nil {
			if m := root.find(config.AppName); m != nil && !managedAgYHook(doc[m.valStart:m.valEnd], entry.PreInvocation[0].Command) {
				j.skip("agy", "hook", fmt.Sprintf("left alone %s: custom %s hook", j.short(path), config.AppName))
				return
			}
		}
	}
	var updated []byte
	var unchanged bool
	if j.remove {
		updated, unchanged, err = removeServerAt(doc, nil, config.AppName)
	} else {
		updated, unchanged, err = setServerAt(doc, nil, config.AppName, entry)
	}
	var bad badFile
	switch {
	case errors.As(err, &bad):
		j.skip("agy", "hook", fmt.Sprintf("left alone %s: %s", j.short(path), bad.why))
		return
	case err != nil:
		j.fail("agy", "hook", err)
		return
	case unchanged && j.remove:
		j.say("agy", "hook", "absent "+j.short(path))
		return
	case unchanged:
		j.say("agy", "hook", "unchanged "+j.short(path))
		return
	}
	if j.remove && isEmptyObject(updated) {
		updated = nil
	}
	if !j.DryRun {
		if err := writeOrRemove(path, updated, 0o600); err != nil {
			j.fail("agy", "hook", err)
			return
		}
	}
	if j.remove {
		j.did("agy", "hook", "removed", fmt.Sprintf("%s from %s", config.AppName, j.short(path)))
	} else {
		j.did("agy", "hook", "registered", fmt.Sprintf("%s in %s", config.AppName, j.short(path)))
	}
}

func managedAgYHook(raw []byte, want string) bool {
	var e agyHookEntry
	if json.Unmarshal(raw, &e) != nil || len(e.PreInvocation) != 1 || !sameJSON(raw, e) {
		return false
	}
	cmd := e.PreInvocation[0]
	return cmd.Type == "command" && isSwarmHookCommand(cmd.Command, want, "agy")
}

// matcherHook manages our UserPromptSubmit entry inside Claude Code's
// settings.json or Codex's hooks.json without clobbering unrelated keys or
// user hooks. It also migrates legacy SessionStart Swarm entries away, for
// install and uninstall alike, keeping every user SessionStart hook intact.
func (j *job) matcherHook(h, path, command string) {
	old, exists, err := ReadProfile(path)
	if err != nil {
		j.fail(h, "hook", err)
		return
	}
	if j.remove && !exists {
		j.say(h, "hook", "absent "+j.short(path))
		return
	}
	root := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(old)) > 0 {
		if err := json.Unmarshal(old, &root); err != nil || root == nil {
			j.skip(h, "hook", fmt.Sprintf("left alone %s: does not parse as JSON object", j.short(path)))
			return
		}
	}
	hooksObj := map[string]json.RawMessage{}
	if rawHooks, ok := root["hooks"]; ok && len(bytes.TrimSpace(rawHooks)) > 0 {
		if err := json.Unmarshal(rawHooks, &hooksObj); err != nil || hooksObj == nil {
			j.skip(h, "hook", fmt.Sprintf("left alone %s: hooks is not a JSON object", j.short(path)))
			return
		}
	}
	entriesOf := func(event string) ([]json.RawMessage, error) {
		var entries []json.RawMessage
		if raw, ok := hooksObj[event]; ok && len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &entries); err != nil {
				return nil, fmt.Errorf("hooks.%s is not a JSON array", event)
			}
		}
		return entries, nil
	}
	ssEntries, err := entriesOf("SessionStart")
	if err != nil {
		j.skip(h, "hook", fmt.Sprintf("left alone %s: %s", j.short(path), err))
		return
	}
	upsEntries, err := entriesOf("UserPromptSubmit")
	if err != nil {
		j.skip(h, "hook", fmt.Sprintf("left alone %s: %s", j.short(path), err))
		return
	}

	want := promptSubmitHookCmd{Type: "command", Command: command, Timeout: 2}
	wantHandler, _ := json.Marshal(want)
	installed := false
	editEntries := func(entries []json.RawMessage, install bool) (kept []json.RawMessage, changed bool) {
		for _, entry := range entries {
			var group map[string]json.RawMessage
			var handlers []json.RawMessage
			if json.Unmarshal(entry, &group) != nil || json.Unmarshal(group["hooks"], &handlers) != nil {
				kept = append(kept, entry)
				continue
			}
			remaining := make([]json.RawMessage, 0, len(handlers))
			edited := false
			userHandlers := false
			for _, raw := range handlers {
				var hk promptSubmitHookCmd
				if json.Unmarshal(raw, &hk) != nil || hk.Type != "command" || !isSwarmHookCommand(hk.Command, command, h) {
					remaining = append(remaining, raw)
					userHandlers = true
					continue
				}
				if install && !installed {
					remaining = append(remaining, wantHandler)
					installed = true
					// Compare the raw handler, including any obsolete fields.
					var old, next bytes.Buffer
					_ = json.Compact(&old, raw)
					_ = json.Compact(&next, wantHandler)
					edited = edited || !bytes.Equal(old.Bytes(), next.Bytes())
				} else {
					edited = true
				}
			}
			if !userHandlers && len(handlers) > 0 && len(group) == 2 {
				// A matcher on a Swarm-only group is obsolete. Keep other
				// group metadata, and leave mixed groups' matchers alone.
				if _, ok := group["matcher"]; ok {
					delete(group, "matcher")
					edited = true
				}
			}
			if edited {
				changed = true
				if len(remaining) == 0 && len(group) == 1 {
					continue
				}
				group["hooks"], _ = json.Marshal(remaining)
				entry, _ = json.Marshal(group)
			}
			kept = append(kept, entry)
		}
		return kept, changed
	}
	storeEntries := func(event string, kept []json.RawMessage) {
		if len(kept) == 0 {
			delete(hooksObj, event)
			return
		}
		b, _ := json.Marshal(kept)
		hooksObj[event] = b
	}

	ssKept, ssChanged := editEntries(ssEntries, false)
	upsKept, upsChanged := editEntries(upsEntries, !j.remove)

	if j.remove {
		if !ssChanged && !upsChanged {
			j.say(h, "hook", "absent "+j.short(path))
			return
		}
		storeEntries("SessionStart", ssKept)
		storeEntries("UserPromptSubmit", upsKept)
		if len(hooksObj) == 0 {
			delete(root, "hooks")
		} else {
			b, _ := json.Marshal(hooksObj)
			root["hooks"] = b
		}
		var out []byte
		if len(root) > 0 {
			b, err := json.MarshalIndent(root, "", "  ")
			if err != nil {
				j.fail(h, "hook", err)
				return
			}
			out = append(b, '\n')
		}
		if !j.DryRun {
			if err := writeOrRemove(path, out, 0o600); err != nil {
				j.fail(h, "hook", err)
				return
			}
		}
		j.did(h, "hook", "removed", fmt.Sprintf("UserPromptSubmit from %s", j.short(path)))
		return
	}

	if !installed {
		entry, _ := json.Marshal(promptSubmitMatcher{Hooks: []promptSubmitHookCmd{want}})
		upsKept = append(upsKept, entry)
	} else if !ssChanged && !upsChanged {
		j.say(h, "hook", "unchanged "+j.short(path))
		return
	}
	storeEntries("SessionStart", ssKept)
	storeEntries("UserPromptSubmit", upsKept)
	hooksRaw, _ := json.Marshal(hooksObj)
	root["hooks"] = hooksRaw
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		j.fail(h, "hook", err)
		return
	}
	out = append(out, '\n')
	if !j.DryRun {
		if err := writeOrRemove(path, out, 0o600); err != nil {
			j.fail(h, "hook", err)
			return
		}
	}
	note := ""
	if h == "codex" {
		note = " (approve in Codex with /hooks)"
	}
	j.did(h, "hook", "registered", fmt.Sprintf("UserPromptSubmit in %s%s", j.short(path), note))
}

// isSwarmHookCommand accepts the installed command and the legacy
// direct invocation of a binary named swarm, including old absolute paths.
func isSwarmHookCommand(command, installed, harness string) bool {
	command = strings.TrimSpace(command)
	if command == installed {
		return true
	}
	bin, ok := strings.CutSuffix(command, " hook "+harness)
	if !ok {
		return false
	}
	path := bin
	if strings.HasPrefix(bin, "'") && strings.HasSuffix(bin, "'") && len(bin) > 1 {
		path = strings.ReplaceAll(bin[1:len(bin)-1], `'\''`, "'")
	}
	return (path == config.AppName || filepath.IsAbs(path) && filepath.Base(path) == config.AppName) &&
		bin == shellQuoteBin(path)
}

var piHookMarker = fmt.Sprintf("// written by `%s install`; `%s uninstall` removes it", config.AppName, config.AppName)

func renderPiContextExtension(binary string) string {
	binJSON, _ := json.Marshal(binary)
	return fmt.Sprintf(`%s
import { execFileSync } from "node:child_process";

const SWARM_BIN = %s;

export default function (pi) {
  let lastFP = "";
  let hadRepoRun = false;
  pi.on("session_start", () => {
    lastFP = "";
    hadRepoRun = false;
  });
  pi.on("before_agent_start", (event, ctx) => {
    const cwd = ctx?.cwd || event?.systemPromptOptions?.cwd || process.cwd();
    let probe;
    try {
      const out = execFileSync(SWARM_BIN, ["context", "--dir", cwd, "--json"], {
        encoding: "utf8",
        timeout: 500,
        stdio: ["ignore", "pipe", "ignore"],
      });
      probe = JSON.parse(out);
    } catch {
      return;
    }
    if (!probe || !probe.available) return;
    const fp = probe.fingerprint || "";
    if (fp === lastFP) return; // unchanged low-churn state: say nothing
    const prevHadRepoRun = hadRepoRun;
    lastFP = fp;
    hadRepoRun = Array.isArray(probe.repo_runs) && probe.repo_runs.length > 0;
    let msg = probe.text || "";
    if (prevHadRepoRun && !hadRepoRun) {
      msg = "Swarm update: active Swarm run on this repo has closed (repo is now idle).";
    }
    if (!msg) return;
    return {
      message: {
        customType: "swarm-context",
        content: msg,
        display: true,
      },
    };
  });
}
`, piHookMarker, string(binJSON))
}

func isOurPiHook(data []byte) bool {
	return strings.Contains(string(data), "// written by `"+config.AppName+" install`")
}

func (j *job) piHook(path string) {
	// Clean up any legacy .mjs extension previously written by swarm install
	// (Pi's auto-discovery only loads .js and .ts files). Never touch user files.
	legacy := strings.TrimSuffix(path, ".js") + ".mjs"
	legacyRemoved := false
	if legacy != path {
		if lold, lexists, lerr := ReadProfile(legacy); lerr == nil && lexists && isOurPiHook(lold) {
			if !j.DryRun {
				_ = os.Remove(legacy)
			}
			legacyRemoved = true
		}
	}

	old, exists, err := ReadProfile(path)
	if err != nil {
		j.fail("pi", "hook", err)
		return
	}
	ours := exists && isOurPiHook(old)
	if j.remove {
		switch {
		case !exists && !legacyRemoved:
			j.say("pi", "hook", "absent "+j.short(path))
		case !exists && legacyRemoved:
			if !j.DryRun {
				os.Remove(filepath.Dir(path))
			}
			j.did("pi", "hook", "removed", j.short(legacy))
		case !ours:
			j.skip("pi", "hook", fmt.Sprintf("left alone %s: not written by %s install", j.short(path), config.AppName))
		default:
			if !j.DryRun {
				if err := os.Remove(path); err != nil {
					j.fail("pi", "hook", err)
					return
				}
				os.Remove(filepath.Dir(path))
			}
			j.did("pi", "hook", "removed", j.short(path))
		}
		return
	}
	want := renderPiContextExtension(j.Binary)
	switch {
	case exists && !ours && !j.Force:
		j.skip("pi", "hook", fmt.Sprintf("left alone %s: not written by %s install (--force replaces it)", j.short(path), config.AppName))
	case exists && string(old) == want:
		j.say("pi", "hook", "unchanged "+j.short(path))
	default:
		if !j.DryRun {
			if err := WriteProfile(path, []byte(want), 0o644); err != nil {
				j.fail("pi", "hook", err)
				return
			}
		}
		j.did("pi", "hook", "wrote", j.short(path))
	}
}
