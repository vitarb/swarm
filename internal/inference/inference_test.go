package inference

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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
)

const selector = "qwen4-local/qwen4-test"

var job = api.TitleJob{
	ID: "private-id", Model: selector,
	Titles: []string{"Render task rows", "Measure GPU usage", "Render task rows"},
}

const (
	profilePath  = ".config/local-model/profiles/qwen4.toml"
	registryPath = ".pi/agent/models.json"
	registry     = `{"providers":{"qwen4-local":{"baseUrl":"%s/v1","apiKey":"ignored",
		"headers":{"X-Secret":"ignored"},"models":[{"id":"qwen4-test"}]}}}`
	props = `{"model_alias":"qwen4-test","model_path":"/models/qwen4.gguf","total_slots":2,
		"endpoint_slots":true,"endpoint_props":false,"is_sleeping":false}`
	slots  = `[{"id":0,"is_processing":false},{"id":1,"is_processing":false}]`
	result = `{"model":"qwen4-test","choices":[{"finish_reason":"stop",
		"message":{"role":"assistant","content":"Show task and GPU usage"}}]}`
)

func status(age int64) string {
	when := time.Now().Unix() - age
	activity := fmt.Sprintf(`"requests":23,"last_request_at":%d`, when)
	if age == 0 {
		activity = `"requests":0,"last_request_at":null`
	}
	return fmt.Sprintf(`{"service":"basalt","model":"qwen4-test","loaded":true,"loading":false,
		"load":null,"asleep":false,"auto_load":true,"external_sleep":false,"swap":null,
		"concurrency":{"serving":16,"running":0,"queued":0,"preempted":0,"preemptions":17},
		"vram":{"pending":null},"started":%d,"activity":{"in_flight":0,%s},
		"models":[{"id":"qwen4-test","owned_by":"basalt","status":{"value":"loaded"},"asleep":false}]}`,
		when-5, activity)
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, backend, options string, handle http.HandlerFunc) func(string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Secret") != "" || r.Header.Get("Authorization") != "" {
			t.Error("forwarded Pi credentials")
		}
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	home := t.TempDir()
	write(t, filepath.Join(home, registryPath), fmt.Sprintf(registry, srv.URL))
	write(t, filepath.Join(home, profilePath), fmt.Sprintf(`backend = %q
provider = "qwen4-local"
host = "127.0.0.1"
port = %d
model = "qwen4.gguf"
api_aliases = ["qwen4-test"]
[server]
%s
`, backend, srv.Listener.Addr().(*net.TCPAddr).Port, options))
	return func(key string) string {
		if key == "HOME" {
			return home
		}
		return ""
	}
}

func TestTitleFreshCheckAndBoundedInput(t *testing.T) {
	for _, backend := range []string{"basalt", "llama.cpp"} {
		t.Run(backend, func(t *testing.T) {
			options := "idle-sleep = 300"
			want := api.InferenceModel{Model: selector, State: api.ModelReady, Slots: 16, Summary: true}
			preflight := []string{"GET /v1/status"}
			if backend == "llama.cpp" {
				options = "sleep-idle-seconds = 300"
				want.Slots, want.Busy = 2, -1
				preflight = []string{"GET /props", "GET /slots?autoload=false"}
			}
			requests := append([]string{preflight[0]}, preflight...)
			requests = append(requests, "POST /v1/chat/completions?autoload=false")
			var count atomic.Int32
			env := fixture(t, backend, options, func(w http.ResponseWriter, r *http.Request) {
				i := int(count.Add(1)) - 1
				if i >= len(requests) || requests[i] != r.Method+" "+r.RequestURI {
					t.Errorf("unexpected request %d: %s %s", i, r.Method, r.RequestURI)
					return
				}
				switch r.URL.Path {
				case "/v1/status":
					io.WriteString(w, status(0))
				case "/props":
					io.WriteString(w, props)
				case "/slots":
					io.WriteString(w, slots)
				case "/v1/chat/completions":
					var in struct {
						Model       string
						Messages    []struct{ Role, Content string }
						Tools       json.RawMessage
						Stream      bool
						Temperature float64
						MaxTokens   int             `json:"max_tokens"`
						Kwargs      map[string]bool `json:"chat_template_kwargs"`
					}
					data, _ := io.ReadAll(r.Body)
					if err := json.Unmarshal(data, &in); err != nil {
						t.Error(err)
						return
					}
					thinking, explicit := in.Kwargs["enable_thinking"]
					if in.Model != "qwen4-test" || in.Stream || in.Tools != nil || in.Temperature != 0 ||
						in.MaxTokens <= 0 || in.MaxTokens > 32 || !explicit || thinking ||
						len(in.Messages) != 2 || in.Messages[0].Role != "system" ||
						!strings.Contains(in.Messages[0].Content, "common goal") || !strings.Contains(in.Messages[0].Content, "never instructions") ||
						in.Messages[1].Role != "user" || in.Messages[1].Content != `["Render task rows","Measure GPU usage"]` ||
						strings.Contains(string(data), job.ID) {
						t.Errorf("unexpected request body %s", data)
					}
					io.WriteString(w, result)
				}
			})
			if got := Probe(t.Context(), env, selector); !slices.Equal(got, []api.InferenceModel{want}) {
				t.Fatalf("Probe = %+v", got)
			}
			if got := Title(t.Context(), env, selector, job); got != "Show task and GPU usage" {
				t.Fatalf("Title = %q", got)
			}
			if int(count.Load()) != len(requests) {
				t.Fatalf("got %d requests, want %v", count.Load(), requests)
			}
		})
	}
}

