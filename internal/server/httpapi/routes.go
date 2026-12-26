package httpapi

import (
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/vitarb/swarm/internal/api"
)

// mux registers one handler per entry of api.Routes, so the route list and
// the server cannot drift: a route without a handler panics here, at Open.
func (s *Server) mux() http.Handler {
	type entry struct {
		h    http.HandlerFunc
		auth authPolicy
	}
	handlers := map[api.Route]entry{
		api.RouteHealth:           {s.health, policyPublic},
		api.RouteShutdown:         {s.shutdownRoute, policyAdminOnly},
		api.RouteBinary:           {s.binaryRoute, policyBinary},
		api.RouteJoinTicketCreate: {s.createJoinTicket, policyAdminOnly},
		api.RouteJoin:             {s.join, policyTicketOnly},
		api.RouteUITicketCreate:   {s.createUITicket, policyAdminOnly},

		api.RouteNodeRegister: {s.register, policyNodeOrAdmin},
		api.RouteNodePoll:     {s.poll, policyNodeOrAdmin},
		api.RouteNodes:        {s.nodes, policyUIOrNodeOrAdmin},
		api.RouteNodeDrain:    {s.drain, policyNodeOrAdmin},
		api.RouteNodeLeave:    {s.leave, policyNodeOrAdmin},
		api.RouteNodeRevoke:   {s.revokeNode, policyAdminOnly},

		api.RouteRecords:         {s.records, policyNodeOrAdmin},
		api.RouteAttemptLiveDiff: {s.submitLiveDiff, policyNodeOrAdmin},
		api.RouteLogPut:          {s.putLog, policyNodeOrAdmin},
		api.RouteLogGet:          {s.getLog, policyUIOrAttemptOrAdmin},

		api.RouteArtifactPut:  {s.putArtifact, policyNodeOrAdmin},
		api.RouteArtifactGet:  {s.getArtifact, policyUIOrNodeOrAdmin},
		api.RouteArtifactHead: {s.getArtifact, policyUIOrNodeOrAdmin}, // ServeContent answers HEAD without a body

		api.RouteGitHave:     {s.gitHave, policyNodeOrAdmin},
		api.RouteGitAncestry: {s.gitAncestry, policyNodeOrAdmin},
		api.RouteBundlePut:   {s.putBundle, policyNodeOrAdmin},
		api.RouteBundleGet:   {s.getBundle, policyNodeOrAdmin},

		api.RouteResolveWorker: {s.resolveWorker, policyAdminOnly},
		api.RouteRunCreate:     {s.createRun, policyAdminOnly},
		api.RouteRuns:          {s.runs, policyAdminOnly},
		api.RouteRun:           {s.run, policyAttemptOrAdmin},
		api.RouteRunEvents:     {s.runEvents, policyAttemptOrAdmin},
		api.RouteRunTitle:      {s.runTitle, policyUIOrAdmin},
		api.RouteRunSummary:    {s.runSummary, policyUIOrAdmin},
		api.RouteRunClose:      {s.closeRun, policyAdminOnly},
		api.RouteMemberJoin:    {s.joinMember, policyAdminOnly},
		api.RouteMemberLeave:   {s.leaveMember, policyAdminOnly},
		api.RouteStats:         {s.stats, policyAdminOnly},
		api.RouteEconomics:     {s.economics, policyAdminOnly},
		api.RouteInsights:      {s.insights, policyAdminOnly},
		api.RouteInsightsAck:   {s.ackAlerts, policyAdminOnly},
		api.RouteConfigReload:  {s.reloadConfig, policyAdminOnly},

		api.RouteTasks:         {s.declare, policyAttemptOrAdmin},
		api.RouteTaskUpdate:    {s.update, policyAttemptOrAdmin},
		api.RouteTaskAccept:    {s.accept, policyAttemptOrAdmin},
		api.RouteTaskCancel:    {s.cancel, policyAttemptOrAdmin},
		api.RouteTaskInterrupt: {s.interrupt, policyAttemptOrAdmin},
		api.RouteTaskLiveDiff:  {s.liveDiff, policyAttemptOrAdmin},
		api.RouteTaskRetry:     {s.retry, policyAttemptOrAdmin},

		api.RouteMessages: {s.post, policyAttemptOrAdmin},
		api.RouteApplied:  {s.applied, policyAdminOnly},

		api.RouteLeaseAcquire: {s.acquireLease, policyAdminOnly},
		api.RouteLeases:       {s.listLeases, policyAdminOnly},
		api.RouteLeaseRenew:   {s.renewLease, policyAdminOnly},
		api.RouteLeaseBind:    {s.bindLease, policyAdminOnly},
		api.RouteLeaseRelease: {s.releaseLease, policyAdminOnly},
	}
	mux := http.NewServeMux()
	for _, rt := range api.Routes {
		e, ok := handlers[rt]
		if !ok {
			panic("httpapi: no handler for " + rt.Pattern())
		}
		h := e.h
		if e.auth != policyPublic {
			h = s.withAuth(e.auth, h)
		}
		mux.Handle(rt.Pattern(), h)
	}
	mux.HandleFunc("GET /{$}", s.root)
	mux.Handle("GET /ui/", s.withAuth(policyUIOrAdmin, s.uiRoute))
	return mux
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	h := api.Health{
		OK: true, Protocol: api.ProtocolVersion, Version: s.version, PID: os.Getpid(),
		OS: goruntime.GOOS, Arch: goruntime.GOARCH,
	}
	if bi := s.binaryInfo("", ""); bi != nil {
		h.BinarySHA = bi.SHA256
	}
	reply(w, h)
}

