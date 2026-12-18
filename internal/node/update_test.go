package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// protocolRefuser is a server that refuses every registration for a
// protocol mismatch, as a server of another version does.
func protocolRefuser(t *testing.T, registers *atomic.Int32) string {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		registers.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(api.HeaderError, "1")
		w.WriteHeader(api.StatusForCode(api.CodeProtocol))
		json.NewEncoder(w).Encode(api.Error{Code: api.CodeProtocol, Message: "node speaks protocol 1, the server 2"})
	}))
	t.Cleanup(hs.Close)
	return hs.URL
}

// TestUpdateOnProtocolMismatch: refused for its protocol, the node calls
// Update when AutoUpdate is enabled; once it succeeds, Run stops with ErrUpdated.
func TestUpdateOnProtocolMismatch(t *testing.T) {
	e := newEnv(t, false)
	var registers, updates atomic.Int32
	o := e.nodeOptions("n1", nodeDir(t))
	o.Server = protocolRefuser(t, &registers)
	o.Config.AutoUpdate = true
	o.Update = func(context.Context, *api.BinaryInfo) error { updates.Add(1); return nil }
	done := make(chan error, 1)
	go func() { done <- Run(e.ctx, o) }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUpdated) || updates.Load() != 1 {
			t.Fatalf("Run = %v after %d updates, want ErrUpdated after 1", err, updates.Load())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not stop after the update")
	}
}

// TestNoUpdateOnProtocolMismatchWhenAutoUpdateDisabled verifies that
// auto_update = false is a hard pin even across breaking protocol mismatches.
func TestNoUpdateOnProtocolMismatchWhenAutoUpdateDisabled(t *testing.T) {
	e := newEnv(t, false)
	var registers, updates atomic.Int32
	o := e.nodeOptions("n1", nodeDir(t))
	o.Server = protocolRefuser(t, &registers)
	o.Config.AutoUpdate = false
	o.Update = func(context.Context, *api.BinaryInfo) error { updates.Add(1); return nil }
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, o) }()
	eventually(t, "a few registrations", func() bool { return registers.Load() >= 3 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	if n := updates.Load(); n != 0 {
		t.Fatalf("%d updates despite auto_update=false", n)
	}
}

// TestUpdateFailsAndRetriesSlowly: an update that fails is not tried again
// within updateEvery, while the node keeps registering as before.
func TestUpdateFailsAndRetriesSlowly(t *testing.T) {
	e := newEnv(t, false)
	var registers, updates atomic.Int32
	o := e.nodeOptions("n1", nodeDir(t))
	o.Server = protocolRefuser(t, &registers)
	o.Config.AutoUpdate = true
	o.Update = func(context.Context, *api.BinaryInfo) error {
		updates.Add(1)
		return errors.New("the executable is not writable")
	}
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, o) }()
	eventually(t, "a few registrations", func() bool { return registers.Load() >= 3 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	if n := updates.Load(); n != 1 {
		t.Fatalf("%d update attempts within updateEvery, want 1", n)
	}
}

// TestNoUpdateOnSameProtocol: a node whose binary matches the server (or server
// is an unversioned dev build) never triggers an update across restarts.
func TestNoUpdateOnSameProtocol(t *testing.T) {
	e := newEnv(t, false)
	var updates atomic.Int32
	o := e.nodeOptions("n1", nodeDir(t))
	o.Config.AutoUpdate = true
	o.Update = func(context.Context, *api.BinaryInfo) error { updates.Add(1); return nil }
	e.startNode(o)
	eventually(t, "the node to register", func() bool {
		nodes, err := e.lead.Nodes(e.ctx)
		return err == nil && len(nodes) == 1
	})
	e.restartServer() // registering again after a restart with the same binary is no reason either
	eventually(t, "the node to register again", func() bool {
		nodes, err := e.lead.Nodes(e.ctx)
		return err == nil && len(nodes) == 1
	})
	if n := updates.Load(); n != 0 {
		t.Fatalf("%d updates with the same binary", n)
	}
}

// fakeBinaryServer answers Register with ServerBinary and records PollRequest.Updating.
func fakeBinaryServer(t *testing.T, target api.BinaryInfo) (string, *atomic.Bool, *atomic.Int32) {
	var sawUpdating atomic.Bool
	var polls atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/register"):
			json.NewEncoder(w).Encode(api.RegisterResponse{
				PollSeconds:  1,
				LeaseSeconds: 60,
				ServerBinary: &target,
			})
		case strings.HasSuffix(r.URL.Path, "/poll"):
			var req api.PollRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Updating {
				sawUpdating.Store(true)
			}
			polls.Add(1)
			json.NewEncoder(w).Encode(api.PollResponse{})
		default:
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("{}"))
		}
	}))
	t.Cleanup(hs.Close)
	return hs.URL, &sawUpdating, &polls
}