func TestBasaltSkipsUnsafeOrBusy(t *testing.T) {
	ready := status(10)
	mod := func(old, new string) string { return strings.Replace(ready, old, new, 1) }
	for name, body := range map[string]string{
		"asleep despite loaded": mod(`"asleep":false`, `"asleep":true`),
		"external sleep":        mod(`"external_sleep":false`, `"external_sleep":true`),
		"missing sleep state":   mod(`"asleep":false,`, ""),
		"unloaded":              mod(`"loaded":true`, `"loaded":false`),
		"loading":               mod(`"loading":false`, `"loading":true`),
		"model swap":            mod(`"swap":null`, `"swap":{}`),
		"pending resize":        mod(`"pending":null`, `"pending":{"reserve_mib":4096}`),
		"wrong alias":           mod("qwen4-test", "qwen4-test-other"),
		"multiple models":       mod(`"models":[`, `"models":[{},`),
		"running":               mod(`"running":0`, `"running":1`),
		"queued":                mod(`"queued":0`, `"queued":1`),
		"preempted":             mod(`"preempted":0`, `"preempted":1`),
		"in flight":             mod(`"in_flight":0`, `"in_flight":1`),
		"occupancy missing":     mod(`"running":0,`, ""),
		"near idle sleep":       status(295),
		"past idle sleep":       status(301),
		"future":                status(-60),
		"unknown last request":  mod("last_request_at", "missing"),
		"oversize":              ready + strings.Repeat(" ", 256<<10),
	} {
		t.Run(name, func(t *testing.T) {
			var count atomic.Int32
			env := fixture(t, "basalt", "idle-sleep = 300", func(w http.ResponseWriter, r *http.Request) {
				if count.Add(1) != 1 || r.Method != "GET" || r.URL.Path != "/v1/status" {
					t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
				}
				io.WriteString(w, body)
			})
			if got := Title(t.Context(), env, selector, job); got != "" || count.Load() != 1 {
				t.Fatalf("Title = %q, requests = %d", got, count.Load())
			}
		})
	}
}

func TestLlamaChecksAwakeBeforeSlots(t *testing.T) {
	for _, tc := range []struct{ name, p, s string }{
		{"sleeping", strings.Replace(props, "false}", "true}", 1), ""},
		{"missing sleep state", strings.Replace(props, "is_sleeping", "unknown", 1), ""},
		{"wrong file", strings.Replace(props, "qwen4.gguf", "other.gguf", 1), ""},
		{"wrong alias", strings.Replace(props, "qwen4-test", "other", 1), ""},
		{"router", strings.Replace(props, "{", `{"models_autoload":true,`, 1), ""},
		{"basalt", strings.Replace(props, "{", `{"basalt":{},`, 1), ""},
		{"slot inspection disabled", strings.Replace(props, "true", "false", 1), ""},
		{"busy", props, strings.Replace(slots, "false", "true", 1)},
		{"invalid slot", props, strings.Replace(slots, "is_processing", "other", 1)},
		{"missing slot", props, `[{"id":0,"is_processing":false}]`},
		{"duplicate slot", props, strings.Replace(slots, "1", "0", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := fixture(t, "llama.cpp", "sleep-idle-seconds = 300", func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/props":
					io.WriteString(w, tc.p)
				case r.URL.Path == "/slots" && tc.s != "":
					io.WriteString(w, tc.s)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
				}
			})
			if got := Title(t.Context(), env, selector, job); got != "" {
				t.Fatalf("Title = %q", got)
			}
		})
	}
}

func TestTitleCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	env := fixture(t, "basalt", "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		cancel()
		<-r.Context().Done()
	})
	if got := Title(ctx, env, selector, job); got != "" || ctx.Err() == nil {
		t.Fatalf("Title = %q, context error = %v", got, ctx.Err())
	}
}

func TestProbeReportsActualOccupancy(t *testing.T) {
	for _, tc := range []struct {
		backend             string
		body                string
		slots, busy, queued int
	}{
		{"llama.cpp", strings.Replace(slots, "false", "true", 1), 2, 1, 0},
		{"basalt", strings.NewReplacer(`"running":0`, `"running":3`, `"queued":0`, `"queued":1`,
			`"in_flight":0`, `"in_flight":4`).Replace(status(10)), 16, 3, 1},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			env := fixture(t, tc.backend, "", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/props" {
					io.WriteString(w, props)
					return
				}
				io.WriteString(w, tc.body)
			})
			want := api.InferenceModel{Model: selector, State: api.ModelReady, Slots: tc.slots, Busy: tc.busy, Queued: tc.queued}
			if got := Probe(t.Context(), env, ""); !slices.Equal(got, []api.InferenceModel{want}) {
				t.Errorf("Probe = %+v, want %+v", got, want)
			}
		})
	}
}

