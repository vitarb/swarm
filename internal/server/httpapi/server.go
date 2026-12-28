// Package httpapi puts the server engine on the network: one handler per
// route in api.Routes, the artifact and log files, the git object routes and
// the token check. The engine decides everything about runs; this package
// moves bytes and maps errors to statuses.
package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/server"
	"github.com/vitarb/swarm/internal/store"
)

type Options struct {
	Dir     string        // server state: events.db, artifacts/, logs/, tmp/
	Objects *repo.Store   // git object store (the embedded node will share it)
	Events  server.Store  // nil = open bbolt at Dir/events.db
	Token   string        // what other machines present; empty = only local calls
	Engine  server.Config // timings, MaxConcurrent, Retention; HasCommit, OnPrune are set by Open
	Version string
	// Binary is the executable served at api.RouteBinary; empty = this
	// process's own.
	Binary string
	// BinariesDir holds optional cross-platform executables named
	// swarm-<os>-<arch>; empty defaults to <Dir>/binaries.
	BinariesDir string
	// RequireAuth requires bearer/cookie credentials even on loopback
	// connections (recommended for ssh -R reverse tunnels or proxies that strip
	// forwarding headers).
	RequireAuth bool
	// Shutdown makes the process exit, as SIGTERM would; a call from this
	// machine to api.RouteShutdown runs it. nil = such calls are refused.
	Shutdown func()
	Now      func() time.Time // nil = time.Now
	Log      *slog.Logger     // nil = discard
}

type cachedDigest struct {
	size  int64
	mtime int64
	dev   uint64
	ino   uint64
	sha   string
}

type Server struct {
	ui              atomic.Pointer[http.Handler] // the dashboard, see SetUI
	objects         *repo.Store
	events          server.Store
	ownEvents       bool // opened here, so closed here
	eng             *server.Engine
	token           string
	auth            *authStore
	nodeLifecycleMu sync.Mutex
	requireAuth     bool
	local           func(*http.Request) bool // whether the peer is this machine; tests replace it
	version         string
	binary          string
	binariesDir     string
	binaryMu        sync.Mutex
	binarySHA       string
	binarySHAs      map[string]cachedDigest
	shutdown        func()
	log             *slog.Logger
	tmp             string
	artifacts       artifacts
	logs            *logs
	handler         http.Handler
	now             func() time.Time

	pinMu            sync.Mutex
	pinnedArtifacts  map[model.Digest]int
	recentArtifacts  map[model.Digest]time.Time
	pinnedCommits    map[model.GitHash]int
	recentCommits    map[model.GitHash]time.Time
	bundleUploads    int
	lastBundleUpload time.Time

	commitRefMu sync.RWMutex   // serializes Release in prune against Keep/PutBundle without holding pinMu
	gc          sync.WaitGroup // object store collections started by prune
	gcMu        sync.Mutex     // one at a time

	quit      chan struct{} // closed by Close: ends streams and log waits
	closeOnce sync.Once
}

