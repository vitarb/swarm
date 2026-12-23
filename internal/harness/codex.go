package harness

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/stream"
)

// codex is the Codex CLI with a file-backed ChatGPT login.
type codex struct{}

func (codex) Name() string          { return "codex" }
func (codex) Driver() stream.Driver { return newDriver("codex") }

const codexFix = "run `codex` once to refresh it"

// codexBinary locates the native Codex binary. The npm package ships a
// codex.js launcher plus a per-platform package holding the real binary;
// only that binary's directory is bound. It returns the host path to bind,
// argv[0] inside the sandbox, and the npm package directory if any.
func codexBinary(getenv func(string) string, configured string) (bind, argv0, pkg string, err error) {
	exe, err := resolveBinary("codex", configured, getenv, filepath.Join(homeDir(getenv), ".npm-global", "bin"))
	if err != nil {
		return "", "", "", err
	}
	if filepath.Base(exe) == "codex.js" {
		arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
		pkg = filepath.Dir(filepath.Dir(exe))
		// Nested (@openai/codex/node_modules/@openai/codex-linux-<arch>) and
		// hoisted (node_modules/@openai/codex-linux-<arch>) npm layouts.
		for _, vendor := range []string{
			filepath.Join(pkg, "node_modules", "@openai", "codex-linux-"+arch, "vendor"),
			filepath.Join(filepath.Dir(pkg), "codex-linux-"+arch, "vendor"),
		} {
			found, _ := filepath.Glob(filepath.Join(vendor, "*", "bin", "codex"))
			if len(found) == 1 {
				if st, err := os.Stat(found[0]); err == nil && st.Mode()&0o111 != 0 {
					return filepath.Dir(filepath.Dir(found[0])), "/opt/codex/bin/codex", pkg, nil
				}
			}
		}
		return "", "", "", fmt.Errorf("the Codex npm package at %s has no native Linux binary; reinstall it with `npm install -g @openai/codex`", pkg)
	}
	if !strings.HasPrefix(filepath.Base(exe), "codex") || !isELF(exe) {
		return "", "", "", fmt.Errorf("the Codex CLI at %s is not the official native Linux binary; install the official Codex CLI", exe)
	}
	return exe, "/opt/codex", "", nil
}

func codexAuthPath(getenv func(string) string) string {
	return filepath.Join(dirFromEnv(getenv, "CODEX_HOME", ".codex"), "auth.json")
}

// codexLogin reads auth.json and returns the login, its tokens and expiry.
func codexLogin(path string) (auth, tokens map[string]any, exp time.Time, err error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil, exp, fmt.Errorf("no Codex login found at %s; sign in with `codex login` using ChatGPT, "+
			"with the file credential store (cli_auth_credentials_store = \"file\"); keyring-only and API-key logins are not supported", path)
	}
	auth, err = readLogin(path, "Codex", "codex")
	if err != nil {
		return nil, nil, exp, err
	}
	tokens, _ = auth["tokens"].(map[string]any)
	if str(auth, "auth_mode") != "chatgpt" || truthy(auth["OPENAI_API_KEY"]) || tokens == nil {
		return nil, nil, exp, fmt.Errorf("Codex needs a ChatGPT subscription login stored in %s (API-key logins are not supported); run `codex login`", path)
	}
	sec, ok := jwtExpiry(str(tokens, "access_token"))
	if !ok {
		return nil, nil, exp, fmt.Errorf("the Codex login at %s has no usable access token lifetime; %s", path, codexFix)
	}
	return auth, tokens, unixTime(sec), nil
}

// jwtExpiry reads the exp claim of a JWT without verifying it.
func jwtExpiry(token string) (float64, bool) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return 0, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return 0, false
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return 0, false
	}
	return number(claims["exp"])
}

// truthy reports whether a JSON value is set: false for null, false, "", 0
// and empty arrays and objects, true for anything else.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

func (codex) Probe(_ context.Context, o ProbeOptions) Status {
	getenv := envOrOS(o.Getenv)
	_, _, pkg, err := codexBinary(getenv, o.Binary)
	if err != nil {
		return Status{Detail: err.Error()}
	}
	st := Status{Installed: true}
	if pkg != "" {
		st.Version = packageVersion(pkg)
	}
	_, _, exp, err := codexLogin(codexAuthPath(getenv))
	switch {
	case err != nil:
		st.Detail = err.Error()
	case time.Until(exp) <= ttlFloor+ttlMargin:
		st.Detail = "the Codex login expires in less than 3 minutes; " + codexFix
	default:
		st.Ready = true
	}
	return st
}

// codexDisabled are Codex features that reach outside the attempt (apps,
// plugins, remote control, browser and computer use) or spend outside
// swarm's budgets (its own sub-agents, image generation).
var codexDisabled = []string{
	"apps", "browser_use", "code_mode", "computer_use", "image_generation",
	"multi_agent", "multi_agent_v2", "plugins", "remote_control",
}

