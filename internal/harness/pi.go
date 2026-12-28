package harness

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/stream"
)

// pi is the Pi coding agent, a Node program run with the host's node.
type pi struct{}

func (pi) Name() string          { return "pi" }
func (pi) Driver() stream.Driver { return newDriver("pi") }

// piPrompt is the prompt's copy in the attempt's home (/worker); Pi reads
// it as `@file`. A file keeps a long prompt out of argv (MAX_ARG_STRLEN).
const piPrompt = ".swarm/prompt.md"

//go:embed assets/pi_worker.mjs
var piWorkerExtension []byte

const piWorkerExtFile = "swarm-worker.mjs"

var (
	piRuntimeRe = regexp.MustCompile(`(?mi)^[ \t]*(?:export[ \t]+)?pi_runtime[ \t]*=[ \t]*(?:"([^"\r\n]+)"|'([^'\r\n]+)'|([^\s#;"']+))`)
	piExecRe    = regexp.MustCompile(`(?m)^[ \t]*exec[ \t]+(?:(?:"[^"\r\n]*\bnode"|'[^'\r\n]*\bnode'|\S*\bnode)[ \t]+)?(?:"([^"\r\n]+)"|'([^'\r\n]+)'|([^\s#;"']+))`)
)

func shebangInterpreter(head []byte) string {
	if !bytes.HasPrefix(head, []byte("#!")) {
		return ""
	}
	line := head[2:]
	if i := bytes.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	fields := strings.Fields(string(line))
	if len(fields) == 0 {
		return ""
	}
	prog := filepath.Base(fields[0])
	if prog != "env" {
		return prog
	}
	for _, f := range fields[1:] {
		if strings.HasPrefix(f, "-") || strings.Contains(f, "=") {
			continue
		}
		return filepath.Base(f)
	}
	return "env"
}

func isNodeShebang(interp string) bool {
	return interp == "node" || interp == "nodejs"
}

func firstNonEmptyMatch(m [][]byte) (raw string, singleQuoted bool) {
	if len(m) >= 4 {
		switch {
		case len(m[1]) > 0:
			return string(m[1]), false
		case len(m[2]) > 0:
			return string(m[2]), true
		case len(m[3]) > 0:
			return string(m[3]), false
		}
	}
	return "", false
}

func expandWrapperTarget(wrapper, raw string, singleQuoted bool, getenv func(string) string) (string, error) {
	expanded := raw
	if !singleQuoted {
		if strings.Contains(raw, "$(") || strings.Contains(raw, "`") {
			return "", fmt.Errorf("the pi wrapper at %s computes its runtime dynamically (%s); set node.harness.pi.binary or PI_RUNTIME_ROOT to Pi's installation directory", wrapper, raw)
		}
		var missing []string
		expanded = os.Expand(raw, func(name string) string {
			v := getenv(name)
			if v == "" && !slices.Contains(missing, name) {
				missing = append(missing, name)
			}
			return v
		})
		if len(missing) > 0 {
			return "", fmt.Errorf("the pi wrapper at %s names a runtime %s that needs unset env var %s; export it or set node.harness.pi.binary or PI_RUNTIME_ROOT to Pi's installation directory",
				wrapper, raw, strings.Join(missing, ", "))
		}
	}
	expanded = expandHome(expanded, getenv)
	if !filepath.IsAbs(expanded) {
		expanded = filepath.Join(filepath.Dir(wrapper), expanded)
	}
	resolved, err := filepath.EvalSymlinks(expanded)
	if err != nil {
		return "", fmt.Errorf("the pi wrapper at %s names a runtime %s that does not exist; reinstall Pi or set node.harness.pi.binary or PI_RUNTIME_ROOT", wrapper, expanded)
	}
	return resolved, nil
}