// Open prepares the state directory, opens the event store unless one is
// given, and folds every run.
func Open(ctx context.Context, o Options) (*Server, error) {
	if o.Dir == "" || o.Objects == nil {
		return nil, errors.New("httpapi: Dir and Objects are required")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Binary == "" {
		// Not os.Executable(): after the file is replaced on disk that names
		// the new build, and a joining machine must get this one.
		o.Binary = "/proc/self/exe"
	}
	if o.BinariesDir == "" {
		o.BinariesDir = filepath.Join(o.Dir, "binaries")
	}
	s := &Server{
		objects: o.Objects, events: o.Events, token: o.Token, requireAuth: o.RequireAuth,
		local: fromLoopback, version: o.Version, binary: o.Binary, binariesDir: o.BinariesDir,
		binarySHAs: map[string]cachedDigest{}, shutdown: o.Shutdown, log: o.Log, now: o.Now,
		tmp:             filepath.Join(o.Dir, "tmp"),
		artifacts:       artifacts{dir: filepath.Join(o.Dir, "artifacts"), tmp: filepath.Join(o.Dir, "tmp")},
		logs:            &logs{dir: filepath.Join(o.Dir, "logs"), m: map[string]*logFile{}},
		pinnedArtifacts: map[model.Digest]int{},
		recentArtifacts: map[model.Digest]time.Time{},
		pinnedCommits:   map[model.GitHash]int{},
		recentCommits:   map[model.GitHash]time.Time{},
		quit:            make(chan struct{}),
	}
	for _, d := range []string{s.tmp, s.artifacts.dir, s.logs.dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("httpapi: %w", err)
		}
	}
	s.removeStaleTemp()
	if s.events == nil {
		bolt, err := store.Open(filepath.Join(o.Dir, "events.db"))
		if err != nil {
			return nil, err
		}
		s.events, s.ownEvents = bolt, true
	}
	tokenPath := filepath.Join(o.Dir, "node_tokens.json")
	auth, err := newAuthStore(o.Now, tokenPath)
	if err != nil {
		s.closeEvents()
		return nil, err
	}
	s.auth = auth
	cfg := o.Engine
	cfg.HasCommit = func(c model.GitHash) bool {
		got, err := s.objects.Has(context.Background(), c)
		return err == nil && len(got) == 1
	}
	cfg.ServerVersion = o.Version
	cfg.ServerBinary = func(goos, goarch string) *api.BinaryInfo {
		return s.binaryInfo(goos, goarch)
	}
	cfg.OnPrune = s.prune
	cfg.Log = o.Log
	eng, err := server.New(s.events, cfg, o.Now)
	if err != nil {
		s.closeEvents()
		return nil, err
	}
	s.eng = eng
	s.handler = s.mux()
	return s, nil
}

func (s *Server) Handler() http.Handler  { return s.handler }
func (s *Server) Engine() *server.Engine { return s.eng }

// Serve serves every listener and ticks the engine every second until ctx
// ends, then wakes every waiter, lets in-flight requests finish and closes
// the store. A listener that fails ends them all.
func (s *Server) Serve(ctx context.Context, ls ...net.Listener) error {
	hs := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	served := make(chan error, len(ls))
	for _, l := range ls {
		go func() { served <- hs.Serve(l) }()
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			s.eng.Tick()
		case err := <-served:
			hs.Close()
			for range len(ls) - 1 {
				<-served
			}
			s.Close()
			return err
		case <-ctx.Done():
			s.stop()
			sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
			err := hs.Shutdown(sctx)
			cancel()
			for range ls {
				<-served
			}
			if cerr := s.Close(); err == nil {
				err = cerr
			}
			return err
		}
	}
}

// stop wakes long-polls and ends streams so a graceful shutdown can finish.
func (s *Server) stop() {
	s.closeOnce.Do(func() { close(s.quit) }) // first: a stream woken by the engine must see it
	s.eng.Shutdown()
}

