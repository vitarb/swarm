package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

const inferenceSelector = "local/qwen"

// Use a private Pi registry and a direct llama.cpp profile. A single probe
// gives the poll worker a real snapshot without starting any harnesses.
func inferenceWorker(t *testing.T, selector string, chat http.HandlerFunc) *Node {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /props", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"model_alias":"qwen","model_path":"qwen.gguf","total_slots":1,"endpoint_slots":true,"is_sleeping":false}`)
	})
	mux.HandleFunc("GET /slots", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `[{"id":0,"is_processing":false}]`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("autoload") != "false" {
			t.Error("inference request could trigger model loading")
		}
		io.Copy(io.Discard, r.Body)
		chat(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	home := t.TempDir()
	write := func(path, data string) {
		t.Helper()
		path = filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".pi/agent/models.json", fmt.Sprintf(`{"providers":{"local":{"baseUrl":"%s/v1","models":[{"id":"qwen"}]}}}`, srv.URL))
	write(".config/local-model/profiles/qwen.toml", fmt.Sprintf(`backend = "llama.cpp"
provider = "local"
host = "127.0.0.1"
port = %d
model = "qwen.gguf"
api_aliases = ["qwen"]
`, srv.Listener.Addr().(*net.TCPAddr).Port))
	n := &Node{ctx: t.Context(), id: "titles", epoch: 1, kicks: make(chan struct{}, 1)}
	n.o.Config.SummaryModel = selector
	n.o.Getenv = func(key string) string {
		if key == "HOME" {
			return home
		}
		return ""
	}
	t.Cleanup(n.wg.Wait)
	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	n.goDo(func() { n.probeModels(ctx) })
	select {
	case <-n.kicks:
		cancel()
		n.wg.Wait()
	case <-time.After(2 * time.Second):
		t.Fatal("model discovery did not wake the poll")
	}
	want := api.InferenceModel{
		Model: inferenceSelector, State: api.ModelReady, Slots: 1,
		Summary: selector == inferenceSelector, SupportsHistory: selector == inferenceSelector,
	}
	if !slices.Equal(n.models, []api.InferenceModel{want}) {
		t.Fatalf("model report %+v, want %+v", n.models, want)
	}
	return n
}

func TestNodeTitlePollDelivery(t *testing.T) {
	e := newEnv(t, false)
	info := api.NodeInfo{Protocol: api.ProtocolVersion, Epoch: 1, CPU: 4, MemoryMiB: 4096,
		Harnesses: map[string]api.HarnessStatus{"fake": {Ready: true, Installed: true}}}
	if _, err := e.lead.Register(e.ctx, "worker", info); err != nil {
		t.Fatal(err)
	}
	spec := testSpec()
	spec.Goal = "Render tasks"
	run := e.createRun(spec)
	e.declare(run, api.TaskRequest{ID: "a", Title: spec.Goal, Prompt: "render rows"},
		api.TaskRequest{ID: "b", Title: "Measure usage", Prompt: "read counters"})

	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	n := inferenceWorker(t, inferenceSelector, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-r.Context().Done():
		case <-release:
			io.WriteString(w, `{"model":"qwen","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Show task usage"}}]}`)
		}
	})
	n.client = e.lead
	info.Harnesses = map[string]api.HarnessStatus{"pi": {Ready: true, Installed: true, Models: []string{inferenceSelector}}}
	if _, err := n.client.Register(e.ctx, n.id, info); err != nil {
		t.Fatal(err)
	}
	poll := func(wait int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(n.ctx, 2*time.Second)
		defer cancel()
		if _, err := n.poll(ctx, wait, false); err != nil {
			t.Fatal(err)
		}
	}
	poll(0) // report inventory
	if err := e.lead.RequestTitle(e.ctx, run); err != nil {
		t.Fatal(err)
	}
	poll(0) // take the offer
	select {
	case <-started:
	case <-time.After(api.TitleBudget):
		t.Fatal("title generation did not start")
	}
	poll(0) // the server repeats the same offer while generation is in flight
	// Let generation finish only once the next long poll has left the node.
	// Its kick must interrupt that poll so the result can be delivered.
	gate := func(*http.Request) bool { close(release); return false }
	e.gate.Store(&gate)
	poll(defaultPollSeconds)
	e.gate.Store(nil)
	n.wg.Wait()
	poll(0)
	view, err := e.lead.Run(e.ctx, run, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := api.RunTitle{Text: "Show task usage", Model: inferenceSelector, Node: n.id}
	if view.Title == nil || *view.Title != want || calls.Load() != 1 || n.inference != nil {
		t.Fatalf("published %+v, generated %d times, unacknowledged %+v", view.Title, calls.Load(), n.inference)
	}
}

func titleJob(id string) *api.TitleJob {
	return &api.TitleJob{
		ID: id, Model: inferenceSelector, BudgetMS: api.TitleBudget.Milliseconds(),
		Titles: []string{"List tasks", "Show usage"},
	}
}

