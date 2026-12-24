package tui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/ui"
)

func streamRunner(t *testing.T, handler http.HandlerFunc, rows ...ui.Row) *runner {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/attempts/{attempt}/logs/{name}", handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := api.New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	r := newRunner(Config{API: c, RunID: "run", Interval: time.Hour})
	r.page = &ui.Page{Agents: rows}
	return r
}

func TestStreamLongTail(t *testing.T) {
	ag := makeRow("live", "running", false)
	ag.Attempt = "first"
	prefix := strings.Repeat(`{"kind":"message","summary":"`+strings.Repeat("x", 480)+"\"}\n", 8192)
	code := `{"kind":"tool_start","file":"stream.go","code":"\n  tail()\n"}` + "\n"
	partial := `{"kind":"message","summary":"one`
	body := prefix + code + partial
	var mu sync.Mutex
	var offsets []int
	r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
		offset, _ := strconv.Atoi(req.URL.Query().Get(api.ParamOffset))
		mu.Lock()
		offsets = append(offsets, offset)
		data := body
		mu.Unlock()
		w.Header().Set(api.HeaderLogSize, strconv.Itoa(len(data)))
		_, _ = io.WriteString(w, data[offset:])
	}, ag)
	r.tailAgent(t.Context(), ag, 0, nil)
	mu.Lock()
	if len(offsets) != 2 || offsets[1] < len(prefix)/2 {
		t.Errorf("expected a seek to the recent log, got offsets %v", offsets)
	}
	body += ` two"}` + "\n" + `{"kind":"result","summary":"done"}`
	mu.Unlock()

	first := r.streams[ag.ID]
	if first.Offset != int64(len(prefix)+len(code)) || first.drained || first.ToolCalls != 1 || first.errText != "" {
		t.Fatalf("live offset=%d tools=%d drained=%v err=%q", first.Offset, first.ToolCalls, first.drained, first.errText)
	}
	if first.LatestFile != "stream.go" || len(first.LatestCode) != 1 || first.LatestCode[0] != "  tail()" {
		t.Fatalf("latest code %q %q", first.LatestFile, first.LatestCode)
	}
	ag.Settled = true
	r.page.Agents[0] = ag
	r.tailAgent(t.Context(), ag, 0, nil)
	final := r.streams[ag.ID]
	mu.Lock()
	defer mu.Unlock()
	if offsets[len(offsets)-1] != len(prefix)+len(code) || final.Offset != int64(len(body)) || !final.drained {
		t.Fatalf("offsets=%v final=%d drained=%v", offsets, final.Offset, final.drained)
	}
	n := len(final.Events)
	if n < 2 || final.Events[n-2].Summary != "one two" || final.Events[n-1].Summary != "done" || final.ToolCalls != 1 {
		t.Fatal("lost final partial line or repeated tool call")
	}
}

func TestStreamInterruptedTransfer(t *testing.T) {
	ag := makeRow("review", "done", true)
	ag.Attempt = "reviewed"
	first := `{"kind":"tool_start","summary":"first"}` + "\n"
	body := first + `{"kind":"result","summary":"second"}`
	r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
		offset, _ := strconv.Atoi(req.URL.Query().Get(api.ParamOffset))
		w.Header().Set(api.HeaderLogSize, strconv.Itoa(len(body)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)-offset))
		if offset == 0 {
			_, _ = io.WriteString(w, body[:len(body)-2])
			return
		}
		_, _ = io.WriteString(w, body[offset:])
	}, ag)
	r.tailAgent(t.Context(), ag, 0, nil)
	if st := r.streams[ag.ID]; st.Offset != int64(len(first)) || st.errText == "" || st.drained {
		t.Fatalf("after interrupted read: %+v", st)
	}
	r.tailAgent(t.Context(), ag, 0, nil)
	if st := r.streams[ag.ID]; st.Offset != int64(len(body)) || !st.drained || st.errText != "" || len(st.Events) != 2 || st.ToolCalls != 1 {
		t.Fatalf("after retry: %+v", st)
	}
}