func (codex) Prepare(_ context.Context, r Request) (*Plan, error) {
	getenv := envOrOS(r.Getenv)
	bind, argv0, _, err := codexBinary(getenv, r.Binary)
	if err != nil {
		return nil, err
	}
	auth, tokens, exp, err := codexLogin(codexAuthPath(getenv))
	if err != nil {
		return nil, err
	}
	timeout, warning, err := clampToLogin(exp, r.Timeout, "Codex", codexFix)
	if err != nil {
		return nil, err
	}

	scoped := map[string]any{"refresh_token": ""}
	for _, k := range []string{"access_token", "id_token", "account_id", "login_owner_id"} {
		if s, ok := tokens[k].(string); ok {
			scoped[k] = s
		}
	}
	if prov, ok := tokens["oauth_provenance"].(map[string]any); ok {
		p := map[string]any{}
		for _, k := range []string{"issuer", "client_id"} {
			if s, ok := prov[k].(string); ok {
				p[k] = s
			}
		}
		scoped["oauth_provenance"] = p
	}
	login := map[string]any{"auth_mode": "chatgpt", "OPENAI_API_KEY": nil, "tokens": scoped}
	if s, ok := auth["last_refresh"].(string); ok {
		login["last_refresh"] = s
	}
	if err := writePrivateJSON(filepath.Join(r.Home, ".codex", "auth.json"), login); err != nil {
		return nil, fmt.Errorf("cannot write the Codex login copy: %w", err)
	}
	if err := writeCodexWorkerHooks(r.Home); err != nil {
		return nil, fmt.Errorf("cannot write Codex worker hooks: %w", err)
	}

	argv := []string{argv0, "--no-daemon"}
	for _, f := range codexDisabled {
		argv = append(argv, "--disable", f)
	}
	// The outer sandbox replaces Codex's own, which cannot nest inside it.
	// --dangerously-bypass-hook-trust activates only our staged CODEX_HOME/hooks.json
	// (verified against codex-cli 0.179.0: --ignore-user-config prevents loading
	// untrusted repo-local .codex/hooks.json).
	argv = append(argv, "exec",
		"--dangerously-bypass-approvals-and-sandbox",
		"--dangerously-bypass-hook-trust",
		"--json",
		"--strict-config", "--ignore-user-config", "--ignore-rules",
		"--ephemeral",
		"--skip-git-repo-check",
		"--color", "never")
	if r.Model != "" {
		argv = append(argv, "-m", r.Model)
	}
	if r.Effort != "" {
		q, _ := json.Marshal(r.Effort)
		argv = append(argv, "-c", "model_reasoning_effort="+string(q))
	}
	argv = append(argv,
		"-c", "project_doc_max_bytes=0",
		// Commands Codex runs ignore global, system and XDG git config.
		"-c", `shell_environment_policy.set={GIT_CONFIG_GLOBAL="/dev/null",`+
			`GIT_CONFIG_NOSYSTEM="1",GIT_CONFIG_COUNT="2",`+
			`GIT_CONFIG_KEY_0="core.excludesFile",GIT_CONFIG_VALUE_0="/dev/null",`+
			`GIT_CONFIG_KEY_1="core.attributesFile",GIT_CONFIG_VALUE_1="/dev/null"}`)
	argv = append(argv, r.ExtraArgs...)
	argv = append(argv, "-") // read the prompt from stdin

	var secrets []string
	for _, k := range []string{"access_token", "id_token"} {
		if s := str(tokens, k); s != "" {
			secrets = append(secrets, s)
		}
	}
	plan := &Plan{
		Argv:    argv,
		Env:     map[string]string{"CODEX_HOME": "/worker/.codex"},
		Binds:   []Bind{{Source: bind, Target: "/opt/codex"}},
		Stdin:   r.Prompt,
		Secrets: secrets,
		Timeout: timeout,
	}
	if warning != "" {
		plan.Warnings = []string{warning}
	}
	return plan, nil
}

const codexWorkerSwarmBinary = "/opt/swarm/bin/swarm"

// writeCodexWorkerHooks stages a PostToolUse command hook inside the attempt's
// isolated CODEX_HOME (/worker/.codex/hooks.json). It emits trusted
// soft-deadline and fixed-text unread-inbox notices via additionalContext
// without injecting raw peer text into hook output.
func writeCodexWorkerHooks(home string) error {
	cfgDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return err
	}
	doc := map[string]any{
		"hooks": map[string]any{
			"PostToolUse": []map[string]any{
				{
					"matcher": "Bash",
					"hooks": []map[string]any{
						{
							"type":    "command",
							"command": codexWorkerSwarmBinary + " _worker-hook codex post-tool",
							"timeout": 2,
						},
					},
				},
			},
		},
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cfgDir, "hooks.json"), append(b, '\n'), 0o600)
}
