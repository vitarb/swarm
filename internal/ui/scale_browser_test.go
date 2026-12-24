package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/scaletest"
)

// Exercise the real UI handler over loopback. The upstream control plane is
// seeded so the screenshot, selected workers and attention targets are repeatable.
func TestWebScale(t *testing.T) {
	for _, tc := range []struct {
		agents, runs int
	}{
		{2000, 1},
		{40, 50},
		{5000, 1},
	} {
		t.Run(fmt.Sprintf("%dx%d", tc.runs, tc.agents), func(t *testing.T) {
			cfg := scaletest.Scenario{Agents: tc.agents, AllRunning: tc.agents == 5000}
			srv := scaleBrowserServer(t, cfg, tc.runs)
			defer srv.Close()
			runBrowser(t, "web_scale.py", srv.URL, strconv.Itoa(tc.agents), strconv.Itoa(tc.runs))
		})
	}
}

func scaleBrowserServer(t *testing.T, cfg scaletest.Scenario, runs int) *httptest.Server {
	t.Helper()
	summaries := cfg.Summaries(runs)
	nodes := cfg.Nodes()
	views := make(map[model.RunID]*api.RunView)
	logs := make(map[model.AttemptID]scaleLog)
	samples := scaleLogs()
	for i := range runs {
		v := cfg.View(i)
		views[v.Run.ID] = v
		for j, task := range v.Run.Order {
			if a := v.Run.Tasks[task].Current(); a != nil {
				logs[a.ID] = samples[j%len(samples)]
			}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs", func(w http.ResponseWriter, r *http.Request) {
		reply(w, summaries)
	})
	started := time.Now()
	mux.HandleFunc("GET /v1/runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		base := views[model.RunID(r.PathValue("run"))]
		if base == nil {
			http.NotFound(w, r)
			return
		}
		v := *base
		v.Version = uint64(time.Since(started)/frameInterval) + 1
		v.Live = maps.Clone(base.Live)
		for id, live := range v.Live {
			live.Progress.LastAction = fmt.Sprintf("Edit: %s · batch %d", logs[id].file, v.Version)
			v.Live[id] = live
		}
		reply(w, v)
	})
	mux.HandleFunc("GET /v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nodes)
	})
	mux.HandleFunc("GET /v1/attempts/{attempt}/logs/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("name") != "stream" {
			return
		}
		log, ok := logs[model.AttemptID(r.PathValue("attempt"))]
		if !ok {
			http.NotFound(w, r)
			return
		}
		// Grow the log independently of the page watch. Live previews must
		// advance the byte cursor without replacing the snippet or selection.
		var buf bytes.Buffer
		buf.Write(log.data)
		const cadence = 2 * time.Second
		enc := json.NewEncoder(&buf)
		for i := 1; i <= int(time.Since(started)/cadence); i++ {
			enc.Encode(api.LogEvent{T: scaletest.Now.Add(time.Duration(i) * cadence),
				Kind: "tool_start", Tool: "test", Summary: fmt.Sprintf("Checking segment %d", i)})
		}
		data := buf.Bytes()
		w.Header().Set("Swarm-Log-Size", strconv.Itoa(len(data)))
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		if 0 <= off && off < len(data) {
			w.Write(data[off:])
		}
	})

	srv := httptest.NewServer(mux)
	c, err := api.New(srv.URL, "")
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	mux.Handle("/", Handler(c, Options{Version: "synthetic", Now: func() time.Time { return scaletest.Now.Add(time.Since(started)) }}))
	return srv
}

// Each preview starts partway through a long line. The next event must
// still render with its exact code, including non-ASCII and angle brackets.
type scaleLog struct {
	file string
	data []byte
}

func scaleLogs() []scaleLog {
	var logs []scaleLog
	for _, edit := range []struct{ file, code string }{
		{"index/build.go", `func (s *Shard) build(batch []Doc) error {
    for _, doc := range batch {
        terms := tokenize(doc.Text)
        s.postings.add(terms, doc.ID)
    }
    return s.flush()
}`},
		{"ingest/stream.go", `func ingest(ctx context.Context, src Source) error {
    for src.Next(ctx) {
        if err := enqueue(src.Doc()); err != nil {
            return err
        }
    }
    return src.Err()
}`},
		{"index/merge.go", `func merge(a, b []DocID) []DocID {
    out := make([]DocID, 0, len(a)+len(b))
    for len(a) > 0 && len(b) > 0 {
        if a[0] < b[0] {
            out = append(out, a[0])
            a = a[1:]
        }`},
		{"query/tokenizer_test.go", `func TestUnicode(t *testing.T) {
    got := tokenize("München · Zürich")
    want := []string{"münchen", "zürich"}
    if !slices.Equal(got, want) {
        t.Errorf("tokens = %q", got)
    }
}`},
		{"index/compact.go", `func commit(dir string, seq uint64) error {
    file := filepath.Join(dir, "position")
    if err := writeSeq(file+".tmp", seq); err != nil {
        return err
    }
    return os.Rename(file+".tmp", file)
}`},
		{"index/unique.go", `func unique(ids []DocID) []DocID {
    if len(ids) < 2 {
        return ids
    }
    slices.Sort(ids)
    return slices.Compact(ids)
}`},
	} {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.Encode(api.LogEvent{T: scaletest.Now, Kind: "tool_end", Output: "\x1b[32m" + strings.Repeat("x", 70000) + "\x1b[0m"})
		enc.Encode(api.LogEvent{T: scaletest.Now, Kind: "tool_start", Tool: "edit", File: edit.file, Code: edit.code, Summary: "Editing " + edit.file})
		logs = append(logs, scaleLog{edit.file, buf.Bytes()})
	}
	return logs
}
