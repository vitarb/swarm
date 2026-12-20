// Package node is the node agent: the long-running process on a machine that
// registers with the server, pulls assignments, prepares and launches each
// attempt as a unit, ships its logs, captures its result and reports it.
//
// Everything about an attempt lives in its directory (see spool), and the
// agent's own notes in that directory's state.json, so an agent that stops
// leaves its attempts running in their units and the next one on the same
// directory picks them up.
package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/runtime"
)

type Options struct {
	Server     string          // base URL of the server
	Token      string          //
	Name       model.NodeID    // empty = host name
	Dir        string          // node state: attempts/, epoch, and objects.git unless Objects is set
	Objects    *repo.Store     // nil = open Dir/objects.git. A node inside the server process shares the server's store
	Runtime    runtime.Runtime // nil = runtime.NewSystemd()
	Unconfined bool            // jobs run without a sandbox (only with the fake runtime, in tests)
	Config     config.Node     // capacity, labels, toolchains, caches, per-harness binary and extra args
	Self       string          // path of the swarm binary: the unit's main program and the sandbox's `swarm`; empty = os.Executable()
	Getenv     func(string) string
	Version    string
	Log        *slog.Logger
	// Update is called when the server refuses this node's protocol (target ==
	// nil) or advertises a newer binary SHA for this platform while idle
	// (target != nil), at most once per updateEvery. It returns nil once this
	// binary has been replaced with the server's; Run then returns ErrUpdated
	// for the caller to start the new one. Nil for the node inside the server,
	// which never updates.
	Update func(ctx context.Context, target *api.BinaryInfo) error
}

// ErrUpdated: Run stopped because Options.Update replaced the binary.
var ErrUpdated = errors.New("node: the binary was updated to the server's version")

// Node is one running agent.
type Node struct {
	o       Options
	log     *slog.Logger
	client  *api.Client
	objects *repo.Store
	rt      runtime.Runtime
	tag     string
	id      model.NodeID
	epoch   uint64
	pollSeq atomic.Uint64
	selfSHA string
	root    string // attempts/
	unlock  func() // releases the state directory

	// The attempt sockets' way to the server.
	upstream  *url.URL
	transport http.RoundTripper

	ctx   context.Context // the agent's lifetime
	wg    sync.WaitGroup  // attempt goroutines and unit stops
	kicks chan struct{}   // a report changed: poll again now
	host  *hostSampler    // whole-host telemetry

	mu           sync.Mutex
	attempts     map[model.AttemptID]*attempt
	models       []api.InferenceModel
	topology     map[string]api.ModelTopology
	inference    *inferenceSlot
	buildCacheMu sync.Mutex
}

// Run serves until ctx ends. Attempts keep running in their units; the next
// Run on the same Dir picks them up.
func Run(ctx context.Context, o Options) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	n, err := open(ctx, o)
	if err != nil {
		return err
	}
	defer n.unlock()
	defer n.wg.Wait()
	defer cancel() // attempts' goroutines end with ctx, also after an update
	if err := n.recover(ctx); err != nil {
		return err
	}
	if n.loop(ctx) {
		return ErrUpdated
	}
	return nil
}

func open(ctx context.Context, o Options) (*Node, error) {
	if o.Dir == "" || o.Server == "" {
		return nil, errors.New("node: Dir and Server are required")
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Runtime == nil {
		o.Runtime = runtime.NewSystemd()
	}
	if o.Self == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("node: locating the swarm binary: %w", err)
		}
		o.Self = self
	}
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return nil, err
	}
	o.Dir = dir
	n := &Node{
		o: o, log: o.Log, rt: o.Runtime, tag: dirTag(dir), objects: o.Objects,
		selfSHA: fileSHA256(o.Self), root: filepath.Join(dir, "attempts"), ctx: ctx,
		kicks: make(chan struct{}, 1), attempts: map[model.AttemptID]*attempt{},
	}
	if err := os.MkdirAll(n.root, 0o700); err != nil {
		return nil, err
	}
	// Before anything changes the directory, the epoch above all.
	if n.unlock, err = lockDir(dir); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			n.unlock()
		}
	}()
	if n.objects == nil {
		if n.objects, err = repo.Open(ctx, filepath.Join(dir, "objects.git")); err != nil {
			return nil, err
		}
	}
	if n.client, err = api.New(o.Server, o.Token); err != nil {
		return nil, err
	}
	if n.upstream, n.transport, err = upstream(o.Server); err != nil {
		return nil, err
	}
	name := string(o.Name)
	if name == "" {
		name = o.Config.Name
	}
	if n.id, err = config.NodeID(name); err != nil {
		return nil, err
	}
	if n.epoch, err = bumpEpoch(dir); err != nil {
		return nil, fmt.Errorf("node: epoch: %w", err)
	}
	n.log = n.log.With("node", n.id)
	ok = true
	return n, nil
}

