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
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			close(polling)
			<-r.Context().Done()
			return
		}
		reply(w, v)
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
	if err := viewer.Monitor(quick, v.Run.ID, initial.Version, time.Second, new(Page)); err != nil || calls.Load() < 3 {
		t.Fatalf("monitor failed to resume: %v, %d calls", err, calls.Load())
	}
}
