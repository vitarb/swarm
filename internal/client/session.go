package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
)

// Options say where a session finds its repository, server and state. Every
// field may be left zero.
type Options struct {
	Dir           string         // the Lead's working directory; empty = the current one
	Session       string         // empty = detected from the environment or the repository
	Instance      string         // empty = detected from harness env vars (plain terminal when "")
	LeadHarness   string         // MCP host name, including lead-only hosts. Empty infers it from the environment.
	Config        *config.Config // nil = config.Load for Dir
	API           *api.Client    // nil = from the config, starting the local server when needed
	Authorize     authz.Policy   // optional local policy before applying a patch to this checkout
	Cache         string         // snapshot stores; empty = $XDG_CACHE_HOME/<AppName>/snapshots
	State         string         // session cursors; empty = <state dir>/sessions
	Self          string         // the swarm binary, for starting the server; empty = os.Executable()
	SelfSHA       string         // optional hex SHA-256 of this process's binary (used by long-lived MCP processes)
	NoAutoRestart bool           // do not restart a running local server even if version/protocol differs
	CheckStale    func() string  // optional fast local check reporting if this process's binary was replaced on disk
	Version       string         // this build of swarm; a local server of another release is restarted
	Stderr        io.Writer      // for the one line a restart prints; nil = os.Stderr
	Hints         Hints          // the surface next-step hints are written for; zero = the CLI
	Getenv        func(string) string
	Now           func() time.Time
}

// Session is the Lead's side of swarm. It implements Lead.
//
// In attempt mode (inside an agent's sandbox) the same calls act for the
// calling attempt: its run is fixed, spawned agents are its children, and it
// sees only its own descendants.
type Session struct {
	id           string
	instance     string       // the Lead instance whose cursors this is; "" for a plain terminal
	leadHarness  string       // the host's worker harness, if any
	dir          string       // the working directory
	root         string       // repository root; empty when Dir is not in a repository
	repoKey      string       // canonical cross-worktree/cross-host repo identifier
	checkoutID   string       // canonical <node>:<realpath(root)> for patch receipts
	gitDir       string       // canonical per-worktree git dir for swarm-checkout.lock
	node         model.NodeID // origin of the Lead's checkout
	cfg          *config.Config
	cfgFixed     bool // true when Options.Config was handed in (do not reload from disk)
	getenv       func(string) string
	api          *api.Client
	authorize    authz.Policy
	cache        string
	state        string
	now          func() time.Time
	attempt      *attemptID // non-nil in attempt mode
	me           string     // model.AddrLead, or the calling attempt's task
	hints        Hints
	version      string
	selfSHA      string
	checkStale   func() string
	serverHealth *api.Health
	// byDir: the session is the checkout's (not named), so without a
	// checkout there is nothing to show unless scratch runs exist.
	byDir bool
	// restart starts the local server again when it stopped under a long
	// call; nil when the server is another machine's or was handed in.
	restart   func(context.Context) error
	reviveMu  sync.Mutex
	reviveErr error // the last failed restart

	spawnMu    sync.Mutex // one Spawn at a time: ids are picked from what exists
	cursorMu   sync.Mutex // guards memCursors when s.state == ""
	memCursors cursors

	mu           sync.Mutex
	views        map[model.RunID]*api.RunView
	answers      map[model.Digest]answerSummary // the start of each answer, for Summary
	store        *repo.Store                    // the repository's snapshot store, opened on first use
	scratchStore *repo.Store                    // shared _empty.git store for workspace="none" runs

	server      *os.Process // a server this session started, if any
	autoStarted bool        // true when connect() just started or restarted the local server
}

var _ Lead = (*Session)(nil)

// attemptID is who the session acts as in attempt mode.
type attemptID struct {
	run     model.RunID
	task    model.TaskID
	attempt model.AttemptID
}