func TestUpdateOnSameProtocolNewSHAWhenIdle(t *testing.T) {
	e := newEnv(t, false)
	target := api.BinaryInfo{Version: "9b64ed9-dirty", SHA256: strings.Repeat("a", 64), OS: goruntime.GOOS, Arch: goruntime.GOARCH}
	var sawAutoUpdate, sawZeroWaitDrain atomic.Bool
	var pollCountBeforeUpdate atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/register"):
			var info api.NodeInfo
			_ = json.NewDecoder(r.Body).Decode(&info)
			if info.AutoUpdate {
				sawAutoUpdate.Store(true)
			}
			json.NewEncoder(w).Encode(api.RegisterResponse{
				PollSeconds:  30,
				LeaseSeconds: 60,
				ServerBinary: &target,
			})
		case strings.HasSuffix(r.URL.Path, "/poll"):
			var req api.PollRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Updating && req.WaitSeconds == 0 {
				sawZeroWaitDrain.Store(true)
			}
			pollCountBeforeUpdate.Add(1)
			json.NewEncoder(w).Encode(api.PollResponse{})
		default:
			w.Write([]byte("{}"))
		}
	}))
	t.Cleanup(hs.Close)

	var gotTarget *api.BinaryInfo
	var pollsAtUpdate int32
	o := e.nodeOptions("n1", nodeDir(t))
	o.Server = hs.URL
	o.Config.AutoUpdate = true
	o.Update = func(_ context.Context, b *api.BinaryInfo) error {
		pollsAtUpdate = pollCountBeforeUpdate.Load()
		gotTarget = b
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- Run(e.ctx, o) }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUpdated) || gotTarget == nil || gotTarget.SHA256 != target.SHA256 {
			t.Fatalf("Run = %v target=%+v, want ErrUpdated for %+v", err, gotTarget, target)
		}
		if !sawAutoUpdate.Load() {
			t.Fatal("Register did not advertise AutoUpdate=true")
		}
		if pollsAtUpdate < 1 || !sawZeroWaitDrain.Load() {
			t.Fatalf("Update ran without server-acknowledged zero-wait Updating=true poll (pollsAtUpdate=%d zeroWait=%v)", pollsAtUpdate, sawZeroWaitDrain.Load())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("idle node did not self-update on new server SHA")
	}
}

