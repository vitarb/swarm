package inference

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDiscoverTopologyMatchesLocalModelSemantics(t *testing.T) {
	home := t.TempDir()
	piDir := filepath.Join(home, ".pi", "agent")
	profDir := filepath.Join(home, ".config", "local-model", "profiles")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pi models.json with 5 loopback local selectors.
	modelsJSON := `{
  "providers": {
    "mistral-local": { "baseUrl": "http://127.0.0.1:8010/v1", "models": [{"id": "m5"}] },
    "deepseek-local": { "baseUrl": "http://127.0.0.1:8000/v1", "models": [{"id": "ds"}] },
    "archon-local": { "baseUrl": "http://127.0.0.1:8002/v1", "models": [{"id": "q4"}] },
    "comma-local": { "baseUrl": "http://127.0.0.1:8003/v1", "models": [{"id": "cm"}] },
    "orphan-local": { "baseUrl": "http://127.0.0.1:8099/v1", "models": [{"id": "orph"}] }
  }
}`
	if err := os.WriteFile(filepath.Join(piDir, "models.json"), []byte(modelsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	writeProf := func(name, content string) {
		if err := os.WriteFile(filepath.Join(profDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeProf("mistral.toml", "backend = \"basalt\"\nprovider = \"mistral-local\"\napi_aliases = [\"m5\"]\nhost = \"127.0.0.1\"\nport = 8010\nmodel = \"m5.basalt\"\ngpu_slots = [\"1\"]\n")
	writeProf("deepseek.toml", "backend = \"basalt\"\nprovider = \"deepseek-local\"\napi_aliases = [\"ds\"]\nhost = \"127.0.0.1\"\nport = 8000\nmodel = \"ds.basalt\"\ngpu_slots = [\"1\", \"0\"]\n")
	// Missing gpu_slots -> wildcard exclusive lock!
	writeProf("archon.toml", "backend = \"llama.cpp\"\nprovider = \"archon-local\"\napi_aliases = [\"q4\"]\nhost = \"127.0.0.1\"\nport = 8002\nmodel = \"q4.gguf\"\n")
	// Comma-separated string gpu_slots = "2, 0" -> sorted ["0", "2"].
	writeProf("comma.toml", "backend = \"basalt\"\nprovider = \"comma-local\"\napi_aliases = [\"cm\"]\nhost = \"127.0.0.1\"\nport = 8003\nmodel = \"cm.basalt\"\ngpu_slots = \"2, 0\"\n")

	topo := DiscoverTopology(func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	})
	if m := topo["mistral-local/m5"]; m.Wildcard || m.Unknown || !slices.Equal(m.Slots, []string{"1"}) {
		t.Fatalf("mistral topology = %+v, want slots=[1]", m)
	}
	if d := topo["deepseek-local/ds"]; d.Wildcard || !slices.Equal(d.Slots, []string{"0", "1"}) {
		t.Fatalf("deepseek topology = %+v, want sorted slots=[0 1]", d)
	}
	if a := topo["archon-local/q4"]; !a.Wildcard || a.Unknown {
		t.Fatalf("missing gpu_slots must normalize to Wildcard=true: %+v", a)
	}
	if c := topo["comma-local/cm"]; c.Wildcard || !slices.Equal(c.Slots, []string{"0", "2"}) {
		t.Fatalf("comma gpu_slots topology = %+v, want [0 2]", c)
	}
	if o := topo["orphan-local/orph"]; !o.Unknown {
		t.Fatalf("unmatched loopback model must be Unknown=true: %+v", o)
	}
}