// piCheckEntry refuses files Node cannot execute (native binaries or non-Node
// wrapper scripts) before they are mounted at /opt/pi.
func piCheckEntry(candidate string) error {
	if isELF(candidate) {
		return fmt.Errorf("the Pi entry point at %s is a native binary, not a Node script; set node.harness.pi.binary or PI_RUNTIME_ROOT to Pi's Node installation", candidate)
	}
	f, err := os.Open(candidate)
	if err != nil {
		return fmt.Errorf("cannot open the Pi entry point at %s: %w", candidate, err)
	}
	head, _ := io.ReadAll(io.LimitReader(f, 512))
	f.Close()
	if interp := shebangInterpreter(head); interp != "" && !isNodeShebang(interp) {
		return fmt.Errorf("the pi executable at %s is a %s wrapper script whose Node entry point could not be resolved; set node.harness.pi.binary or PI_RUNTIME_ROOT to Pi's installation directory", candidate, interp)
	}
	return nil
}

// piMountRoot refuses a runtime root so broad that binding it would expose
// the whole home or the filesystem; a misdetected root, not an attack.
func piMountRoot(root string, getenv func(string) string) (string, error) {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("the Pi runtime directory %s does not exist: %w", root, err)
	}
	home, _ := filepath.EvalSymlinks(homeDir(getenv))
	if resolved == "/" || (home != "" && (resolved == home || isWithin(home, resolved))) {
		return "", fmt.Errorf("the Pi runtime was found at %s, which is too broad to mount; set PI_RUNTIME_ROOT to Pi's own installation directory", resolved)
	}
	return resolved, nil
}

// isWithin reports whether path is inside dir (dir itself excluded).
func isWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../")
}

// piRuntime finds the directory to bind at /opt/pi and the CLI entry point
// inside the sandbox. Only Pi's own package tree is bound, never the
// directory that contains it. A configured binary (the pi wrapper or entry
// script) wins over PI_RUNTIME_ROOT, which wins over PATH.
func piRuntime(getenv func(string) string, configured string) (root, cli string, err error) {
	if env := getenv("PI_RUNTIME_ROOT"); env != "" && configured == "" {
		root, err := piMountRoot(expandHome(env, getenv), getenv)
		if err != nil {
			return "", "", err
		}
		entry, err := filepath.EvalSymlinks(filepath.Join(root, "node_modules", ".bin", "pi"))
		if err != nil {
			return "", "", fmt.Errorf("PI_RUNTIME_ROOT=%s has no node_modules/.bin/pi; point it at Pi's installation directory", root)
		}
		if err := piCheckEntry(entry); err != nil {
			return "", "", err
		}
		return piRelative(root, entry)
	}

	wrapper, err := resolveBinary("pi", configured, getenv)
	if err != nil {
		return "", "", err
	}
	candidate := wrapper
	// Pi's install script or local launcher may be a shell wrapper naming the real runtime.
	if f, err := os.Open(wrapper); err == nil {
		head, _ := io.ReadAll(io.LimitReader(f, 1<<20))
		f.Close()
		if interp := shebangInterpreter(head); interp != "" && !isNodeShebang(interp) {
			if m := piRuntimeRe.FindSubmatch(head); m != nil {
				raw, sq := firstNonEmptyMatch(m)
				if candidate, err = expandWrapperTarget(wrapper, raw, sq, getenv); err != nil {
					return "", "", err
				}
			} else if m := piExecRe.FindSubmatch(head); m != nil {
				raw, sq := firstNonEmptyMatch(m)
				if strings.ContainsAny(raw, "/$~") && !strings.HasPrefix(raw, "-") {
					if candidate, err = expandWrapperTarget(wrapper, raw, sq, getenv); err != nil {
						return "", "", err
					}
				}
			}
		}
	}
	if err := piCheckEntry(candidate); err != nil {
		return "", "", err
	}

	// Inside a node_modules tree: bind the outermost-nearest node_modules.
	parts := strings.Split(candidate, string(filepath.Separator))
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "node_modules" {
			nm, err := piMountRoot(strings.Join(parts[:i+1], string(filepath.Separator)), getenv)
			if err != nil {
				return "", "", err
			}
			return piRelative(nm, candidate)
		}
	}
	// A dedicated directory holding package.json and node_modules.
	home, _ := filepath.EvalSymlinks(homeDir(getenv))
	for dir := filepath.Dir(candidate); dir != "/" && dir != home && dir != "."; dir = filepath.Dir(dir) {
		if isDir(filepath.Join(dir, "node_modules")) && isFile(filepath.Join(dir, "package.json")) {
			safe, err := piMountRoot(dir, getenv)
			if err != nil {
				return "", "", err
			}
			return piRelative(safe, candidate)
		}
	}
	parent, err := piMountRoot(filepath.Dir(candidate), getenv)
	if err != nil {
		return "", "", err
	}
	return parent, "/opt/pi/" + filepath.Base(candidate), nil
}