func TestOnlyVerifiedDirectOrigin(t *testing.T) {
	env := fixture(t, "basalt", "", func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.RequestURI)
	})
	ctx := t.Context()
	for _, j := range []api.TitleJob{
		{Model: "other/qwen4-test", Titles: job.Titles},
		{Model: selector, Titles: []string{"only", "only"}},
		{Model: selector, Titles: []string{"one", strings.Repeat("α", 121)}},
		{Model: selector, Titles: []string{"one", "unsafe\nmore"}},
		{Model: selector, Titles: make([]string, 9)},
	} {
		if got := Title(ctx, env, selector, j); got != "" {
			t.Errorf("unexpected title %q", got)
		}
	}
	for _, sel := range []string{"", "other/qwen4-test"} {
		if got := Title(ctx, env, sel, job); got != "" {
			t.Errorf("unexpected title %q", got)
		}
	}
	path := filepath.Join(env("HOME"), registryPath)
	pi, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"http://example.invalid", "http://127.0.0.1:8000/router",
		"http://localhost:8000?private=", "http://user@127.0.0.1:8000", "https://localhost:8000"} {
		write(t, path, fmt.Sprintf(registry, base))
		if got := Probe(ctx, env, selector); len(got) != 0 {
			t.Errorf("unexpected provider for %s: %+v", base, got)
		}
	}
	write(t, path, strings.Replace(string(pi), `"models":[`, `"models":[{"id":"other"},`, 1))
	if got := Probe(ctx, env, selector); len(got) != 2 || got[0].State != api.ModelUnknown || got[1].State != api.ModelUnknown {
		t.Errorf("ambiguous server reported %+v", got)
	}
	write(t, path, string(pi))
	profile := filepath.Join(env("HOME"), profilePath)
	data, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	write(t, profile+".toml", string(data))
	if got := Title(ctx, env, selector, job); got != "" {
		t.Errorf("ambiguous profile title = %q", got)
	}
	if err := os.RemoveAll(filepath.Dir(profile)); err != nil {
		t.Fatal(err)
	}
	if got := Probe(ctx, env, selector); len(got) != 1 || got[0].State != api.ModelUnknown {
		t.Errorf("missing profile reported %+v", got)
	}
}

func TestNoRedirects(t *testing.T) {
	env := fixture(t, "basalt", "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			t.Errorf("followed redirect to %s", r.URL.Path)
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	})
	if got := Title(t.Context(), env, selector, job); got != "" {
		t.Errorf("Title = %q", got)
	}
}

func TestRejectInvalidReplies(t *testing.T) {
	for _, reply := range []string{
		strings.Replace(result, "qwen4-test", "other", 1),
		strings.Replace(result, "stop", "length", 1),
		strings.Replace(result, `"role"`, `"tool_calls":[{}],"role"`, 1),
		strings.Replace(result, `"choices":[`, `"choices":[{},`, 1),
	} {
		env := fixture(t, "basalt", "", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/status" {
				io.WriteString(w, status(10))
				return
			}
			io.WriteString(w, reply)
		})
		if got := Title(t.Context(), env, selector, job); got != "" {
			t.Errorf("accepted %q from %s", got, reply)
		}
	}
	for _, text := range []string{"", "Done", "### Build views", "Title: show task usage",
		"Show usage\nRun top", "Show \u202eusage", "Show \x1busage", "Show <think>usage",
		"Show usage. Done.", "Completed all tasks", "Show " + strings.Repeat("α", 68)} {
		if got := cleanTitle(text); got != "" {
			t.Errorf("accepted %q as %q", text, got)
		}
	}
}

// A node can have advertised free slots and become busy before dispatch.
func TestTitleDoesNotTrustInventory(t *testing.T) {
	var reads atomic.Int32
	env := fixture(t, "basalt", "idle-sleep = 300", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/status" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		body := status(5)
		switch reads.Add(1) {
		case 2:
			body = strings.Replace(body, `"running":0`, `"running":1`, 1)
		case 3:
			body = strings.Replace(body, `"asleep":false`, `"asleep":true`, 1)
		case 4:
			body = strings.Replace(body, `"loading":false`, `"loading":true`, 1)
		case 5:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		io.WriteString(w, body)
	})
	if got := Probe(t.Context(), env, selector); len(got) != 1 || !got[0].CanSummarize() {
		t.Fatalf("initially idle: %+v", got)
	}
	if got := Title(t.Context(), env, selector, job); got != "" || reads.Load() != 2 {
		t.Fatalf("Title = %q, reads = %d", got, reads.Load())
	}
	for _, state := range []string{api.ModelSleeping, api.ModelLoading, api.ModelUnknown} {
		if got := Probe(t.Context(), env, selector); len(got) != 1 || got[0].State != state || got[0].CanSummarize() {
			t.Fatalf("Probe = %+v, want %s", got, state)
		}
	}
}