// shutdownRoute makes the process exit. Only this machine may ask: the token
// lets another machine use the server, not stop it. An agent may not either,
// although its node forwards its calls over loopback.
func (s *Server) shutdownRoute(w http.ResponseWriter, r *http.Request) {
	switch {
	case !s.local(r) || isProxied(r):
		s.fail(w, r, apiErr(api.CodeForbidden, "only a call from the server's own machine can stop it: run `swarm server stop` there"))
	case caller(r).Attempt != "":
		s.fail(w, r, apiErr(api.CodeForbidden, "an agent cannot stop the server"))
	case s.shutdown == nil:
		s.fail(w, r, apiErr(api.CodeConflict, "this server was not started by `swarm server`; stop it the way it was started"))
	default:
		s.log.Info("stopping: asked to by a call from this machine")
		reply(w, struct{}{})
		// Serve lets this request finish before it closes the connection.
		s.shutdown()
	}
}

func validPlatformToken(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

// openVerifiedBinary opens the executable for (goos, goarch) once and verifies
// its buildinfo, SHA-256 digest, and optional SHA-bound .version sidecar on
// that exact file descriptor so the served bytes cannot diverge from what was
// verified (eliminating pathname-replacement TOCTOU).
func (s *Server) openVerifiedBinary(goos, goarch string) (*os.File, os.FileInfo, *api.BinaryInfo, bool) {
	if goos == "" {
		goos = goruntime.GOOS
	}
	if goarch == "" {
		goarch = goruntime.GOARCH
	}
	self := goos == goruntime.GOOS && goarch == goruntime.GOARCH
	var path string
	if self {
		path = s.binary
	} else {
		if !validPlatformToken(goos) || !validPlatformToken(goarch) || s.binariesDir == "" {
			return nil, nil, &api.BinaryInfo{OS: goos, Arch: goarch}, false
		}
		path = filepath.Join(s.binariesDir, "swarm-"+goos+"-"+goarch)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, &api.BinaryInfo{OS: goos, Arch: goarch}, false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, &api.BinaryInfo{OS: goos, Arch: goarch}, false
	}
	sha, err := s.binaryDigestFor(path, info, self, f)
	if err != nil {
		f.Close()
		return nil, nil, &api.BinaryInfo{OS: goos, Arch: goarch}, false
	}
	ver := s.version
	if !self {
		var valid bool
		ver, valid = s.verifyCrossBinaryFD(f, path, goos, goarch, sha)
		if !valid {
			f.Close()
			return nil, nil, &api.BinaryInfo{OS: goos, Arch: goarch}, false
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, nil, &api.BinaryInfo{OS: goos, Arch: goarch}, false
	}
	return f, info, &api.BinaryInfo{Version: ver, SHA256: sha, OS: goos, Arch: goarch}, true
}

// verifyCrossBinaryFD inspects buildinfo directly on the already-open file
// descriptor f, requiring a real cmd/swarm Go binary built for (goos, goarch)
// and bound to this server's VCS revision or a SHA-256-verified .version
// sidecar (`<version> <sha256>`).
func (s *Server) verifyCrossBinaryFD(f *os.File, path, goos, goarch, actualSHA string) (string, bool) {
	bi, err := buildinfo.Read(f)
	if err != nil {
		s.log.Warn("ignoring unreadable cross-platform binary", "path", path, "err", err)
		return "", false
	}
	if bi.Main.Path != "github.com/vitarb/swarm" || bi.Path != "github.com/vitarb/swarm/cmd/swarm" {
		s.log.Warn("ignoring non-swarm cross-platform binary", "path", path, "module", bi.Main.Path, "pkg", bi.Path)
		return "", false
	}
	var bOS, bArch, bRev, bMod string
	for _, kv := range bi.Settings {
		switch kv.Key {
		case "GOOS":
			bOS = kv.Value
		case "GOARCH":
			bArch = kv.Value
		case "vcs.revision":
			bRev = kv.Value
		case "vcs.modified":
			bMod = kv.Value
		}
	}
	if bOS != goos || bArch != goarch {
		s.log.Warn("ignoring mismatched-platform binary", "path", path, "got", bOS+"/"+bArch, "want", goos+"/"+goarch)
		return "", false
	}
	sRev, sMod := selfBuildVCS(s.binary)
	vcsMatched := sRev != "" && bRev != "" && sRev == bRev && sMod == bMod
	if sRev != "" && bRev != "" && !vcsMatched {
		s.log.Warn("ignoring stale cross-platform binary revision", "path", path, "binary_rev", bRev, "server_rev", sRev)
		return "", false
	}
	ver := s.version
	hasBoundSidecar := false
	if b, err := os.ReadFile(path + ".version"); err == nil {
		fields := strings.Fields(string(b))
		if len(fields) != 2 || !strings.EqualFold(fields[1], actualSHA) {
			s.log.Warn("ignoring cross-platform binary with unbound or mismatched .version sidecar", "path", path)
			return "", false
		}
		if s.version != "" && s.version != "dev" && fields[0] != s.version {
			s.log.Warn("ignoring stale cross-platform binary", "path", path, "binary_version", fields[0], "server_version", s.version)
			return "", false
		}
		ver = fields[0]
		hasBoundSidecar = true
	}
	if s.version != "" && s.version != "dev" && !hasBoundSidecar && !vcsMatched {
		s.log.Warn("ignoring unverified cross-platform binary without matching VCS revision or SHA-bound .version sidecar", "path", path, "server_version", s.version)
		return "", false
	}
	return ver, true
}

var procSelfVCS struct {
	once sync.Once
	rev  string
	mod  string
}

func selfBuildVCS(path string) (rev, modified string) {
	if path == "/proc/self/exe" {
		procSelfVCS.once.Do(func() {
			procSelfVCS.rev, procSelfVCS.mod = readBuildVCS(path)
		})
		return procSelfVCS.rev, procSelfVCS.mod
	}
	return readBuildVCS(path)
}

func readBuildVCS(path string) (rev, modified string) {
	bi, err := buildinfo.ReadFile(path)
	if err != nil {
		return "", ""
	}
	for _, kv := range bi.Settings {
		switch kv.Key {
		case "vcs.revision":
			rev = kv.Value
		case "vcs.modified":
			modified = kv.Value
		}
	}
	return rev, modified
}

func (s *Server) binaryInfo(goos, goarch string) *api.BinaryInfo {
	f, _, bi, ok := s.openVerifiedBinary(goos, goarch)
	if !ok {
		return nil
	}
	f.Close()
	return bi
}

// binaryRoute serves the server's executable (or a cached cross-platform build
// when ?os=&arch= asks for another platform), so a machine that joins or
// updates runs the exact matching build. It is a node/ticket route: an agent
// has its copy at /opt/swarm/bin/swarm already.
func (s *Server) binaryRoute(w http.ResponseWriter, r *http.Request) {
	if !s.nodeRoute(w, r) {
		return
	}
	q := r.URL.Query()
	f, info, bi, ok := s.openVerifiedBinary(q.Get(api.ParamOS), q.Get(api.ParamArch))
	if !ok {
		s.fail(w, r, apiErr(api.CodeNotFound, "no %s/%s binary available on server", bi.OS, bi.Arch))
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set(api.HeaderBinarySHA, bi.SHA256)
	http.ServeContent(w, r, "", info.ModTime(), f)
}

var procSelfSHA struct {
	once sync.Once
	sha  string
	err  error
}

func (s *Server) binaryDigestFor(path string, info os.FileInfo, self bool, f *os.File) (string, error) {
	if self && path == "/proc/self/exe" {
		procSelfSHA.once.Do(func() {
			h := sha256.New()
			if _, err := io.Copy(h, f); err != nil {
				procSelfSHA.err = err
				return
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				procSelfSHA.err = err
				return
			}
			procSelfSHA.sha = hex.EncodeToString(h.Sum(nil))
		})
		return procSelfSHA.sha, procSelfSHA.err
	}
	var dev, ino uint64
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		dev, ino = uint64(st.Dev), st.Ino
	}
	s.binaryMu.Lock()
	if self && s.binarySHA != "" {
		sha := s.binarySHA
		s.binaryMu.Unlock()
		return sha, nil
	}
	if !self {
		if c, ok := s.binarySHAs[path]; ok && c.size == info.Size() && c.mtime == info.ModTime().UnixNano() && c.dev == dev && c.ino == ino {
			s.binaryMu.Unlock()
			return c.sha, nil
		}
	}
	s.binaryMu.Unlock()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	sha := hex.EncodeToString(h.Sum(nil))
	s.binaryMu.Lock()
	if self {
		s.binarySHA = sha
	} else {
		s.binarySHAs[path] = cachedDigest{size: info.Size(), mtime: info.ModTime().UnixNano(), dev: dev, ino: ino, sha: sha}
	}
	s.binaryMu.Unlock()
	return sha, nil
}