func isDone(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// Close stops the engine's waiters, waits for a running object store
// collection and closes the event store if Open opened it. It is safe to call
// more than once.
func (s *Server) Close() error {
	s.stop()
	s.gc.Wait()
	return s.closeEvents()
}

func (s *Server) closeEvents() error {
	if !s.ownEvents {
		return nil
	}
	s.ownEvents = false
	if c, ok := s.events.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// removeStaleTemp deletes uploads a crash left behind. File times are wall
// clock, so this uses the real clock rather than the injected one.
func (s *Server) removeStaleTemp() {
	entries, _ := os.ReadDir(s.tmp)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > tmpMaxAge {
			os.RemoveAll(filepath.Join(s.tmp, e.Name()))
		}
	}
}

// pinGrace protects recently uploaded artifacts and bundles during the brief
// window between upload and the follow-up Engine call that references them.
const pinGrace = 5 * time.Minute

func (s *Server) pinArtifact(d model.Digest) func() {
	if !d.Valid() {
		return func() {}
	}
	s.pinMu.Lock()
	s.pinnedArtifacts[d]++
	s.recentArtifacts[d] = s.now()
	s.pinMu.Unlock()
	return func() {
		s.pinMu.Lock()
		if n := s.pinnedArtifacts[d] - 1; n <= 0 {
			delete(s.pinnedArtifacts, d)
		} else {
			s.pinnedArtifacts[d] = n
		}
		s.recentArtifacts[d] = s.now()
		s.pinMu.Unlock()
	}
}

func (s *Server) pinCommit(c model.GitHash) func() {
	if !c.Valid() {
		return func() {}
	}
	s.pinMu.Lock()
	s.pinnedCommits[c]++
	s.recentCommits[c] = s.now()
	s.pinMu.Unlock()
	return func() {
		s.pinMu.Lock()
		if n := s.pinnedCommits[c] - 1; n <= 0 {
			delete(s.pinnedCommits, c)
		} else {
			s.pinnedCommits[c] = n
		}
		s.recentCommits[c] = s.now()
		s.pinMu.Unlock()
	}
}

func (s *Server) pinBundleUpload() func() {
	s.pinMu.Lock()
	s.bundleUploads++
	s.lastBundleUpload = s.now()
	s.pinMu.Unlock()
	return func() {
		s.pinMu.Lock()
		if s.bundleUploads > 0 {
			s.bundleUploads--
		}
		s.lastBundleUpload = s.now()
		s.pinMu.Unlock()
	}
}

// keepCommits re-establishes refs/swarm/keep/<c> for any valid commit already
// present in s.objects so commits released by an earlier retention cycle stay
// protected from git gc when reused by a new run/task/record without a fresh
// bundle upload. Callers must hold a commit pin (s.pinCommit) across this call
// and the subsequent Engine write.
func (s *Server) keepCommits(ctx context.Context, commits ...model.GitHash) error {
	if s.objects == nil {
		return nil
	}
	var valid []model.GitHash
	for _, c := range commits {
		if c.Valid() {
			valid = append(valid, c)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	s.commitRefMu.RLock()
	defer s.commitRefMu.RUnlock()
	have, err := s.objects.Has(ctx, valid...)
	if err != nil || len(have) == 0 {
		return err
	}
	return s.objects.Keep(ctx, have...)
}

// prune is the engine's retention hook: it rechecks references and inflight
// upload pins before removing files or releasing commits, then reclaims space.
func (s *Server) prune(p server.Pruned) {
	for _, a := range p.Attempts {
		s.logs.remove(a)
	}

	s.commitRefMu.Lock()
	arts, commits := s.eng.FilterUnreferenced(p.Artifacts, p.Commits)
	now := s.now()

	s.pinMu.Lock()
	for d, t := range s.recentArtifacts {
		if now.Sub(t) >= pinGrace {
			delete(s.recentArtifacts, d)
		}
	}
	for c, t := range s.recentCommits {
		if now.Sub(t) >= pinGrace {
			delete(s.recentCommits, c)
		}
	}
	var removedArts int
	for _, d := range arts {
		if s.pinnedArtifacts[d] > 0 {
			continue
		}
		if t, ok := s.recentArtifacts[d]; ok && now.Sub(t) < pinGrace {
			continue
		}
		if err := s.artifacts.remove(d); err != nil {
			s.log.Warn("prune artifact", "digest", d, "err", err)
		} else {
			removedArts++
		}
	}
	var releaseCommits []model.GitHash
	bundleBusy := s.bundleUploads > 0 || (!s.lastBundleUpload.IsZero() && now.Sub(s.lastBundleUpload) < pinGrace)
	if !bundleBusy {
		for _, c := range commits {
			if s.pinnedCommits[c] > 0 {
				continue
			}
			if t, ok := s.recentCommits[c]; ok && now.Sub(t) < pinGrace {
				continue
			}
			releaseCommits = append(releaseCommits, c)
		}
	}
	s.pinMu.Unlock()

	if len(releaseCommits) > 0 {
		if err := s.objects.Release(context.Background(), releaseCommits...); err != nil {
			s.log.Warn("prune commits", "err", err)
		}
	}
	s.commitRefMu.Unlock()

	if len(releaseCommits) > 0 {
		// A collection can take seconds on a large store; the engine called
		// this hook and must not wait for it.
		s.gc.Go(func() {
			s.gcMu.Lock()
			defer s.gcMu.Unlock()
			if err := s.objects.GC(context.Background()); err != nil {
				s.log.Warn("collect git objects", "err", err)
			}
		})
	}
	if c, ok := s.events.(interface{ Compact() error }); ok {
		if err := c.Compact(); err != nil {
			s.log.Warn("compact event store", "err", err)
		}
	}
	s.log.Info("pruned", "runs", len(p.Runs), "attempts", len(p.Attempts),
		"artifacts", removedArts, "commits", len(releaseCommits))
}
