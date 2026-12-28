package harness

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/stream"
)

// claude is Claude Code with a claude.ai subscription login.
type claude struct{}

func (claude) Name() string          { return "claude" }
func (claude) Driver() stream.Driver { return newDriver("claude") }

const (
	claudeFix = "run `claude` once to refresh it"
	// Refresh on the host when the token has less than this left, and treat
	// a token with more than claudeFresh left as already refreshed by
	// someone else once the lock is ours.
	claudeRefreshBelow = 180 * time.Second
	claudeFresh        = 240 * time.Second
	claudeRefreshLimit = 25 * time.Second
)

// claudeBinary locates the CLI. It returns the host path, the binds that
// make it visible in the sandbox, and argv[0] inside the sandbox.
func claudeBinary(getenv func(string) string, configured string) (exe string, binds []Bind, argv0 string, err error) {
	exe, err = resolveBinary("claude", configured, getenv)
	if err != nil {
		return "", nil, "", err
	}
	if isELF(exe) {
		return exe, []Bind{{Source: exe, Target: "/opt/claude"}}, "/opt/claude", nil
	}
	// System-store wrapper scripts are already visible through /usr or the
	// store mounts, and the scripts they call live next to them.
	for _, p := range []string{"/usr/bin/", "/bin/", "/nix/store/", "/gnu/store/"} {
		if strings.HasPrefix(exe, p) {
			return exe, nil, exe, nil
		}
	}
	// npm install: @anthropic-ai/claude-code/cli.js; bind only the package.
	switch filepath.Ext(exe) {
	case ".js", ".mjs", ".cjs":
		dir := filepath.Dir(exe)
		if st, err := os.Stat(filepath.Join(dir, "package.json")); err == nil && st.Mode().IsRegular() {
			return exe, []Bind{{Source: dir, Target: "/opt/claude-pkg"}}, "/opt/claude-pkg/" + filepath.Base(exe), nil
		}
	}
	return "", nil, "", fmt.Errorf("the Claude Code CLI at %s is not a native binary, a system wrapper or an npm package; reinstall it with the official installer", exe)
}

func claudeVersion(exe string) string {
	// The native installer keeps ~/.local/share/claude/versions/<version>.
	if filepath.Base(filepath.Dir(exe)) == "versions" {
		return filepath.Base(exe)
	}
	if !isELF(exe) {
		return packageVersion(filepath.Dir(exe))
	}
	return ""
}

func claudeConfigDir(getenv func(string) string) string {
	return dirFromEnv(getenv, "CLAUDE_CONFIG_DIR", ".claude")
}

// claudeOAuth reads the login and returns its claudeAiOauth object.
func claudeOAuth(cfgDir string) (map[string]any, error) {
	auth, err := readLogin(filepath.Join(cfgDir, ".credentials.json"), "Claude Code", "claude")
	if err != nil {
		return nil, err
	}
	oauth, _ := auth["claudeAiOauth"].(map[string]any)
	if oauth == nil || str(oauth, "subscriptionType") == "" || str(oauth, "accessToken") == "" {
		return nil, fmt.Errorf("Claude Code needs a claude.ai subscription login (API-key logins are not supported); run `claude` and sign in with your subscription")
	}
	return oauth, nil
}

// claudeExpiry is the token's expiry; expiresAt is in milliseconds.
func claudeExpiry(oauth map[string]any) (time.Time, bool) {
	ms, ok := number(oauth["expiresAt"])
	if !ok {
		return time.Time{}, false
	}
	return unixTime(ms / 1000), true
}

