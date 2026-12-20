package inference

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

func TestProbeContextWindowAndDoctorDiagnostics(t *testing.T) {
	// 1. Fake llama.cpp server: total_slots=2, default_generation_settings.n_ctx=131072 (per-request!).
	//    Verify ContextWindow == 131072 (NOT 65536!) and sleeping check never touches /slots.
	slotsCalled := 0
	llamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model_alias":"qwen4","model_path":"/models/qwen4.gguf","total_slots":2,"is_sleeping":false,"endpoint_slots":true,"default_generation_settings":{"n_ctx":131072}}`))
		case "/slots":
			slotsCalled++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":0,"is_processing":false},{"id":1,"is_processing":false}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer llamaSrv.Close()
	llamaURL, _ := url.Parse(llamaSrv.URL)
	llamaPort, _ := strconv.Atoi(llamaURL.Port())

	// 2. Fake Basalt server: context.max_positions=65536 while Pi advertises 131072 -> confirmed mismatch!
	basaltSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"service":"basalt","model":"m5","loaded":true,"loading":false,"asleep":false,"external_sleep":false,
			"models":[{"id":"m5","owned_by":"basalt","asleep":false,"status":{"value":"loaded"}}],
			"concurrency":{"serving":2,"running":0,"queued":0,"preempted":0},
			"activity":{"requests":1,"in_flight":0,"last_request_at":1700000000},
			"context":{"max_positions":65536}
		}`))
	}))
	defer basaltSrv.Close()
	basaltURL, _ := url.Parse(basaltSrv.URL)
	basaltPort, _ := strconv.Atoi(basaltURL.Port())

	// 3. Fake ready server with no n_ctx reported -> unknown capacity diagnostic.
	unkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model_alias":"unk","model_path":"/models/unk.gguf","total_slots":1,"is_sleeping":false,"endpoint_slots":true}`))
		case "/slots":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":0,"is_processing":false}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer unkSrv.Close()
	unkURL, _ := url.Parse(unkSrv.URL)
	unkPort, _ := strconv.Atoi(unkURL.Port())

	home := t.TempDir()
	piDir := filepath.Join(home, ".pi", "agent")
	profDir := filepath.Join(home, ".config", "local-model", "profiles")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(profDir, 0o700); err != nil {
		t.Fatal(err)
	}

	modelsJSON := fmt.Sprintf(`{
  "providers": {
    "llama-local": {
      "baseUrl": "http://127.0.0.1:%d/v1",
      "models": [{"id": "qwen4", "contextWindow": 131072}]
    },
    "basalt-local": {
      "baseUrl": "http://127.0.0.1:%d/v1",
      "models": [{"id": "m5", "contextWindow": 131072}]
    },
    "unk-local": {
      "baseUrl": "http://127.0.0.1:%d/v1",
      "models": [{"id": "unk", "contextWindow": 65536}]
    }
  }
}`, llamaPort, basaltPort, unkPort)
	if err := os.WriteFile(filepath.Join(piDir, "models.json"), []byte(modelsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	writeProf := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(profDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeProf("qwen4.toml", fmt.Sprintf(`
backend = "llama.cpp"
provider = "llama-local"
host = "127.0.0.1"
port = %d
model = "/models/qwen4.gguf"
api_aliases = ["qwen4"]
[server]
context = 131072
parallel = 2
kv-unified = true
sleep-idle-seconds = 600
`, llamaPort))
	writeProf("m5.toml", fmt.Sprintf(`
backend = "basalt"
provider = "basalt-local"
host = "127.0.0.1"
port = %d
model = "/models/m5"
api_aliases = ["m5"]
`, basaltPort))
	writeProf("unk.toml", fmt.Sprintf(`
backend = "llama.cpp"
provider = "unk-local"
host = "127.0.0.1"
port = %d
model = "/models/unk.gguf"
api_aliases = ["unk"]
`, unkPort))

	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}

	probed := Probe(context.Background(), getenv, "")
	byModel := map[string]api.InferenceModel{}
	for _, m := range probed {
		byModel[m.Model] = m
	}
	if got := byModel["llama-local/qwen4"]; got.State != api.ModelReady || got.ContextWindow != 131072 {
		t.Fatalf("llama-local/qwen4 = %+v, want ready with ContextWindow=131072 (not divided by slots!)", got)
	}
	if slotsCalled != 0 {
		t.Fatalf("idle-sleep llama server polled /slots %d times, want 0", slotsCalled)
	}
	if got := byModel["basalt-local/m5"]; got.State != api.ModelReady || got.ContextWindow != 65536 {
		t.Fatalf("basalt-local/m5 = %+v, want ready with ContextWindow=65536", got)
	}

	diags := DiagnoseContext(context.Background(), getenv)
	byKind := map[string]ContextDiagnostic{}
	for _, d := range diags {
		byKind[d.Model] = d
	}
	if d := byKind["basalt-local/m5"]; d.Kind != "mismatch" || !d.Warn {
		t.Fatalf("basalt-local/m5 diag = %+v, want mismatch warn", d)
	}
	if d := byKind["llama-local/qwen4"]; d.Kind != "shared_kv_risk" || !d.Warn {
		t.Fatalf("llama-local/qwen4 diag = %+v, want shared_kv_risk warn", d)
	}
	if d := byKind["unk-local/unk"]; d.Kind != "unknown" || d.Warn {
		t.Fatalf("unk-local/unk diag = %+v, want unknown non-warn", d)
	}
}
