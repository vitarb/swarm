package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/install"
	"github.com/vitarb/swarm/internal/mcp"
)

// mcpStdin is what `swarm mcp` reads; tests replace it because cli carries
// no stdin.
var mcpStdin io.Reader = os.Stdin

// runMCP serves MCP on stdin/stdout for an agent CLI. stdout carries the
// protocol only, so every diagnostic goes to stderr.
func runMCP(c *cli, args []string) int {
	flags := c.flags("mcp")
	dir := flags.String("dir", "", "the Lead's working directory (default: the current one)")
	session := flags.String("session", "", "session name (default: detected from the environment or the repository)")
	host := flags.String("lead-harness", "", "name of the coding assistant hosting this MCP server")
	if code, ok := c.parse(flags, args); !ok {
		return code
	}
	if *host != "" && !slices.Contains(install.Harnesses, *host) {
		fmt.Fprintf(c.stderr, "swarm mcp: unknown lead harness %q (want %s)\n", *host, strings.Join(install.Harnesses, ", "))
		return exitUsage
	}
	if *dir == "" {
		*dir = c.cwd
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Isolate each MCP process from the plain-terminal cursor when the harness
	// does not expose a conversation/session env var (e.g. AgY, Pi, OpenCode).
	inst := client.DetectInstance(c.env)
	ephemeral := false
	if inst == "" {
		var rnd [6]byte
		_, _ = rand.Read(rnd[:])
		inst = "mcp-" + hex.EncodeToString(rnd[:])
		ephemeral = true
	}
	exe := snapshotMCPExecutable()
	lead := &lazyLead{
		opts: client.Options{
			Dir: *dir, Session: *session, Instance: inst, LeadHarness: *host,
			Getenv: c.env, Version: version, SelfSHA: exe.sha,
			CheckStale: exe.replacementWarning,
			Stderr:     c.stderr, Hints: client.HintsMCP,
		},
		exe:       exe,
		ephemeral: ephemeral,
	}
	defer lead.close()
	err := mcp.Serve(ctx, mcpStdin, c.stdout, mcp.Options{
		Lead: lead, Version: version, Log: slog.New(slog.NewTextHandler(c.stderr, nil)),
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(c.stderr, "swarm mcp:", err)
		return exitError
	}
	return exitOK
}

// lazyLead opens the session on the first tool call. A harness starts every
// registered MCP server with every session, in whatever directory: starting
// must cost nothing and must not fail, so no server is started and no
// repository is looked for until swarm is actually used, and a session that
// cannot be opened is a tool error the Lead can read, tried again on the
// next call.
type sessionKey struct {
	dir     string
	session string
}

type lazyLead struct {
	opts      client.Options
	exe       exeSnapshot
	ephemeral bool
	mu        sync.Mutex
	sessions  map[sessionKey]*client.Session
}

// exeSnapshot records the running MCP process's executable identity at startup
// so long-lived MCP hosts notice immediately when the installed swarm binary
// on disk has been replaced.
type exeSnapshot struct {
	path string
	info os.FileInfo
	sha  string
}

func snapshotMCPExecutable() exeSnapshot {
	exePath, err := os.Executable()
	if err != nil || exePath == "" {
		return exeSnapshot{}
	}
	if resolved, rerr := filepath.EvalSymlinks(exePath); rerr == nil && resolved != "" {
		exePath = resolved
	}
	selfPath := exePath
	if runtime.GOOS == "linux" {
		selfPath = "/proc/self/exe"
	}
	info, _ := os.Stat(selfPath)
	sha := hashFileSHA256(selfPath)
	return exeSnapshot{path: exePath, info: info, sha: sha}
}

func hashFileSHA256(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (e exeSnapshot) replacementWarning() string {
	if e.path == "" {
		return ""
	}
	const msg = "this swarm mcp process is running a replaced binary; restart/reconnect your MCP host session to refresh tools and client logic"
	if runtime.GOOS == "linux" {
		if target, err := os.Readlink("/proc/self/exe"); err == nil && strings.HasSuffix(target, " (deleted)") {
			return msg
		}
	}
	cur, err := os.Stat(e.path)
	if err != nil {
		return ""
	}
	if e.info != nil && !os.SameFile(e.info, cur) {
		return msg
	}
	return ""
}

func (l *lazyLead) keyFor(dir, session string) sessionKey {
	resolvedDir := l.opts.Dir
	if dir != "" {
		if filepath.IsAbs(dir) {
			resolvedDir = filepath.Clean(dir)
		} else {
			resolvedDir = filepath.Join(l.opts.Dir, dir)
		}
	}
	resolvedSess := l.opts.Session
	if session != "" {
		resolvedSess = session
	}
	return sessionKey{dir: resolvedDir, session: resolvedSess}
}

func (l *lazyLead) open(ctx context.Context, dir, session string) (*client.Session, error) {
	key := l.keyFor(dir, session)

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sessions == nil {
		l.sessions = map[sessionKey]*client.Session{}
	}
	if s := l.sessions[key]; s != nil {
		// Re-probe if the directory was not a git repo when cached (for
		// example, swarm_status was called before `git init`), or if its
		// repository marker disappeared.
		stale := false
		if s.RepoRoot() == "" {
			stale = client.RepoRoot(ctx, key.dir) != ""
		} else if _, err := os.Stat(filepath.Join(s.RepoRoot(), ".git")); err != nil {
			stale = client.RepoRoot(ctx, key.dir) != s.RepoRoot()
		}
		if !stale {
			return s, nil
		}
		delete(l.sessions, key)
		s.Close()
	}
	opts := l.opts
	opts.Dir = key.dir
	opts.Session = key.session
	// Never let a stale MCP process whose binary was replaced on disk restart
	// a newer running local server.
	if w := l.exe.replacementWarning(); w != "" {
		opts.NoAutoRestart = true
		if opts.Stderr != nil {
			fmt.Fprintln(opts.Stderr, "swarm mcp: warning:", w)
		}
	}
	s, err := client.Open(ctx, opts)
	if err != nil {
		return nil, err
	}
	l.sessions[key] = s
	return s, nil
}

func (l *lazyLead) close() {
	l.mu.Lock()
	sessions := l.sessions
	l.sessions = nil
	ephemeral := l.ephemeral
	l.mu.Unlock()
	if ephemeral && len(sessions) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		for _, s := range sessions {
			s.CleanupEphemeral(ctx)
		}
	}
	for _, s := range sessions {
		s.Close()
	}
}

func (l *lazyLead) Status(ctx context.Context, r client.StatusRequest) (*client.StatusResult, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Status(ctx, r)
}

func (l *lazyLead) JoinRun(ctx context.Context, r client.JoinRunRequest) (*client.JoinRunResult, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.JoinRun(ctx, r)
}

func (l *lazyLead) Spawn(ctx context.Context, r client.SpawnRequest) (*client.Agent, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Spawn(ctx, r)
}

func (l *lazyLead) SpawnBatch(ctx context.Context, r client.SpawnBatchRequest) (*client.SpawnBatchResult, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.SpawnBatch(ctx, r)
}

func (l *lazyLead) SpawnFlow(ctx context.Context, r client.SpawnFlowRequest) (*client.SpawnFlowResult, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.SpawnFlow(ctx, r)
}

func (l *lazyLead) Wait(ctx context.Context, r client.WaitRequest) (*client.WaitResult, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Wait(ctx, r)
}

func (l *lazyLead) Message(ctx context.Context, r client.MessageRequest) (*client.Message, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Message(ctx, r)
}

func (l *lazyLead) Inspect(ctx context.Context, r client.InspectRequest) (*client.Inspection, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Inspect(ctx, r)
}

func (l *lazyLead) Update(ctx context.Context, r client.UpdateRequest) (*client.Agent, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Update(ctx, r)
}

func (l *lazyLead) Retry(ctx context.Context, r client.RetryRequest) (*client.Agent, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Retry(ctx, r)
}

func (l *lazyLead) Accept(ctx context.Context, r client.AcceptRequest) (*client.Agent, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Accept(ctx, r)
}

func (l *lazyLead) Cancel(ctx context.Context, r client.CancelRequest) (*client.Agent, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Cancel(ctx, r)
}

func (l *lazyLead) Interrupt(ctx context.Context, r client.InterruptRequest) (*client.Agent, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Interrupt(ctx, r)
}

func (l *lazyLead) Apply(ctx context.Context, r client.ApplyRequest) (*client.ApplyResult, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.Apply(ctx, r)
}

func (l *lazyLead) CloseRun(ctx context.Context, r client.CloseRunRequest) (*client.RunInfo, error) {
	s, err := l.open(ctx, r.Dir, r.Session)
	if err != nil {
		return nil, err
	}
	return s.CloseRun(ctx, r)
}