// piBindTarget preserves a "node_modules" directory name inside the sandbox so
// Node.js ESM bare-specifier resolution (such as dynamic imports of optional
// image-processing packages like photon-node) locates sibling packages cleanly.
func piBindTarget(root string) string {
	if filepath.Base(root) == "node_modules" {
		return "/opt/pi/node_modules"
	}
	return "/opt/pi"
}

func piRelative(root, entry string) (string, string, error) {
	rel, err := filepath.Rel(root, entry)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", "", fmt.Errorf("the Pi entry point %s is outside its runtime directory %s; set PI_RUNTIME_ROOT to Pi's installation directory", entry, root)
	}
	return root, piBindTarget(root) + "/" + filepath.ToSlash(rel), nil
}

func isDir(p string) bool  { st, err := os.Stat(p); return err == nil && st.IsDir() }
func isFile(p string) bool { st, err := os.Stat(p); return err == nil && st.Mode().IsRegular() }

// piNode finds the node binary. It must be a real ELF: version-manager
// shims (volta, mise, asdf) need their whole tree, which is not bound.
func piNode(getenv func(string) string) (bind, argv0 string, err error) {
	node, err := findBinary("node", getenv)
	if err != nil {
		return "", "", fmt.Errorf("Pi needs Node.js; install node and put it on PATH")
	}
	if !isELF(node) {
		return "", "", fmt.Errorf("Pi needs a real node binary, but %s is a shim or script; put the real node directory ahead of volta/mise/asdf shims on PATH", node)
	}
	if filepath.Dir(node) == "/usr/bin" {
		return "", "/usr/bin/node", nil // visible through the sandbox's /usr
	}
	return node, "/opt/pi-node", nil
}

func piAgentDir(getenv func(string) string) string {
	return dirFromEnv(getenv, "PI_CODING_AGENT_DIR", ".pi", "agent")
}

// piSettings reads settings.json leniently: it only supplies defaults.
func piSettings(agentDir string) map[string]any {
	var s map[string]any
	if b, err := os.ReadFile(filepath.Join(agentDir, "settings.json")); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

// piProviderModel splits "provider/model", falling back to the host's
// defaultModel and defaultProvider.
func piProviderModel(model string, settings map[string]any) (provider, id string) {
	chosen := strings.TrimSpace(model)
	if chosen == "" {
		chosen = strings.TrimSpace(str(settings, "defaultModel"))
	}
	if p, m, ok := strings.Cut(chosen, "/"); ok {
		return p, m
	}
	return str(settings, "defaultProvider"), chosen
}

// piSecretKeys name the fields of a non-OAuth auth entry that hold secrets.
var piSecretKeys = map[string]bool{
	"key": true, "apikey": true, "api_key": true, "token": true, "access_token": true,
	"auth_token": true, "secret": true, "client_secret": true, "password": true,
}

// looksSecret skips placeholders such as "none" for local providers, which
// would otherwise be scrubbed from every line of output.
func looksSecret(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || len(s) < 12 {
		return "", false
	}
	switch strings.ToLower(s) {
	case "none", "local", "dummy", "not-needed":
		return "", false
	}
	return s, true
}

// loopbackPort returns the TCP port of rawURL if it points at a host loopback
// HTTP(S) endpoint (127.0.0.1, ::1 or localhost), so pasta can forward only
// that port to a local model server.
func loopbackPort(rawURL string) (int, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return 0, false
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
		return 0, false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return 0, false
		}
		return n, true
	}
	if u.Scheme == "https" {
		return 443, true
	}
	return 80, true
}