// TestUpdateWaitsForRacedAssignmentBeforeUpdating verifies that if the server
// returns an assignment on the node's drain-acknowledgement poll, the node
// does NOT call Update until a subsequent Updating=true poll returns zero
// assignments and the node is idle.
func TestUpdateWaitsForRacedAssignmentBeforeUpdating(t *testing.T) {
	e := newEnv(t, false)
	target := api.BinaryInfo{Version: "9b64ed9-dirty", SHA256: strings.Repeat("d", 64), OS: goruntime.GOOS, Arch: goruntime.GOARCH}
	var polls atomic.Int32
	var updated atomic.Bool
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/register"):
			json.NewEncoder(w).Encode(api.RegisterResponse{
				PollSeconds:  1,
				LeaseSeconds: 60,
				ServerBinary: &target,
			})
		case strings.HasSuffix(r.URL.Path, "/poll"):
			n := polls.Add(1)
			var req api.PollRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if n == 1 {
				// Simulate a raced assignment arriving on the first Updating=true poll.
				// Use an invalid/unrunnable assignment so accept returns false (errNotTaken)
				// or a real fake assignment: returning an assignment must clear drainAcked!
				json.NewEncoder(w).Encode(api.PollResponse{
					Assignments: []api.Assignment{{Attempt: "r-race-1"}},
				})
				return
			}
			// Subsequent polls have no assignments (unknown attempt discarded if held).
			resp := api.PollResponse{}
			for _, a := range req.Attempts {
				resp.Unknown = append(resp.Unknown, a.Attempt)
			}
			json.NewEncoder(w).Encode(resp)
		default:
			w.Write([]byte("{}"))
		}
	}))
	t.Cleanup(hs.Close)

	o := e.nodeOptions("n1", nodeDir(t))
	o.Server = hs.URL
	o.Config.AutoUpdate = true
	var pollsAtUpdate int32
	o.Update = func(context.Context, *api.BinaryInfo) error {
		pollsAtUpdate = polls.Load()
		updated.Store(true)
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- Run(e.ctx, o) }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUpdated) || !updated.Load() {
			t.Fatalf("Run = %v updated=%v, want ErrUpdated", err, updated.Load())
		}
		if pollsAtUpdate < 2 {
			t.Fatalf("Update ran on poll %d despite raced assignment on poll 1", pollsAtUpdate)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("node did not self-update after raced assignment cleared")
	}
}

func TestUpdateSoftDrainsWhileAttemptSpoolExistsThenUpdates(t *testing.T) {
	e := newEnv(t, false)
	target := api.BinaryInfo{Version: "next", SHA256: strings.Repeat("b", 64), OS: goruntime.GOOS, Arch: goruntime.GOARCH}

	dir := nodeDir(t)
	holdDir := filepath.Join(dir, "attempts", "pending-upload")

	var sawUpdating atomic.Bool
	var polls atomic.Int32
	var createdHold sync.Once
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/register"):
			// Create the pending spool dir after recover() has finished.
			createdHold.Do(func() { _ = os.MkdirAll(holdDir, 0o700) })
			json.NewEncoder(w).Encode(api.RegisterResponse{
				PollSeconds:  1,
				LeaseSeconds: 60,
				ServerBinary: &target,
			})
		case strings.HasSuffix(r.URL.Path, "/poll"):
			var req api.PollRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Updating {
				sawUpdating.Store(true)
			}
			polls.Add(1)
			json.NewEncoder(w).Encode(api.PollResponse{})
		default:
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("{}"))
		}
	}))
	t.Cleanup(hs.Close)

	var mu sync.Mutex
	var updated bool
	o := e.nodeOptions("n1", dir)
	o.Server = hs.URL
	o.Config.AutoUpdate = true
	o.Update = func(context.Context, *api.BinaryInfo) error {
		mu.Lock()
		updated = true
		mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, o) }()

	// While spool dir exists, node must report Updating=true and MUST NOT update yet.
	eventually(t, "updating poll reported", func() bool { return sawUpdating.Load() && polls.Load() >= 1 })
	mu.Lock()
	premature := updated
	mu.Unlock()
	if premature {
		t.Fatal("node updated before spool directory cleared")
	}

	// Clear the spool dir -> next loop sees idleForUpdate() == true and updates cleanly!
	if err := os.RemoveAll(holdDir); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrUpdated) {
			t.Fatalf("Run = %v, want ErrUpdated after becoming idle", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("node did not self-update after spool became idle")
	}
}