// upstream is where an attempt's socket forwards to, and how.
func upstream(server string) (*url.URL, http.RoundTripper, error) {
	u, err := url.Parse(server)
	if err != nil {
		return nil, nil, fmt.Errorf("node: server URL: %w", err)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	if u.Scheme == "unix" {
		sock := u.Path
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return api.DialUnix(ctx, sock)
		}
		u = &url.URL{Scheme: "http", Host: "swarm"}
	} else if !isLoopbackHost(u.Hostname()) {
		tr.Proxy = http.ProxyFromEnvironment
	}
	return u, tr, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

type cachedFileSHA struct {
	size  int64
	mtime int64
	sha   string
}

var fileSHACache struct {
	mu sync.Mutex
	m  map[string]cachedFileSHA
}

func fileSHA256(path string) string {
	if path == "" {
		return ""
	}
	if realPath, err := filepath.EvalSymlinks(path); err == nil {
		path = realPath
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	fileSHACache.mu.Lock()
	if c, ok := fileSHACache.m[path]; ok && c.size == info.Size() && c.mtime == info.ModTime().UnixNano() {
		fileSHACache.mu.Unlock()
		return c.sha
	}
	fileSHACache.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	sha := hex.EncodeToString(h.Sum(nil))
	fileSHACache.mu.Lock()
	if fileSHACache.m == nil {
		fileSHACache.m = map[string]cachedFileSHA{}
	}
	fileSHACache.m[path] = cachedFileSHA{size: info.Size(), mtime: info.ModTime().UnixNano(), sha: sha}
	fileSHACache.mu.Unlock()
	return sha
}

// kick makes the poll loop report again at once.
func (n *Node) kick() {
	select {
	case n.kicks <- struct{}{}:
	default:
	}
}

func (n *Node) get(id model.AttemptID) *attempt {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.attempts[id]
}

// accept takes an assignment not already held. It reports false when the
// assignment could not be taken.
func (n *Node) accept(as api.Assignment) bool {
	if !model.ValidName(string(as.Attempt)) {
		n.log.Error("assignment with an invalid attempt id", "attempt", as.Attempt)
		return false
	}
	n.mu.Lock()
	if _, held := n.attempts[as.Attempt]; held {
		n.mu.Unlock()
		return true
	}
	a := n.newAttempt(as)
	if err := a.create(); err != nil {
		n.mu.Unlock()
		// Not reported, so the server offers it again and in the end places
		// it elsewhere.
		a.log.Error("cannot create the attempt directory", "err", err)
		removeAll(string(a.dir))
		return false
	}
	n.attempts[as.Attempt] = a
	n.mu.Unlock()
	a.log.Info("accepted", "task", as.Task.ID, "kind", as.Task.Kind)
	n.goDo(a.run)
	n.kick()
	return true
}

// drop deletes an attempt's directory and stops reporting it.
func (n *Node) drop(a *attempt) {
	a.closeSocket()
	if err := removeAll(string(a.dir)); err != nil {
		a.log.Warn("removing the attempt directory", "err", err)
	}
	a.releaseStart()
	// Refresh this run's build cache mtime as the attempt exits so a long-running
	// builder does not immediately lose its cache before downstream stages start.
	n.touchRunBuildCache(a.asg.Run)
	n.mu.Lock()
	if n.attempts[a.id] == a {
		delete(n.attempts, a.id)
	}
	n.mu.Unlock()
	n.pruneRunBuildCaches()
	n.kick()
}

const (
	runBuildCacheTTL  = 30 * time.Minute
	runBuildCacheKeep = 8
)

// runBuildCacheRoot returns the node-local directory holding per-run compiler
// object caches, kept strictly outside attempts/ so recovery never deletes live
// caches.
func (n *Node) runBuildCacheRoot() string {
	if n.o.Dir == "" {
		return ""
	}
	return filepath.Join(n.o.Dir, "build-cache")
}

// runBuildCacheDir returns the per-run compiler object cache directory for run.
func (n *Node) runBuildCacheDir(run model.RunID) string {
	root := n.runBuildCacheRoot()
	if root == "" || run == "" || !model.ValidName(string(run)) {
		return ""
	}
	n.buildCacheMu.Lock()
	defer n.buildCacheMu.Unlock()
	dir := filepath.Join(root, string(run))
	// Refresh mtime so active runs age cleanly after their last attempt finishes.
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
	return dir
}

// touchRunBuildCache refreshes mtime on an existing per-run build cache
// directory without creating one for runs that never opted in.
func (n *Node) touchRunBuildCache(run model.RunID) {
	root := n.runBuildCacheRoot()
	if root == "" || run == "" || !model.ValidName(string(run)) {
		return
	}
	n.buildCacheMu.Lock()
	defer n.buildCacheMu.Unlock()
	dir := filepath.Join(root, string(run))
	if _, err := os.Stat(dir); err == nil {
		now := time.Now()
		_ = os.Chtimes(dir, now, now)
	}
}

func (n *Node) isRunActive(run string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, a := range n.attempts {
		if a != nil && string(a.asg.Run) == run {
			return true
		}
	}
	return false
}

// pruneRunBuildCaches removes inactive per-run build cache directories past
// runBuildCacheTTL or exceeding runBuildCacheKeep, never touching any run
// currently referenced by an active or recovered attempt.
func (n *Node) pruneRunBuildCaches() {
	root := n.runBuildCacheRoot()
	if root == "" {
		return
	}
	n.buildCacheMu.Lock()
	defer n.buildCacheMu.Unlock()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) == 0 {
		return
	}

	type inactiveEntry struct {
		name string
		path string
		mod  time.Time
	}
	now := time.Now()
	var inactive []inactiveEntry
	for _, e := range entries {
		name := e.Name()
		if n.isRunActive(name) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		p := filepath.Join(root, name)
		if now.Sub(info.ModTime()) > runBuildCacheTTL {
			if !n.isRunActive(name) {
				_ = removeAll(p)
			}
			continue
		}
		inactive = append(inactive, inactiveEntry{name: name, path: p, mod: info.ModTime()})
	}
	if len(inactive) <= runBuildCacheKeep {
		return
	}
	slices.SortFunc(inactive, func(a, b inactiveEntry) int {
		if a.mod.Before(b.mod) {
			return -1
		}
		if a.mod.After(b.mod) {
			return 1
		}
		return 0
	})
	for _, item := range inactive[:len(inactive)-runBuildCacheKeep] {
		if !n.isRunActive(item.name) {
			_ = removeAll(item.path)
		}
	}
}

// goDo runs f in a goroutine that Run waits for.
func (n *Node) goDo(f func()) {
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		f()
	}()
}

// stopUnit stops a unit and waits for its finalizer. It does not depend on
// the agent's lifetime: a stop that was asked for is carried through.
func (n *Node) stopUnit(name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(n.ctx), stopTimeout)
	defer cancel()
	err := n.rt.Stop(ctx, name)
	if err != nil {
		n.log.Warn("stopping a unit", "unit", name, "err", err)
	}
	return err
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (n *Node) nextSeq() uint64 { return n.pollSeq.Add(1) }

func hasCode(err error, codes ...string) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Authoritative && slices.Contains(codes, ae.Code)
}

// permanent reports an authoritative Swarm refusal a retry cannot fix.
// Non-authoritative intermediary/proxy HTTP errors are retried so worker
// results and uploads are never discarded on transient proxy failures.
func permanent(err error) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Authoritative && ae.Code != api.CodeInternal
}

// lockDir makes sure only one agent uses a state directory: two would stop
// each other's units and capture the same attempts.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "agent.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("node: another node agent is using %s", dir)
	}
	return func() { f.Close() }, nil
}
