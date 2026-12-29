package ui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/scaletest"
)

func TestMonitorGroups(t *testing.T) {
	for _, n := range []int{64, 65, 2000} {
		for _, flat := range []bool{false, true} {
			v := scaletest.Scenario{Agents: n, Flat: flat}.View(0)
			p := MonitorPage(v, scaletest.Now)
			if n <= 64 {
				if len(p.Groups) != 0 {
					t.Fatal("small run unexpectedly grouped")
				}
				continue
			}
			seen := make(map[string]bool)
			count, running, settled, actions, failed := 0, 0, 0, 0, 0
			for _, g := range p.Groups {
				if g.Parent == "" {
					count += g.Total
					running += g.Executing
					settled += g.Settled
					actions += g.Attention
					failed += g.Failed
				}
				for _, id := range g.Agents {
					if seen[id] {
						t.Fatalf("duplicate group membership for %s", id)
					}
					seen[id] = true
				}
			}
			for _, row := range p.Agents {
				if !seen[row.ID] {
					t.Fatalf("missing %s", row.ID)
				}
				if row.Failed {
					failed--
				}
				if row.Executing {
					running--
				}
				if row.Settled {
					settled--
				}
				if row.Attention != "" {
					actions--
				}
			}
			if count != n || running != 0 || settled != 0 || actions != 0 || failed != 0 {
				t.Fatalf("inconsistent group counts %d %d %d %d %d", count, running, settled, actions, failed)
			}
		}
	}
}

func TestMonitorsSharePollAndRecover(t *testing.T) {
	v := scaletest.Scenario{Agents: 100}.View(0)
	var calls atomic.Int32
	wake := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rev := calls.Add(1)
		copy := *v
		if rev > 1 {
			select {
			case <-wake:
			case <-r.Context().Done():
				return
			}
			copy.Version++
		}
		json.NewEncoder(w).Encode(copy)
	}))
	defer upstream.Close()
	c, err := api.New(upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	dashboard := httptest.NewServer(Handler(c, Options{}))
	defer dashboard.Close()
	viewer, err := api.New(dashboard.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	var page Page
	if err := viewer.Monitor(t.Context(), v.Run.ID, 0, 0, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.PlacementNodes) == 0 || len(page.Groups) == 0 {
		t.Fatal("lost group or placement metadata")
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			var p Page
			if err := viewer.Monitor(t.Context(), v.Run.ID, page.Version, 3*time.Second, &p); err != nil || p.Version != 2 || len(p.Agents) != 100 {
				t.Errorf("watch got version %d, %d agents, %v", p.Version, len(p.Agents), err)
			}
		})
	}
	close(wake)
	wg.Wait()
	if got := calls.Load(); got != 2 {
		t.Fatalf("made %d calls for two frames", got)
	}
}

func TestMonitorCancellationAndServerRestart(t *testing.T) {
	v := scaletest.Scenario{Agents: 8}.View(0)
	polling := make(chan struct{})
	detached := make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			reply(w, v)
		case 2:
			close(polling)
			<-r.Context().Done()
			close(detached)
		default:
			next := *v
			next.Version++
			reply(w, &next)
		}
	}))
	defer upstream.Close()
	c, err := api.New(upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(c, Options{})
	dashboard := httptest.NewServer(h)
	defer dashboard.Close()
	viewer, err := api.New(dashboard.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	var initial Page
	// A restarted server can be behind the last version a monitor saw.
	if err := viewer.Monitor(t.Context(), v.Run.ID, 100, time.Minute, &initial); err != nil || initial.Version != v.Version {
		t.Fatalf("after restart: version %d, err %v", initial.Version, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- viewer.Monitor(ctx, v.Run.ID, initial.Version, time.Minute, new(Page))
	}()
	select {
	case <-polling:
	case err := <-done:
		t.Fatalf("poll ended before cancellation: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not start")
	}
	// A late viewer should get the current frame without inheriting the wait.
	quick, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	var p Page
	if err := viewer.Monitor(quick, v.Run.ID, 0, 0, &p); err != nil || p.Version != initial.Version {
		t.Fatalf("late viewer: version %d, err %v", p.Version, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled viewer: %v", err)
	}
	// The client can return before the dashboard receives cancellation.
	// A new viewer joining before detachment should share the existing poll.
	// Verify that the last viewer actually canceled it before testing recovery.
	select {
	case <-detached:
	case <-quick.Done():
		t.Fatal("upstream poll did not end after the last viewer left")
	}
	var resumed Page
	if err := viewer.Monitor(quick, v.Run.ID, initial.Version, time.Second, &resumed); err != nil || resumed.Version != initial.Version+1 || calls.Load() != 3 {
		t.Fatalf("monitor failed to resume: version %d, err %v, %d calls", resumed.Version, err, calls.Load())
	}
}

func TestMonitorSurvivesLeaderCancel(t *testing.T) {
	v := scaletest.Scenario{Agents: 16}.View(0)
	polling := make(chan struct{})
	wake := make(chan struct{})
	var calls atomic.Int32
	var aborted atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		cp := *v
		if n == 2 {
			close(polling)
			select {
			case <-wake:
				cp.Version++
			case <-r.Context().Done():
				aborted.Store(true)
				return
			}
		}
		reply(w, &cp)
	}))
	defer upstream.Close()
	c, err := api.New(upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	h := &handler{watches: make(map[model.RunID]*watch), c: c, o: Options{Now: time.Now}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ui/runs/{run}", h.run)
	dashboard := httptest.NewServer(mux)
	defer dashboard.Close()
	viewer, err := api.New(dashboard.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	var initial Page
	if err := viewer.Monitor(t.Context(), v.Run.ID, 0, 0, &initial); err != nil {
		t.Fatal(err)
	}

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	defer cancelLeader()
	leaderDone := make(chan error, 1)
	go func() {
		leaderDone <- viewer.Monitor(leaderCtx, v.Run.ID, initial.Version, 5*time.Second, new(Page))
	}()
	select {
	case <-polling:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream poll did not start")
	}

	// Join two follower viewers on the same in-flight poll.
	followerErrs := make(chan error, 2)
	followerPages := make(chan Page, 2)
	for range 2 {
		go func() {
			var p Page
			err := viewer.Monitor(t.Context(), v.Run.ID, initial.Version, 5*time.Second, &p)
			followerPages <- p
			followerErrs <- err
		}()
	}
	// Client cancellation can return before the HTTP handler has detached.
	// Observe both transitions on the original poll under the handler lock.
	var flight *pollFlight
	waitForViewers := func(want int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			h.mu.Lock()
			slot := h.watches[v.Run.ID]
			if slot == nil || slot.current == nil || slot.current.version != initial.Version ||
				slot.inflight == nil || (flight != nil && slot.inflight != flight) {
				h.mu.Unlock()
				t.Fatalf("lost original frame or poll while waiting for %d viewers", want)
			}
			flight = slot.inflight
			got := flight.waiters
			h.mu.Unlock()
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("shared poll has %d viewers, want %d", got, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitForViewers(3)
	cancelLeader()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}
	waitForViewers(2)

	close(wake)
	for range 2 {
		if err := <-followerErrs; err != nil {
			t.Fatalf("follower err = %v", err)
		}
		if p := <-followerPages; p.Version != initial.Version+1 {
			t.Fatalf("follower version = %d, want %d", p.Version, initial.Version+1)
		}
	}
	if aborted.Load() {
		t.Fatal("upstream poll was aborted when followers were still waiting")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2", got)
	}
}