func TestNodeInferenceRequiresOptIn(t *testing.T) {
	for _, selector := range []string{"", "other/qwen"} {
		n := inferenceWorker(t, selector, func(http.ResponseWriter, *http.Request) {
			t.Error("started inference without an exact opt-in")
		})
		for _, offer := range []*api.PollResponse{{Title: titleJob("job")}, {Summary: summaryJob()}} {
			n.offerInference(offer)
			n.wg.Wait()
			if n.inference != nil {
				t.Errorf("accepted inference offer with summary_model = %q", selector)
			}
		}
	}
}

func TestNodeTitleYieldsToWork(t *testing.T) {
	started, cancelled := make(chan struct{}), make(chan struct{})
	n := inferenceWorker(t, inferenceSelector, func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(cancelled)
	})
	job := titleJob("job")
	start := time.Now()
	n.offerInference(&api.PollResponse{Title: job})
	select {
	case <-started:
	case <-time.After(api.TitleBudget):
		t.Fatal("title generation did not start")
	}
	n.offerInference(&api.PollResponse{Title: job, Assignments: []api.Assignment{{Attempt: "r1-1"}}})
	select {
	case <-cancelled:
	case <-time.After(api.TitleBudget):
		t.Fatal("assignment left the request running")
	}
	n.wg.Wait()
	if time.Since(start) >= api.TitleBudget || n.inference != nil {
		t.Fatalf("assignment did not immediately discard the offer, pending %+v", n.inference)
	}
}

const summaryText = "The report counts 159 slot-seconds, but the audit found 103 after merging overlaps."

func summaryJob() *api.SummaryJob {
	return &api.SummaryJob{
		ID: "observation", Model: inferenceSelector, BudgetMS: api.SummaryBudget.Milliseconds(),
		Inputs: []api.SummaryInput{
			{Agent: "report", Title: "Measure runtime", Event: "Published report", Excerpt: "The report counts 159 slot-seconds including overlaps."},
			{Agent: "audit", Title: "Verify runtime", Event: "Published audit", Excerpt: "The audit found 103 slot-seconds after merging overlaps."},
		},
	}
}

func writeSummary(w http.ResponseWriter) {
	fmt.Fprintf(w, `{"model":"qwen","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"[1,2] %s"}}]}`, summaryText)
}

func TestNodeSummaryPollDelivery(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	n := inferenceWorker(t, inferenceSelector, func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-req.Context().Done():
		case <-release:
			writeSummary(w)
		}
	})
	job := summaryJob()
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req api.PollRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if !slices.Equal(req.Inference, n.models) || req.Title != nil {
			t.Errorf("inventory %+v, unexpected title %+v", req.Inference, req.Title)
		}
		// Repeat the job both during generation and after the first report.
		// Only an empty offer acknowledges delivery.
		i := polls.Add(1)
		if i == 3 || i == 4 {
			if s := req.Summary; s == nil || s.ID != job.ID || s.Text != summaryText || !slices.Equal(s.Sources, []int{1, 2}) {
				t.Errorf("poll %d summary %+v", i, s)
			}
		} else if req.Summary != nil {
			t.Errorf("poll %d unexpected summary %+v", i, req.Summary)
		}
		var resp api.PollResponse
		if i <= 3 {
			resp.Summary = job
		}
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()
	var err error
	n.client, err = api.New(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	poll := func() {
		t.Helper()
		if _, err := n.poll(t.Context(), 0, false); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	select {
	case <-started:
	case <-time.After(api.SummaryBudget):
		t.Fatal("history generation did not start")
	}
	poll()
	close(release)
	n.wg.Wait()
	poll()
	poll()
	poll()
	n.wg.Wait()
	if calls.Load() != 1 || n.inference != nil {
		t.Fatalf("generated %d times, pending %+v", calls.Load(), n.inference)
	}
}

func TestNodeInferenceRevocation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		revoke func(*api.PollResponse)
	}{
		{"withdrawn", func(r *api.PollResponse) { r.Summary = nil }},
		{"drain", func(r *api.PollResponse) { r.Drain = true }},
		{"assignment", func(r *api.PollResponse) { r.Assignments = []api.Assignment{{Attempt: "other"}} }},
		{"mixed", func(r *api.PollResponse) { r.Title = titleJob("another") }},
		{"no budget", func(r *api.PollResponse) { r.Summary.BudgetMS = 0 }},
		{"wrong selector", func(r *api.PollResponse) { r.Summary.Model = "other/qwen" }},
		{"missing id", func(r *api.PollResponse) { r.Summary.ID = "" }},
		{"missing inputs", func(r *api.PollResponse) { r.Summary.Inputs = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, canceled := make(chan struct{}), make(chan struct{})
			n := inferenceWorker(t, inferenceSelector, func(_ http.ResponseWriter, r *http.Request) {
				close(started)
				<-r.Context().Done()
				close(canceled)
			})
			n.offerInference(&api.PollResponse{Summary: summaryJob()})
			select {
			case <-started:
			case <-time.After(api.SummaryBudget):
				t.Fatal("summary did not start")
			}
			resp := &api.PollResponse{Summary: summaryJob()}
			tc.revoke(resp)
			n.offerInference(resp)
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("revocation left inference running")
			}
			n.wg.Wait()
			if n.inference != nil {
				t.Fatalf("retained revoked result %+v", n.inference)
			}
		})
	}
}

