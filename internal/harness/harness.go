// Package harness discovers the agent CLIs swarm runs (Claude Code, Codex,
// Antigravity, Pi), tells whether their logins are usable, and prepares a
// launch plan for one attempt: argv, environment, extra mounts, a private
// copy of the login written into the attempt's home, and how the prompt
// reaches the CLI.
//
// The sandbox is for resource isolation, not secrecy. What this package
// still guards is correctness: every login copy has its refresh token
// removed, because a worker that refreshed would rotate the host's token and
// race every other worker; and because the copy cannot refresh, the attempt
// is refused or its timeout clamped when the token expires too soon.
package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/stream"
)

// Status is what a cheap probe learns about a harness on this machine.
type Status struct {
	Installed bool   `json:"installed"`
	Ready     bool   `json:"ready"`
	Version   string `json:"version,omitempty"`
	Detail    string `json:"detail,omitempty"`
	// Models are the model selectors this machine's harness advertises, such
	// as "openai/gpt-5" or the wildcard "ollama/*". Empty means the harness
	// does not restrict which models it runs, and any model may be routed
	// to it.
	Models []string `json:"models,omitempty"`
	// DefaultModel is the concrete provider/model Pi uses for an omitted selector.
	DefaultModel string `json:"default_model,omitempty"`
}

// Request is what the node knows about one attempt when it prepares it.
type Request struct {
	// SingleTurn disables worker tools and context hooks for isolated inference.
	SingleTurn bool
	Model      string
	Effort     string
	Timeout    time.Duration // the attempt's wall-clock budget
	Home       string        // host path of the private home, mounted at /worker
	Dir        string        // host path of the attempt directory
	Prompt     string        // host path of the prompt text
	// Binary is node.harness.<name>.binary: the CLI to run instead of the
	// one discovered on PATH; empty means discover.
	Binary string
	// ExtraArgs is node.harness.<name>.extra_args, placed after swarm's own
	// options and before any positional prompt argument.
	ExtraArgs []string
	// ReadPaths are extra read-only mounts outside /workspace (toolchains,
	// caches) for harnesses that allow-list file access per path (AgY).
	ReadPaths []string
	Getenv    func(string) string // host environment; nil means os.Getenv
}

// Bind is one extra mount: a host path made visible inside the sandbox.
type Bind struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	Writable bool   `json:"writable,omitempty"`
}

// Plan is a prepared launch. It is plain data: the node writes it into the
// attempt's job.json and the in-unit supervisor executes it.
type Plan struct {
	Argv []string          `json:"argv"` // as seen inside the sandbox
	Env  map[string]string `json:"env,omitempty"`
	// Binds are extra mounts. A target must not lie under /tmp, /run, /proc
	// or /dev, which the sandbox mounts fresh, unless the runtime applies
	// Binds after those mounts. AgY's bus socket (/run/swarm-agy/bus)
	// relies on exactly that: the runtime must mount Binds last.
	Binds []Bind `json:"binds,omitempty"`
	// Stdin is the host path of a file whose bytes are piped to the CLI's
	// stdin; empty means stdin is /dev/null.
	Stdin string `json:"stdin,omitempty"`
	// LoopbackPorts are host loopback TCP ports forwarded into pasta's
	// namespace (e.g. a local LLM endpoint a Pi provider points at).
	LoopbackPorts []int         `json:"loopback_ports,omitempty"`
	Secrets       []string      `json:"secrets,omitempty"` // values to scrub from all output
	Timeout       time.Duration `json:"timeout"`           // nanoseconds; <= Request.Timeout
	Warnings      []string      `json:"warnings,omitempty"`
}

// ProbeOptions are what a probe needs to know about the host.
type ProbeOptions struct {
	Getenv func(string) string // host environment; nil means os.Getenv
	Binary string              // node.harness.<name>.binary; empty = discover
}

// Adapter integrates one agent CLI.
type Adapter interface {
	Name() string
	// Probe is cheap and makes no network calls. It may run the CLI to read
	// its version (AgY's `agy --version`, cached per binary); it never runs
	// a session.
	Probe(ctx context.Context, o ProbeOptions) Status
	Prepare(ctx context.Context, r Request) (*Plan, error)
	// Driver returns a fresh stream driver for one session.
	Driver() stream.Driver
}

// Names lists the real harnesses.
var Names = []string{"claude", "codex", "agy", "pi"}

// Get returns the adapter for a harness name. "fake" is only offered when
// SWARM_FAKE_HARNESS=1 is in getenv's environment (nil getenv: never).
func Get(name string, getenv func(string) string) (Adapter, bool) {
	switch name {
	case "claude":
		return claude{}, true
	case "codex":
		return codex{}, true
	case "agy":
		return agy{}, true
	case "pi":
		return pi{}, true
	case "fake":
		if getenv != nil && getenv("SWARM_FAKE_HARNESS") == "1" {
			return fake{}, true
		}
	}
	return nil, false
}

func newDriver(name string) stream.Driver {
	d, err := stream.NewDriver(name)
	if err != nil {
		panic(err) // names are fixed in this package
	}
	return d
}

func envOrOS(getenv func(string) string) func(string) string {
	if getenv == nil {
		return os.Getenv
	}
	return getenv
}

