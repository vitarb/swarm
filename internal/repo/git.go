package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// Every commit swarm creates carries this identity and date, so the same tree
// and parents give the same commit hash on any machine.
const (
	identName  = "swarm"
	identEmail = "swarm@local"
	identDate  = "0 +0000" // raw format: seconds since the epoch and zone
)

// gitConfig is passed with -c on every invocation. It overrides whatever the
// repository's own config says about hooks, filters, line endings and
// background work; system and global config are never read at all.
var gitConfig = []string{
	"core.hooksPath=/dev/null",
	"core.fsmonitor=false",
	"core.autocrlf=false",
	"core.attributesFile=/dev/null",
	"commit.gpgSign=false",
	"gc.auto=0",
	"maintenance.auto=false",
}

// gitEnv is the environment of every git process: the caller's environment
// without GIT_* variables (GIT_DIR, GIT_INDEX_FILE, GIT_CONFIG_PARAMETERS...)
// and without locale, plus the fixed identity. HOME stays; what it could
// still contribute (ignore and attributes files) is pinned by gitConfig or
// by the command.
func gitEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "LC_") || k == "LANG" || k == "LANGUAGE" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_AUTHOR_NAME="+identName,
		"GIT_AUTHOR_EMAIL="+identEmail,
		"GIT_AUTHOR_DATE=@"+identDate,
		"GIT_COMMITTER_NAME="+identName,
		"GIT_COMMITTER_EMAIL="+identEmail,
		"GIT_COMMITTER_DATE=@"+identDate,
	)
	return append(env, extra...)
}

// userEnv is the environment for reading a user's checkout the way their
// own `git status` would: their global and system config (and so their
// core.excludesFile) apply. Only variables that would point git at another
// repository, index or object store are dropped, and optional index writes
// are off.
func userEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") && !strings.HasPrefix(k, "GIT_CONFIG") ||
			strings.HasPrefix(k, "LC_") || k == "LANG" || k == "LANGUAGE" {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
}

// gitCmd describes one git invocation.
type gitCmd struct {
	gitDir string   // --git-dir; empty with chdir for commands inside a checkout
	chdir  string   // -C
	config []string // extra -c settings
	env    []string // extra environment
	user   bool     // the user's environment and config (userEnv), for listing only
	args   []string
	stdin  io.Reader
	stdout io.Writer
}

// GitError is a failed git command with its exit code and stderr.
type GitError struct {
	Args   []string
	Exit   int
	Stderr string
}

func (e *GitError) Error() string {
	return fmt.Sprintf("git %s: exit %d: %s", strings.Join(e.Args, " "), e.Exit, e.Stderr)
}

// exitCode returns the exit code of a failed git command, or -1.
func exitCode(err error) int {
	var ge *GitError
	if errors.As(err, &ge) {
		return ge.Exit
	}
	return -1
}

func (g gitCmd) command(ctx context.Context) *exec.Cmd {
	var argv []string
	if g.gitDir != "" {
		argv = append(argv, "--git-dir="+g.gitDir)
	}
	if g.chdir != "" {
		argv = append(argv, "-C", g.chdir)
	}
	for _, c := range append(append([]string(nil), gitConfig...), g.config...) {
		argv = append(argv, "-c", c)
	}
	cmd := exec.CommandContext(ctx, "git", append(argv, g.args...)...)
	cmd.Env = gitEnv(g.env...)
	if g.user {
		cmd.Env = append(userEnv(), g.env...)
	}
	cmd.Stdin = g.stdin
	cmd.Stdout = g.stdout
	return cmd
}

// run executes the command and turns a failure into a *GitError.
func (g gitCmd) run(ctx context.Context) error {
	cmd := g.command(ctx)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	return g.wrap(cmd.Run(), &stderr)
}

// output runs the command and returns its stdout.
func (g gitCmd) output(ctx context.Context) ([]byte, error) {
	var out bytes.Buffer
	g.stdout = &out
	err := g.run(ctx)
	return out.Bytes(), err
}

func (g gitCmd) wrap(err error, stderr *bytes.Buffer) error {
	if err == nil {
		return nil
	}
	code := -1
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = err.Error()
	}
	return &GitError{Args: g.args, Exit: code, Stderr: msg}
}

// splitZ splits NUL-terminated git output.
func splitZ(b []byte) []string {
	var out []string
	for _, f := range bytes.Split(b, []byte{0}) {
		if len(f) > 0 {
			out = append(out, string(f))
		}
	}
	return out
}