func (claude) Probe(_ context.Context, o ProbeOptions) Status {
	getenv := envOrOS(o.Getenv)
	exe, _, _, err := claudeBinary(getenv, o.Binary)
	if err != nil {
		return Status{Detail: err.Error()}
	}
	st := Status{Installed: true, Version: claudeVersion(exe)}
	oauth, err := claudeOAuth(claudeConfigDir(getenv))
	if err != nil {
		st.Detail = err.Error()
		return st
	}
	exp, ok := claudeExpiry(oauth)
	switch {
	case !ok:
		st.Detail = "the Claude Code login has no token lifetime; " + claudeFix
	case time.Until(exp) > claudeRefreshBelow:
		st.Ready = true
	case str(oauth, "refreshToken") != "":
		st.Ready, st.Detail = true, "the Claude Code token is about to expire; it is refreshed before the next launch"
	default:
		st.Detail = "the Claude Code login has expired; " + claudeFix
	}
	return st
}

func (claude) Prepare(ctx context.Context, r Request) (*Plan, error) {
	getenv := envOrOS(r.Getenv)
	exe, binds, argv0, err := claudeBinary(getenv, r.Binary)
	if err != nil {
		return nil, err
	}
	cfgDir := claudeConfigDir(getenv)
	oauth, err := claudeOAuth(cfgDir)
	if err != nil {
		return nil, err
	}
	exp, hasExp := claudeExpiry(oauth)
	var refreshErr string
	if hasExp && time.Until(exp) <= claudeRefreshBelow && str(oauth, "refreshToken") != "" {
		ok, detail := refreshClaude(ctx, exe, cfgDir, getenv, str(oauth, "accessToken"), str(oauth, "refreshToken"))
		if ok {
			if fresh, err := claudeOAuth(cfgDir); err == nil {
				oauth = fresh
				exp, hasExp = claudeExpiry(oauth)
			}
		} else {
			refreshErr = detail
		}
	}
	if !hasExp {
		return nil, fmt.Errorf("the Claude Code login has no token lifetime; %s", claudeFix)
	}
	timeout, warning, err := clampToLogin(exp, r.Timeout, "Claude Code", claudeFix)
	if err != nil {
		if refreshErr != "" {
			return nil, fmt.Errorf("%w (automatic refresh failed: %s)", err, refreshErr)
		}
		return nil, err
	}

	// The copy keeps the account identity and the access token only.
	scoped := map[string]any{"expiresAt": oauth["expiresAt"], "refreshToken": nil}
	for _, k := range []string{"accessToken", "subscriptionType", "rateLimitTier", "accountUuid", "organizationUuid", "subscriptionTypeSource"} {
		if s, ok := oauth[k].(string); ok {
			scoped[k] = s
		}
	}
	if list, ok := oauth["scopes"].([]any); ok {
		scopes := []string{}
		for _, s := range list {
			if s, ok := s.(string); ok {
				scopes = append(scopes, s)
			}
		}
		scoped["scopes"] = scopes
	}
	if err := writePrivateJSON(filepath.Join(r.Home, ".claude", ".credentials.json"), map[string]any{"claudeAiOauth": scoped}); err != nil {
		return nil, fmt.Errorf("cannot write the Claude Code login copy: %w", err)
	}

	const tools = "Bash,Read,Edit,Write,Glob,Grep"
	argv := []string{
		argv0,
		"--print", "--verbose",
		"--input-format", "text",
		"--output-format", "stream-json",
		"--no-session-persistence",
		"--safe-mode", "--restricted",
		"--no-chrome",
		"--strict-mcp-config",
		"--disable-slash-commands",
		// Directories outside the working directory the agent must reach.
		"--add-dir", "/publish", "--add-dir", "/inputs", "--add-dir", "/inbox",
		"--settings", `{"disableClaudeAiConnectors":true}`,
		"--permission-mode", "dontAsk",
		"--permission-prompts", "none",
		"--tools", tools,
		"--allowedTools", tools,
	}
	if r.Model != "" {
		argv = append(argv, "--model", r.Model)
	}
	if r.Effort != "" {
		argv = append(argv, "--effort", r.Effort)
	}
	argv = append(argv, r.ExtraArgs...) // the prompt arrives on stdin
	plan := &Plan{
		Argv: argv,
		Env: map[string]string{
			"CLAUDE_CONFIG_DIR":                        "/worker/.claude",
			"DISABLE_AUTOUPDATER":                      "1",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
			"SHELL": sandboxShell(),
		},
		Binds:   binds,
		Stdin:   r.Prompt,
		Secrets: []string{str(oauth, "accessToken")},
		Timeout: timeout,
	}
	if warning != "" {
		plan.Warnings = []string{warning}
	}
	return plan, nil
}