func TestStreamConcurrentPollAndSwitch(t *testing.T) {
	slow, fast := makeRow("slow", "running", false), makeRow("fast", "running", false)
	slow.Attempt, fast.Attempt = "blocked", "ready"
	started, canceled := make(chan struct{}), make(chan struct{})
	r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.PathValue("attempt") == "blocked" {
			close(started)
			<-req.Context().Done()
			close(canceled)
			return
		}
		body := `{"kind":"message","summary":"active"}` + "\n"
		w.Header().Set(api.HeaderLogSize, strconv.Itoa(len(body)))
		_, _ = io.WriteString(w, body)
	}, slow, fast)
	r.sel.id = slow.ID
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	updates := make(chan struct{}, 1)
	wg.Go(func() { r.tailLogs(ctx, updates) })
	defer func() { cancel(); wg.Wait() }()
	notify(r.logsWake)
	deadline := time.After(time.Second)
	select {
	case <-started:
	case <-deadline:
		t.Fatal("slow read never started")
	}
	select {
	case <-updates:
		if st := r.snapshot(time.Now()).Streams[fast.ID]; st == nil || len(st.Events) != 1 {
			t.Fatal("first update missing ready log")
		}
	case <-deadline:
		t.Fatal("slow first read blocked ready log")
	}
	r.mu.Lock()
	r.switchRunLocked("next")
	r.mu.Unlock()
	select {
	case <-canceled:
	case <-deadline:
		t.Fatal("switch left old read running")
	}
	r.mu.Lock()
	fast.Attempt = "new"
	r.page = &ui.Page{Agents: []ui.Row{fast}}
	r.mu.Unlock()
	notify(r.logsWake)
	if !waitFor(time.Second, func() bool {
		streams := r.snapshot(time.Now()).Streams
		return len(streams) == 1 && streams[fast.ID] != nil && streams[fast.ID].AttemptID == fast.Attempt
	}) {
		t.Fatal("new run did not replace old streams")
	}
}

func TestStreamRetryDuringRead(t *testing.T) {
	ag := makeRow("same", "running", false)
	ag.Attempt = "before"
	started, release := make(chan struct{}), make(chan struct{})
	r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
		id := req.PathValue("attempt")
		if id == "before" {
			close(started)
			select {
			case <-release:
			case <-req.Context().Done():
				return
			}
		}
		body := `{"kind":"message","summary":"` + id + `"}` + "\n"
		w.Header().Set(api.HeaderLogSize, strconv.Itoa(len(body)))
		_, _ = io.WriteString(w, body)
	}, ag)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { r.tailAgent(ctx, ag, 0, nil) })
	defer func() { cancel(); wg.Wait() }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("old read never started")
	}
	retry := ag
	retry.Attempt = "after"
	r.mu.Lock()
	r.page = &ui.Page{Agents: []ui.Row{retry}}
	r.mu.Unlock()
	r.tailAgent(ctx, retry, 0, nil)
	close(release)
	wg.Wait()
	if st := r.streams[ag.ID]; st == nil || len(st.Events) != 1 || st.Events[0].Summary != "after" {
		t.Fatalf("old log replaced the retry: %+v", st)
	}
}