func TestNodeInferenceReplacement(t *testing.T) {
	var calls atomic.Int32
	started, canceled := make(chan struct{}), make(chan struct{})
	n := inferenceWorker(t, inferenceSelector, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			close(canceled)
			return
		}
		writeSummary(w)
	})
	job := summaryJob()
	n.offerInference(&api.PollResponse{Title: titleJob(job.ID)})
	select {
	case <-started:
	case <-time.After(api.TitleBudget):
		t.Fatal("title did not start")
	}
	n.offerInference(&api.PollResponse{Summary: job})
	select {
	case <-canceled:
	case <-time.After(api.TitleBudget):
		t.Fatal("shared slot did not cancel title")
	}
	n.wg.Wait()
	if slot := n.inference; slot == nil || slot.title != nil || slot.summary == nil || slot.summary.Text != summaryText || calls.Load() != 2 {
		t.Fatalf("replacement failed: %+v after %d calls", slot, calls.Load())
	}
}

func TestNodeSummaryRemainingBudget(t *testing.T) {
	canceled := make(chan struct{})
	n := inferenceWorker(t, inferenceSelector, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(canceled)
	})
	job := summaryJob()
	job.BudgetMS = 200
	n.offerInference(&api.PollResponse{Summary: job})
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("remaining budget ignored")
	}
	n.wg.Wait()
	if slot := n.inference; slot == nil || slot.summary == nil || slot.summary.ID != job.ID || slot.summary.Text != "" || len(slot.summary.Sources) != 0 {
		t.Fatalf("expected an empty skip result, got %+v", slot)
	}
}

func waitingPiParent(n *Node, requested string) *attempt {
	a := &attempt{n: n, id: "parent", asg: api.Assignment{Task: model.TaskSpec{Kind: model.KindAgent, Harness: "pi", Model: requested}}}
	n.attempts = map[model.AttemptID]*attempt{a.id: a}
	a.setWaiting(1)
	return a
}

// The offer was admitted from a waiting report, but the parent has already
// resumed by the time the node receives that response.
func TestNodeInferenceResumeBeforeDispatch(t *testing.T) {
	n := inferenceWorker(t, inferenceSelector, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("generation started on the resumed parent's model")
		writeSummary(w)
	})
	parent := waitingPiParent(n, "qwen")
	parent.setWaiting(-1)
	select {
	case <-n.kicks: // the wait transition was already reported
	default:
		t.Fatal("no poll kick for a wait transition")
	}
	job := summaryJob()
	n.offerInference(&api.PollResponse{Summary: job})
	n.wg.Wait()
	if slot := n.inference; slot == nil || slot.summary == nil || slot.summary.ID != job.ID || slot.summary.Text != "" || slot.summary.Abstained {
		t.Fatalf("missing skipped result for a late offer: %+v", slot)
	}
	select {
	case <-n.kicks:
	default:
		t.Fatal("skipped offer left the server waiting")
	}
}

func TestNodeInferenceResumeDuringGeneration(t *testing.T) {
	for _, tc := range []struct {
		name, requested     string
		stillWaiting, yield bool
	}{
		{"exact", inferenceSelector, false, true},
		{"bare", "qwen", false, true},
		{"default", "", false, true},
		{"another provider", "other/qwen", false, false},
		{"another model", "local/unrelated", false, false},
		{"overlapping waits", inferenceSelector, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, release, canceled := make(chan struct{}), make(chan struct{}), make(chan struct{})
			n := inferenceWorker(t, inferenceSelector, func(w http.ResponseWriter, req *http.Request) {
				close(started)
				select {
				case <-req.Context().Done():
					close(canceled)
				case <-release:
					writeSummary(w)
				}
			})
			parent := waitingPiParent(n, tc.requested)
			if tc.stillWaiting {
				parent.setWaiting(1)
			}
			job := summaryJob()
			n.offerInference(&api.PollResponse{Summary: job})
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("waiting parent blocked generation")
			}
			parent.setWaiting(-1)
			if tc.yield {
				select {
				case <-canceled:
				case <-time.After(time.Second):
					t.Fatal("resumed parent left the model request running")
				}
			} else {
				close(release)
			}
			n.wg.Wait()
			want := summaryText
			if tc.yield {
				want = ""
			}
			if n.inference == nil {
				t.Fatal("lost pending result")
			}
			if s := n.inference.summary; s == nil || s.ID != job.ID || s.Text != want || s.Abstained {
				t.Fatalf("got summary %+v, want %q", s, want)
			}
		})
	}
}