// claudeRefreshWaiting is called just before blocking on the refresh lock;
// tests use it to know a Prepare is waiting.
var claudeRefreshWaiting = func() {}

// refreshClaude lets the host's own CLI refresh its token, so the copy we
// hand out starts with a full lifetime. The lock path is kept stable across
// versions, so every installed version serializes on the same lock; the
// login is re-read under the lock because another worker may have just
// refreshed it. It reports whether the login may now be fresh.
func refreshClaude(ctx context.Context, exe, cfgDir string, getenv func(string) string, secrets ...string) (bool, string) {
	lockDir := filepath.Join(xdgStateHome(getenv), "swarm")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return false, err.Error()
	}
	lock, err := os.OpenFile(filepath.Join(lockDir, "claude-refresh.lock"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return false, err.Error()
	}
	defer lock.Close() // releases the flock
	claudeRefreshWaiting()
	if err := flockContext(ctx, lock); err != nil {
		return false, err.Error()
	}
	if oauth, err := claudeOAuth(cfgDir); err == nil {
		if exp, ok := claudeExpiry(oauth); ok && time.Until(exp) > claudeFresh {
			return true, ""
		}
	}
	empty, err := os.MkdirTemp("", "swarm-claude-refresh-")
	if err != nil {
		return false, err.Error()
	}
	defer os.RemoveAll(empty)
	ctx, cancel := context.WithTimeout(ctx, claudeRefreshLimit)
	defer cancel()
	// A one-word request on the cheapest model, with nothing loaded: the
	// point is the CLI's own token refresh on startup.
	cmd := exec.CommandContext(ctx, exe,
		"--print", "--model", "haiku",
		"--no-session-persistence", "--safe-mode", "--restricted", "--no-chrome",
		"--strict-mcp-config", "--disable-slash-commands",
		"--tools", "",
		"--permission-mode", "dontAsk", "--permission-prompts", "none",
		"Reply OK.")
	cmd.Dir = empty
	cmd.Env = claudeRefreshEnv(cfgDir, getenv)
	// Redirect stderr to a private regular file rather than a pipe so an
	// orphaned child cannot hold Run past the deadline while still letting us
	// report bounded refresh failures.
	stderrPath := filepath.Join(empty, "stderr.log")
	if f, err := os.OpenFile(stderrPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err == nil {
		cmd.Stderr = f
		defer f.Close()
	}
	if err := cmd.Run(); err != nil {
		return false, readBoundedStderr(stderrPath, err, secrets...)
	}
	return true, ""
}

func readBoundedStderr(path string, runErr error, secrets ...string) string {
	f, err := os.Open(path)
	if err != nil {
		return runErr.Error()
	}
	defer f.Close()
	raw, _ := io.ReadAll(io.LimitReader(f, 256))
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		return runErr.Error()
	}
	msg = strings.Join(strings.Fields(msg), " ")
	for _, s := range secrets {
		if len(s) >= 8 {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		}
	}
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	return msg
}

func claudeRefreshEnv(cfgDir string, getenv func(string) string) []string {
	var env []string
	for _, k := range []string{
		"PATH", "HOME", "USER", "LANG", "LC_ALL", "TERM",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
	} {
		if v := getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return append(env,
		"CLAUDE_CONFIG_DIR="+cfgDir,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1")
}

// flockContext takes an exclusive flock, giving up when ctx ends.
func flockContext(ctx context.Context, f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