func homeDir(getenv func(string) string) string {
	if h := getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// expandHome expands a bare "~" or a leading "~/" to the home directory, as
// a shell would; "~user" forms are left alone.
func expandHome(p string, getenv func(string) string) string {
	if p == "~" {
		return homeDir(getenv)
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return filepath.Join(homeDir(getenv), rest)
	}
	return p
}

// dirFromEnv is an override directory from the environment, else home/def.
func dirFromEnv(getenv func(string) string, key string, def ...string) string {
	if v := getenv(key); v != "" {
		return expandHome(v, getenv)
	}
	return filepath.Join(append([]string{homeDir(getenv)}, def...)...)
}

func xdgStateHome(getenv func(string) string) string {
	return dirFromEnv(getenv, "XDG_STATE_HOME", ".local", "state")
}

// lookPath searches the given PATH for an executable regular file.
func lookPath(name, path string) (string, bool) {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p, true
		}
	}
	return "", false
}

// resolveBinary is the configured binary when there is one, else the
// discovered one.
func resolveBinary(name, configured string, getenv func(string) string, extra ...string) (string, error) {
	if configured == "" {
		return findBinary(name, getenv, extra...)
	}
	p := expandHome(configured, getenv)
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&0o111 == 0 {
		return "", fmt.Errorf("node.harness.%s.binary is %s, which is not an executable file; fix it or leave it empty to find %s on PATH", name, configured, name)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("cannot resolve node.harness.%s.binary %s: %w", name, configured, err)
	}
	return filepath.Abs(real)
}

// findBinary finds an installed CLI on the host PATH plus ~/.local/bin and
// any extra directories, and resolves symlinks to the real file (wrappers
// installed by npm or a native installer are usually symlinks).
func findBinary(name string, getenv func(string) string, extra ...string) (string, error) {
	path := getenv("PATH")
	if path == "" {
		path = "/bin:/usr/bin"
	}
	parts := filepath.SplitList(path)
	for _, d := range append([]string{filepath.Join(homeDir(getenv), ".local", "bin")}, extra...) {
		if !contains(parts, d) {
			parts = append(parts, d)
		}
	}
	p, ok := lookPath(name, strings.Join(parts, string(filepath.ListSeparator)))
	if !ok {
		return "", fmt.Errorf("the %s CLI is not installed; install the official %s CLI and put it on PATH", name, name)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("cannot resolve the %s CLI at %s: %w", name, p, err)
	}
	return filepath.Abs(real)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// isELF reports whether the file starts with the ELF magic.
func isELF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	_, err = f.Read(magic[:])
	return err == nil && string(magic[:]) == "\x7fELF"
}

// packageVersion returns the "version" of the nearest package.json at or
// above dir, up to a node_modules boundary; "" when there is none.
func packageVersion(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if b, err := os.ReadFile(filepath.Join(d, "package.json")); err == nil {
			var pkg struct{ Version string }
			if json.Unmarshal(b, &pkg) == nil {
				return pkg.Version
			}
			return ""
		}
		if filepath.Base(d) == "node_modules" || filepath.Dir(d) == d {
			return ""
		}
	}
}

// readLogin reads a JSON login file. Only the failures a person can act on
// get their own message; this is not a defence against hostile files.
func readLogin(path, who, cli string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no %s login found at %s; sign in with the official %s CLI first "+
			"(logins kept only in an OS keyring, and API-key-only logins, are not supported)", who, path, cli)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the %s login at %s: %w", who, path, err)
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("the %s login at %s is not valid JSON (%v); sign in again with the official %s CLI", who, path, err, cli)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("the %s login at %s must contain a JSON object; sign in again with the official %s CLI", who, path, cli)
	}
	return obj, nil
}

// writePrivateJSON writes v as an ordinary 0600 file, creating its 0700
// directory. It is how a login copy reaches the attempt's home.
func writePrivateJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writePrivateFile(path, b)
}

func writePrivateFile(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil { // an existing file keeps its mode otherwise
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Token lifetime policy: a copied login cannot refresh itself, so it must not
// expire while the CLI is still working.
const (
	ttlMargin = 60 * time.Second  // stop this long before the token expires
	ttlFloor  = 120 * time.Second // shortest attempt worth starting
)

// clampToLogin refuses when the login expires within floor+margin and
// otherwise shortens the requested timeout so the attempt ends a margin
// before expiry, returning a warning when it did. A zero request means no
// budget was given; the login's lifetime is then the budget.
func clampToLogin(expires time.Time, requested time.Duration, who, fix string) (time.Duration, string, error) {
	remaining := time.Until(expires)
	if remaining <= ttlFloor+ttlMargin {
		return 0, "", fmt.Errorf("%s login expires in %d s; %s", who, max(0, int(remaining.Seconds())), fix)
	}
	if requested > 0 && remaining >= requested+ttlMargin {
		return requested, "", nil
	}
	clamped := (remaining - ttlMargin).Truncate(time.Second)
	if requested <= 0 {
		return clamped, "", nil
	}
	return clamped, fmt.Sprintf("%s login expires in %d s; the attempt's timeout was shortened from %s to %s",
		who, int(remaining.Seconds()), requested, clamped), nil
}

// number reads a JSON number.
func number(v any) (float64, bool) {
	f, ok := v.(float64)
	return f, ok
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// unixTime converts seconds (possibly fractional) to a time.
func unixTime(sec float64) time.Time {
	return time.Unix(0, int64(sec*float64(time.Second)))
}

// sandboxShell picks the shell path the CLI should use for its tools. The
// sandbox shows the host's /usr, so a host path is valid inside it.
func sandboxShell() string {
	for _, c := range []string{"/bin/bash", "/usr/bin/bash", "/run/current-system/sw/bin/bash", "/bin/sh"} {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return "/bin/sh"
}