func TestStreamFailedAttemptStderr(t *testing.T) {
	ag := makeRow("build", "failed", true)
	ag.Attempt = "attempt"
	t.Run("retry only stderr after draining the stream", func(t *testing.T) {
		var streams, errs atomic.Int32
		r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
			if req.PathValue("name") == api.LogStream {
				streams.Add(1)
				w.Header().Set(api.HeaderLogSize, "0")
				return
			}
			offset, _ := strconv.Atoi(req.URL.Query().Get(api.ParamOffset))
			if offset == 0 && errs.Add(1) == 1 {
				http.Error(w, "interrupted", http.StatusServiceUnavailable)
				return
			}
			body := strings.Repeat("x", 20<<10) + "FATAL\n"
			w.Header().Set(api.HeaderLogSize, strconv.Itoa(len(body)))
			io.WriteString(w, body[offset:])
		}, ag)
		r.tailAgent(t.Context(), ag, 0, nil)
		if rows, _ := r.tailTargets(); len(rows) != 1 {
			t.Fatal("failed stderr request will never retry")
		}
		r.tailAgent(t.Context(), ag, 0, nil)
		if rows, _ := r.tailTargets(); len(rows) != 0 || streams.Load() != 1 || errs.Load() != 2 {
			t.Fatalf("unnecessary reads: queued=%d stream=%d stderr=%d", len(rows), streams.Load(), errs.Load())
		}
		if got := strings.Join(r.streams[ag.ID].Stderr, ""); !strings.HasSuffix(got, "FATAL") || len(got) > 16<<10 {
			t.Fatal("a long line lost its final error")
		}
	})
	t.Run("stderr visible when the stream fails", func(t *testing.T) {
		r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
			if req.PathValue("name") == api.LogStream {
				http.Error(w, "interrupted", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set(api.HeaderLogSize, "5")
			io.WriteString(w, "FATAL")
		}, ag)
		r.tailAgent(t.Context(), ag, 0, nil)
		press(r, 'l')
		got := Render(r.snapshot(time.Now()), Options{}, 90, 18)
		if !strings.Contains(got, "Unable to refresh log") || !strings.Contains(got, "FATAL") {
			t.Fatalf("expected both errors in Log:\n%s", got)
		}
	})
}

func TestStreamPriorAttemptRetry(t *testing.T) {
	ag := makeRow("build", "done", true)
	ag.Attempt = "new"
	ag.Attempts = []ui.Bar{{ID: "old", Outcome: "failed"}, {ID: "new", Outcome: "done"}}
	for _, failed := range []string{api.LogStream, api.LogStderr} {
		t.Run(failed, func(t *testing.T) {
			var failures, successes atomic.Int32
			r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
				if req.PathValue("name") == failed {
					if failures.Add(1) == 1 {
						http.Error(w, "transient", http.StatusServiceUnavailable)
						return
					}
				} else {
					successes.Add(1)
				}
				w.Header().Set(api.HeaderLogSize, "0")
			}, ag)
			press(r, 'l')
			press(r, '[')
			var wg sync.WaitGroup
			defer wg.Wait()
			var p previewLoader
			now := time.Now()
			for i := range 3 {
				s := r.snapshot(now.Add(time.Duration(i) * runWait))
				p.update(t.Context(), &wg, r.cfg.API, &s, s.layout(Options{}, 100, 20))
				if p.done != nil {
					p.finish(<-p.done, s.Now)
				}
			}
			if failures.Load() != 2 || successes.Load() != 1 {
				t.Errorf("wanted only %s retried, got %d reads there and %d on the other log", failed, failures.Load(), successes.Load())
			}
		})
	}
}

func TestStreamCancellationOnPageTurn(t *testing.T) {
	rows := gridSnapshot(12).Page.Agents
	for i := range rows {
		rows[i].Attempt = rows[i].ID
	}
	started, canceled := make(chan string, 12), make(chan string, 12)
	r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
		id := req.PathValue("attempt")
		started <- id
		<-req.Context().Done()
		canceled <- id
	}, rows...)
	r.hideSidebar = true
	r.resize(48, 12) // a single visible live tile
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { r.tailLogs(ctx, nil) })
	defer func() { cancel(); wg.Wait() }()
	await := func(ch chan string, want string) {
		t.Helper()
		select {
		case id := <-ch:
			if id != want {
				t.Fatalf("stream %s, want %s", id, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timeout waiting for %s", want)
		}
	}
	await(started, rows[0].ID)
	pressKeys(t, r, keyRight)
	await(canceled, rows[0].ID)
	await(started, rows[1].ID)
}