func TestNoUpdateWhenDisabledOrAlreadyUpdatedToSHA(t *testing.T) {
	target := api.BinaryInfo{Version: "next", SHA256: strings.Repeat("c", 64), OS: goruntime.GOOS, Arch: goruntime.GOARCH}
	for _, tc := range []struct {
		name       string
		autoUpdate bool
		envUpdated string
	}{
		{"auto_update disabled", false, ""},
		{"already updated to sha", true, target.SHA256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, false)
			srvURL, sawUpdating, polls := fakeBinaryServer(t, target)
			var updates atomic.Int32
			o := e.nodeOptions("n1", nodeDir(t))
			o.Server = srvURL
			o.Config.AutoUpdate = tc.autoUpdate
			o.Getenv = func(k string) string {
				if k == "SWARM_NODE_UPDATED" {
					return tc.envUpdated
				}
				return ""
			}
			o.Update = func(context.Context, *api.BinaryInfo) error {
				updates.Add(1)
				return nil
			}
			ctx, cancel := context.WithCancel(e.ctx)
			done := make(chan error, 1)
			go func() { done <- Run(ctx, o) }()
			eventually(t, "node polls normally", func() bool { return polls.Load() >= 2 })
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run = %v", err)
			}
			if updates.Load() != 0 || sawUpdating.Load() {
				t.Fatalf("unexpected update=%d updating=%v", updates.Load(), sawUpdating.Load())
			}
		})
	}
}

// TestIntermediaryProxyErrorsPreserveAttemptSpool verifies that non-Swarm HTTP
// refusals from a proxy or gateway (HTML 403, generic JSON 403 without
// Swarm-Error, plain 404, 407, 429) during BOTH artifact upload AND record
// delivery NEVER lose the result or discard the spool.
func TestIntermediaryProxyErrorsPreserveAttemptSpool(t *testing.T) {
	e := newEnv(t, false)
	target, err := url.Parse(e.url)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	var artifactPuts, recordCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/artifacts/") {
			switch artifactPuts.Add(1) {
			case 1:
				w.WriteHeader(http.StatusTooManyRequests)
				w.Write([]byte("artifact rate limited"))
				return
			case 2:
				// Generic gateway JSON 403 (lacking Swarm-Error: 1) must be retried too!
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"code":"forbidden","message":"gateway waf"}`))
				return
			case 3:
				// Transient non-authoritative gateway 401 must also be retried without losing the answer!
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte("gateway transient 401"))
				return
			}
		}
		if strings.HasSuffix(r.URL.Path, "/records") {
			switch recordCalls.Add(1) {
			case 1:
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte("<html>proxy forbidden</html>"))
				return
			case 2:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"code":"forbidden","message":"gateway waf"}`))
				return
			case 3:
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte("proxy 404"))
				return
			case 4:
				w.WriteHeader(http.StatusProxyAuthRequired)
				w.Write([]byte("proxy auth required"))
				return
			case 5:
				w.WriteHeader(http.StatusTooManyRequests)
				w.Write([]byte("rate limited"))
				return
			}
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	o := e.nodeOptions("n1", nodeDir(t))
	o.Server = proxy.URL
	e.startNode(o)
	eventually(t, "node registers through proxy", func() bool {
		nodes, err := e.lead.Nodes(e.ctx)
		return err == nil && len(nodes) == 1
	})

	run := e.createRun(testSpec())
	e.declare(run, agent("a1", "FAKE_RESULT:survived proxy\n"))
	v := e.waitState(run, "a1", model.StateDone)
	res := v.Run.Tasks["a1"].Current().Result
	if res == nil || res.Result == "" {
		t.Fatalf("attempt finished without result artifact after proxy artifact retries: %+v", res)
	}
	if artifactPuts.Load() < 3 || recordCalls.Load() < 6 {
		t.Fatalf("expected >=3 artifact puts & >=6 record calls, got %d / %d", artifactPuts.Load(), recordCalls.Load())
	}
}