// Open starts a session. It needs no setup: the server is found (and on this
// machine started) from the configuration, the session id from the
// environment or the repository.
func Open(ctx context.Context, o Options) (*Session, error) {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if o.Dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		o.Dir = wd
	}
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return nil, err
	}
	s := &Session{
		dir: dir, now: o.Now, getenv: o.Getenv, me: model.AddrLead, hints: o.Hints,
		version: o.Version, selfSHA: o.SelfSHA, checkStale: o.CheckStale, authorize: o.Authorize,
		views: map[model.RunID]*api.RunView{}, answers: map[model.Digest]answerSummary{},
	}
	if a, sock, ok, err := detectAttempt(o.Getenv, o.API != nil); err != nil {
		return nil, err
	} else if ok {
		return s, s.openAttempt(o, a, sock)
	}

	s.root = RepoRoot(ctx, dir)
	if s.cfg = o.Config; s.cfg != nil {
		s.cfgFixed = true
	} else {
		start := dir
		if s.root != "" {
			start = s.root
		}
		if s.cfg, err = config.Load(config.Options{Env: o.Getenv, ProjectFile: config.FindProjectFile(start)}); err != nil {
			return nil, err
		}
	}
	if s.node, err = config.NodeID(s.cfg.Node.Name); err != nil {
		return nil, err
	}
	if s.root != "" {
		s.repoKey = DetectRepoKey(ctx, s.root, s.node)
		s.checkoutID = CheckoutID(s.root, s.node)
		s.gitDir = GitDir(ctx, s.root)
	}
	s.id = o.Session
	s.byDir = s.id == "" && model.NameFrom(o.Getenv("SWARM_SESSION")) == ""
	if s.id == "" {
		s.id = DetectSession(o.Getenv, s.rootOrDir(), s.node)
	} else if !model.ValidName(s.id) {
		return nil, fmt.Errorf("session %q is not a valid name: use lowercase letters, digits, '.', '_' and '-'", s.id)
	}
	if s.cache = o.Cache; s.cache == "" {
		s.cache = cacheDir(o.Getenv)
	}
	s.instance = DetectInstance(o.Getenv)
	if s.instance == "" && o.Instance != "" {
		s.instance = model.NameFrom(o.Instance)
	}
	if o.LeadHarness == "" {
		s.leadHarness = DetectLeadHarness(o.Getenv)
	} else if config.ValidHarness(o.LeadHarness) {
		s.leadHarness = o.LeadHarness
	}
	if s.state = o.State; s.state == "" {
		if sd := config.StateDir(o.Getenv); sd != "" {
			s.state = filepath.Join(sd, "sessions")
		}
	}
	pruneCursors(s.state, s.cursorFile(), time.Now())
	if s.api = o.API; s.api == nil {
		if s.api, s.server, s.autoStarted, s.serverHealth, err = connect(ctx, s.cfg, o); err != nil {
			return nil, err
		}
		if addr := s.cfg.Client.Server; loopback(addr) && !o.NoAutoRestart && o.Getenv("SWARM_NO_AUTOSTART") != "1" {
			s.restart = func(ctx context.Context) error {
				probe, err := api.New(addr, "", api.WithTimeout(5*time.Second))
				if err != nil {
					return err
				}
				_, _, err = startServer(ctx, s.currentConfig(), o.Getenv, o.Self, probe)
				return err
			}
		}
	}
	return s, nil
}

// ID is the session id: the label every run of this session carries.
func (s *Session) ID() string { return s.id }

// LeadHarness returns the initiating harness as a worker preference. Unknown
// and lead-only hosts, such as OpenCode, have no worker preference.
func (s *Session) LeadHarness() string { return s.leadHarness }

// RepoKey is the canonical cross-worktree repository key, or "" outside git.
func (s *Session) RepoKey() string { return s.repoKey }

// CheckoutID is the canonical "<node>:<realpath(root)>" checkout key, or "".
func (s *Session) CheckoutID() string { return s.checkoutID }

// NodeID identifies this machine using the same name as the local worker.
func (s *Session) NodeID() model.NodeID { return s.node }

// API is the client the session talks through.
func (s *Session) API() *api.Client { return s.api }

// Close releases the session. Agents keep running: nothing about them is
// tied to this process.
func (s *Session) Close() error { return nil }

func (s *Session) rootOrDir() string {
	if s.root != "" {
		return s.root
	}
	return s.dir
}

// RepoRoot returns the git repository root detected when this session opened,
// or "" if Dir was outside a git repository.
func (s *Session) RepoRoot() string { return s.root }

// waitEmbeddedNode reports whether this session just auto-started a local
// server that runs an embedded node, so first-run worker resolution should
// wait bounded by startWait while that embedded node registers.
func (s *Session) waitEmbeddedNode() bool {
	if !s.autoStarted {
		return false
	}
	cfg := s.currentConfig()
	return cfg == nil || cfg.Server.Node
}

// currentConfig returns the last loaded config safely under s.mu.
func (s *Session) currentConfig() *config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// effectiveConfig returns the current config, reloading machine+project files
// for long-lived sessions (like swarm mcp) unless a fixed Config was handed in.
func (s *Session) effectiveConfig() (*config.Config, error) {
	if s.cfgFixed || s.attempt != nil {
		return s.currentConfig(), nil
	}
	cfg, err := config.Load(config.Options{
		Env:         s.getenv,
		ProjectFile: config.FindProjectFile(s.rootOrDir()),
	})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	return cfg, nil
}

// cacheDir is $XDG_CACHE_HOME/<AppName>/snapshots, else ~/.cache/...
func cacheDir(getenv func(string) string) string {
	base := getenv("XDG_CACHE_HOME")
	if base == "" {
		home := getenv("HOME")
		if home == "" {
			return ""
		}
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, config.AppName, "snapshots")
}

// errNoRepo is wrapped by every refusal that needs a checkout; Hints.noRepo
// says what to do about it.
var errNoRepo = errors.New("not inside a git repository")

// NeedCheckout refuses a call about the checkout's session made outside
// any checkout: there is no session to show, only an internal id.
func (s *Session) NeedCheckout() error {
	if s.attempt == nil && s.root == "" && s.byDir {
		return s.hints.noRepo()
	}
	return nil
}
