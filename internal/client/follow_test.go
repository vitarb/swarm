package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestFollowLog(t *testing.T) {
	start := `{"t":"2026-01-01T00:00:00Z","kind":"init","summary":"fake"}` + "\n"
	tool := `{"t":"2026-01-01T00:00:12Z","kind":"tool_start","tool":"Read","summary":"café"}` + "\n"
	split := strings.Index(tool, "é") + 1
	part, rest := tool[:split], tool[split:]
	first := start + part
	second := rest + `{"t":"2026-01-01T00:00:13Z","kind":"tool_end","tool":"Read"}` + "\n"
	last := `{"t":"2026-01-01T00:00:15Z","kind":"tool_end","tool":"Bash","error":true,"summary":"exit 1"}` + "\n" + `{"kind":`
	tail := strings.Repeat("x", stderrTail-len("failure\n")) + "failure\n"
	stderr := "old stderr\n" + tail
	replies := []struct {
		name, wait, data string
		offset, size     int64
	}{
		{api.LogStream, "20", first, 0, int64(len(first))},
		{api.LogStream, "20", "", int64(len(first)), int64(len(first))},
		{api.LogStream, "20", second, int64(len(first)), int64(len(first + second))},
		{api.LogStream, "20", "", int64(len(first + second)), int64(len(first + second))},
		{api.LogStream, "", last, int64(len(first + second)), int64(len(first + second + last))},
		{api.LogStderr, "", "", math.MaxInt64, int64(len(stderr))},
		{api.LogStderr, "", tail, int64(len(stderr) - stderrTail), int64(len(stderr))},
	}

	var calls atomic.Int32
	var views atomic.Int32
	s := followTestSession(t, func() api.RunView {
		if views.Add(1) < 3 {
			return followTestView(model.StateRunning, model.PhaseRunning)
		}
		return followTestView(model.StateFailed, model.PhaseFinished)
	}, func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(replies) {
			t.Errorf("unexpected log request %s", r.URL)
			http.Error(w, "unexpected log request", http.StatusBadRequest)
			return
		}
		reply := replies[i]
		q := r.URL.Query()
		if r.URL.Path != api.RouteLogGet.Expand("aaa", reply.name) ||
			q.Get(api.ParamOffset) != strconv.FormatInt(reply.offset, 10) || q.Get(api.ParamWait) != reply.wait {
			t.Errorf("log request %d was %s, want %s at offset %d and wait %q", i, r.URL, reply.name, reply.offset, reply.wait)
		}
		w.Header().Set(api.HeaderLogSize, strconv.FormatInt(reply.size, 10))
		io.WriteString(w, reply.data)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out strings.Builder
	if err := s.FollowLog(ctx, "a1", &out); err != nil {
		t.Fatal(err)
	}
	if got := int(calls.Load()); got != len(replies) || views.Load() != 3 {
		t.Errorf("read logs %d times and run view %d times", got, views.Load())
	}
	stream, errLog, ok := strings.Cut(out.String(), "--- stderr ---\n")
	want := "    +0s  start       fake\n   +12s  tool        Read  café\n   +15s  tool failed Bash  exit 1\n{\"kind\":\n"
	if stream != want {
		t.Errorf("stream = %q, want %q", stream, want)
	}
	if !ok || errLog != tail {
		t.Errorf("expected the last %d stderr bytes, got %d", len(tail), len(errLog))
	}
}

func TestFollowLogDone(t *testing.T) {
	s := followTestSession(t, func() api.RunView {
		v := followTestView(model.StateDone, model.PhaseFinished)
		task := v.Run.Task("a1")
		task.Winner = "aaa"
		task.Attempts = append(task.Attempts, &model.Attempt{ID: "bbb", Task: "a1", Phase: model.PhaseRunning})
		return v
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.RouteLogGet.Expand("aaa", api.LogStream) || r.URL.Query().Has(api.ParamWait) {
			t.Errorf("expected the winning attempt's log without waiting, got %s", r.URL)
		}
		line := "done\n"
		w.Header().Set(api.HeaderLogSize, strconv.Itoa(len(line)))
		io.WriteString(w, line)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out strings.Builder
	if err := s.FollowLog(ctx, "a1", &out); err != nil || out.String() != "done\n" {
		t.Errorf("FollowLog = %q, %v", out.String(), err)
	}
}

func TestFollowLogCancellation(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := followTestSession(t, func() api.RunView {
		return followTestView(model.StateRunning, model.PhaseRunning)
	}, func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.Query().Has(api.ParamWait) {
			t.Errorf("expected a long-poll, got %s", r.URL)
		}
		cancel()
		<-r.Context().Done()
	})
	if err := s.FollowLog(ctx, "a1", io.Discard); err != nil {
		t.Errorf("FollowLog after cancellation: %v", err)
	}
}

func TestFollowLogUnstartedAndUnknown(t *testing.T) {
	s := followTestSession(t, func() api.RunView {
		return followTestView(model.StatePlaced, model.PhasePlaced)
	}, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected log request %s", r.URL)
		http.Error(w, "unexpected log request", http.StatusBadRequest)
	})
	if err := s.FollowLog(t.Context(), "a1", io.Discard); err == nil || !strings.Contains(err.Error(), "has not started yet (placed)") {
		t.Errorf("FollowLog for an unstarted agent: %v", err)
	}
	if err := s.FollowLog(t.Context(), "missing", io.Discard); !errors.Is(err, ErrUnknownAgent) {
		t.Errorf("FollowLog for an unknown agent: %v", err)
	}
}

func followTestView(state model.TaskState, phase model.AttemptPhase) api.RunView {
	task := &model.Task{Spec: model.TaskSpec{ID: "a1", Kind: model.KindAgent}, State: state}
	a := &model.Attempt{ID: "aaa", Task: "a1", Phase: phase}
	if phase == model.PhaseRunning || phase == model.PhaseFinished {
		a.Started = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	task.Attempts = []*model.Attempt{a}
	return api.RunView{Run: &model.Run{
		ID: "r1", Order: []model.TaskID{"a1"}, Tasks: map[model.TaskID]*model.Task{"a1": task},
	}}
}

func followTestSession(t *testing.T, view func() api.RunView, logs http.HandlerFunc) *Session {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(api.RouteRuns.Path, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[{"id":"r1"}]`)
	})
	mux.HandleFunc(api.RouteRun.Path, func(w http.ResponseWriter, _ *http.Request) {
		if err := json.NewEncoder(w).Encode(view()); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc(api.RouteLogGet.Path, logs)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	c, err := api.New(server.URL, "", api.WithTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return &Session{id: "test", api: c, views: map[model.RunID]*api.RunView{}}
}