// piExpiry reads an OAuth entry's expiry, in milliseconds or seconds.
func piExpiry(entry map[string]any) (time.Time, bool) {
	v, ok := number(entry["expires"])
	if !ok {
		return time.Time{}, false
	}
	if v > 1e12 {
		v /= 1000
	}
	return unixTime(v), true
}

// piAdvertised leaves cloud-only setups unconstrained. With custom providers,
// list their explicit models and include wildcards for usable logins and
// providers without a model list.
func piAdvertised(models, auth map[string]any) []string {
	providers, _ := models["providers"].(map[string]any)
	if len(providers) == 0 {
		return nil
	}
	var out []string
	for name, v := range providers {
		cfg, _ := v.(map[string]any)
		list, _ := cfg["models"].([]any)
		if len(list) == 0 {
			out = append(out, name+"/*")
			continue
		}
		for _, item := range list {
			m, _ := item.(map[string]any)
			if id := str(m, "id"); id != "" {
				out = append(out, name+"/"+id)
			}
		}
	}
	for name, v := range auth {
		entry, _ := v.(map[string]any)
		if str(entry, "type") == "oauth" {
			if exp, ok := piExpiry(entry); !ok || time.Until(exp) <= ttlFloor+ttlMargin {
				continue
			}
		}
		out = append(out, name+"/*")
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func piUsableAuth(auth map[string]any) bool {
	for _, v := range auth {
		entry, _ := v.(map[string]any)
		if str(entry, "type") == "oauth" {
			if exp, ok := piExpiry(entry); !ok || time.Until(exp) <= ttlFloor+ttlMargin {
				continue
			}
		}
		if len(entry) > 0 {
			return true
		}
	}
	return false
}

func (pi) Probe(_ context.Context, o ProbeOptions) Status {
	getenv := envOrOS(o.Getenv)
	root, cli, err := piRuntime(getenv, o.Binary)
	if err != nil {
		return Status{Detail: err.Error()}
	}
	entry := filepath.Join(root, strings.TrimPrefix(cli, piBindTarget(root)+"/"))
	st := Status{Installed: true, Version: packageVersion(filepath.Dir(entry))}
	if _, _, err := piNode(getenv); err != nil {
		st.Detail = err.Error()
		return st
	}
	agentDir := piAgentDir(getenv)
	provider, modelID := piProviderModel("", piSettings(agentDir))
	modelsPath := filepath.Join(agentDir, "models.json")
	authPath := filepath.Join(agentDir, "auth.json")
	models, modelsErr := readLogin(modelsPath, "Pi models", "pi")
	auth, authErr := readLogin(authPath, "Pi", "pi")
	var parseErrs []string
	if modelsErr != nil && isFile(modelsPath) {
		parseErrs = append(parseErrs, modelsErr.Error())
	}
	if authErr != nil && isFile(authPath) {
		parseErrs = append(parseErrs, authErr.Error())
	}
	st.Models = piAdvertised(models, auth)
	providers, _ := models["providers"].(map[string]any)
	anyUsable := len(providers) > 0 || piUsableAuth(auth)

	if provider == "" {
		// Without a default provider the model names it; require at least one usable provider.
		st.Ready = anyUsable
		if !st.Ready {
			if len(parseErrs) > 0 {
				st.Detail = strings.Join(parseErrs, "; ")
			} else if len(auth) > 0 {
				st.Detail = "Pi OAuth login in " + agentDir + " has expired; run `pi` once to refresh it"
			} else {
				st.Detail = "Pi has no provider configured in " + agentDir + "; run `pi` and sign in"
			}
		} else if len(parseErrs) > 0 {
			st.Detail = strings.Join(parseErrs, "; ")
		}
		return st
	}

	defaultReady := providers[provider] != nil
	defaultExpired := false
	if entry, ok := auth[provider].(map[string]any); ok {
		if str(entry, "type") == "oauth" {
			if exp, ok := piExpiry(entry); !ok || time.Until(exp) <= ttlFloor+ttlMargin {
				defaultExpired = true
			} else {
				defaultReady = true
			}
		} else if len(entry) > 0 {
			defaultReady = true
		}
	}
	if defaultReady && !defaultExpired {
		st.Ready = true
		if modelID != "" && !strings.ContainsAny(provider+modelID, "* \t\r\n") {
			st.DefaultModel = provider + "/" + modelID
		}
		if len(parseErrs) > 0 {
			st.Detail = strings.Join(parseErrs, "; ")
		}
		return st
	}
	// If only the default provider's OAuth token expired while another usable
	// provider (for example a local models.json provider) is configured, keep
	// Pi ready and clear DefaultModel with a warning.
	if defaultExpired && anyUsable {
		st.Ready = true
		st.Detail = fmt.Sprintf("Pi's default provider %s login expires in less than 3 minutes (other providers remain usable); pass an explicit provider/model or run `pi` to refresh", provider)
		return st
	}
	if len(parseErrs) > 0 {
		st.Detail = strings.Join(parseErrs, "; ")
	} else if defaultExpired {
		st.Detail = fmt.Sprintf("the Pi login for %s expires in less than 3 minutes; run `pi` once to refresh it", provider)
	} else {
		st.Detail = fmt.Sprintf("Pi's default provider %s is not configured in %s; run `pi` and sign in", provider, agentDir)
	}
	return st
}

func (pi) Prepare(_ context.Context, r Request) (*Plan, error) {
	getenv := envOrOS(r.Getenv)
	root, cli, err := piRuntime(getenv, r.Binary)
	if err != nil {
		return nil, err
	}
	nodeBind, node, err := piNode(getenv)
	if err != nil {
		return nil, err
	}
	agentDir := piAgentDir(getenv)
	provider, modelID := piProviderModel(r.Model, piSettings(agentDir))
	if provider == "" || modelID == "" {
		return nil, fmt.Errorf("the Pi model must be written provider/model-id (got %q), or set defaultProvider and defaultModel in %s",
			r.Model, filepath.Join(agentDir, "settings.json"))
	}
	worker := filepath.Join(r.Home, ".pi")
	plan := &Plan{
		Env: map[string]string{
			"PI_CODING_AGENT_DIR":   "/worker/.pi",
			"PI_SKIP_VERSION_CHECK": "1",
			"PI_TELEMETRY":          "0",
		},
		Binds:   []Bind{{Source: root, Target: piBindTarget(root)}},
		Timeout: r.Timeout,
	}
	if nodeBind != "" {
		plan.Binds = append(plan.Binds, Bind{Source: nodeBind, Target: "/opt/pi-node"})
	}
	settings := map[string]any{
		"defaultProvider":        provider,
		"defaultModel":           modelID,
		"enableInstallTelemetry": false,
		"enableAnalytics":        false,
		"defaultProjectTrust":    "never",
	}
	if r.SingleTurn {
		settings["retry"] = map[string]bool{"enabled": false}
		settings["compaction"] = map[string]bool{"enabled": false}
	}
	if err := writePrivateJSON(filepath.Join(worker, "settings.json"), settings); err != nil {
		return nil, fmt.Errorf("cannot write the Pi settings copy: %w", err)
	}

	// Copies carry the selected provider only.
	found := false
	modelsPath := filepath.Join(agentDir, "models.json")
	if isFile(modelsPath) {
		models, err := readLogin(modelsPath, "Pi models", "pi")
		if err != nil {
			return nil, err
		}
		providers, _ := models["providers"].(map[string]any)
		if cfg, ok := providers[provider]; ok {
			found = true
			if m, ok := cfg.(map[string]any); ok {
				if port, ok := loopbackPort(str(m, "baseUrl")); ok {
					plan.LoopbackPorts = append(plan.LoopbackPorts, port)
				}
				if s, ok := looksSecret(m["apiKey"]); ok {
					plan.Secrets = append(plan.Secrets, s)
				}
				if headers, ok := m["headers"].(map[string]any); ok {
					for _, v := range headers {
						if s, ok := looksSecret(v); ok {
							plan.Secrets = append(plan.Secrets, s)
						}
					}
				}
			}
			if err := writePrivateJSON(filepath.Join(worker, "models.json"), map[string]any{"providers": map[string]any{provider: cfg}}); err != nil {
				return nil, fmt.Errorf("cannot write the Pi models copy: %w", err)
			}
		}
	}

	authPath := filepath.Join(agentDir, "auth.json")
	if isFile(authPath) {
		auth, err := readLogin(authPath, "Pi", "pi")
		if err != nil {
			return nil, err
		}
		if entry, ok := auth[provider].(map[string]any); ok {
			found = true
			scoped := map[string]any{"type": entry["type"]}
			if str(entry, "type") == "oauth" {
				access := str(entry, "access")
				if access == "" {
					return nil, fmt.Errorf("the Pi login for %s has no access token; run `pi auth login %s`", provider, provider)
				}
				who := fmt.Sprintf("Pi (%s)", provider)
				fix := "run `pi` once to refresh it"
				exp, ok := piExpiry(entry)
				if !ok {
					return nil, fmt.Errorf("the %s login has no token lifetime; %s", who, fix)
				}
				timeout, warning, err := clampToLogin(exp, r.Timeout, who, fix)
				if err != nil {
					return nil, err
				}
				plan.Timeout = timeout
				if warning != "" {
					plan.Warnings = append(plan.Warnings, warning)
				}
				scoped["access"] = access
				scoped["refresh"] = ""
				if v, ok := entry["expires"]; ok && v != nil {
					scoped["expires"] = v
				}
				if s, ok := entry["accountId"].(string); ok {
					scoped["accountId"] = s
				}
				plan.Secrets = append(plan.Secrets, access)
			} else {
				for k, v := range entry {
					if strings.Contains(strings.ToLower(k), "refresh") {
						continue
					}
					scoped[k] = v
					if piSecretKeys[strings.ToLower(k)] {
						if s, ok := looksSecret(v); ok {
							plan.Secrets = append(plan.Secrets, s)
						}
					}
				}
			}
			if err := writePrivateJSON(filepath.Join(worker, "auth.json"), map[string]any{provider: scoped}); err != nil {
				return nil, fmt.Errorf("cannot write the Pi login copy: %w", err)
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("Pi provider %q is not configured in %s or %s; sign in with `pi` or add it to models.json", provider, modelsPath, authPath)
	}

	argv := []string{node, cli,
		"--print", "--mode", "json",
		"--no-session",
		"--no-extensions",
		"--no-skills", "--no-mcp", "--no-context-files",
		"--no-themes", "--no-prompt-templates",
		"--no-approve",
		"--agent-dir", "/worker/.pi",
		"--model", provider + "/" + modelID,
	}
	if r.SingleTurn {
		argv = append(argv, "--no-tools")
	} else {
		if err := writePrivateFile(filepath.Join(worker, piWorkerExtFile), piWorkerExtension); err != nil {
			return nil, err
		}
		argv = append(argv, "--extension", "/worker/.pi/"+piWorkerExtFile)
	}
	if r.Effort != "" {
		argv = append(argv, "--thinking", r.Effort)
	}
	prompt, err := os.ReadFile(r.Prompt)
	if err != nil {
		return nil, fmt.Errorf("cannot read the prompt: %w", err)
	}
	if err := writePrivateFile(filepath.Join(r.Home, piPrompt), prompt); err != nil {
		return nil, fmt.Errorf("cannot copy the prompt for Pi: %w", err)
	}
	argv = append(argv, r.ExtraArgs...)
	plan.Argv = append(argv, "--", "@/worker/"+piPrompt)
	return plan, nil
}
