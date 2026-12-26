// Package inference checks direct, local Pi inference servers. It never
// launches a harness, takes a model lease or contacts a cloud provider.
package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/BurntSushi/toml"
	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/harness"
)

type endpoint struct {
	selector, origin, backend, alias, file string
	idleSeconds                            int64
	piContextWindow                        int
	profileContext                         int
	profileParallel                        int
	profileKVUnified                       bool
	topology                               api.ModelTopology
}

// DiscoverTopology returns the local GPU exclusivity topology for every
// direct local Pi loopback selector on this host: missing gpu_slots, empty [],
// or ["all"] all imply a global exclusive GPU lock (Wildcard: true). Unmatched
// or ambiguous local profiles are marked Unknown: true so the scheduler treats
// them conservatively.
func DiscoverTopology(getenv func(string) string) map[string]api.ModelTopology {
	eps := endpoints(getenv)
	if len(eps) == 0 {
		return nil
	}
	out := make(map[string]api.ModelTopology, len(eps))
	for _, e := range eps {
		out[e.selector] = e.topology
	}
	return out
}

// normalizeLocalModelSlots maps missing, empty, or "all"/"*" gpu_slots to a
// wildcard exclusive GPU lock; supports both TOML string arrays (["0","1"])
// and comma-separated strings ("0,1").
func normalizeLocalModelSlots(raw any) api.ModelTopology {
	if raw == nil {
		return api.ModelTopology{Wildcard: true, Source: "local-model"}
	}
	var toks []string
	switch v := raw.(type) {
	case string:
		for _, part := range strings.Split(v, ",") {
			if s := strings.TrimSpace(part); s != "" {
				toks = append(toks, s)
			}
		}
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return api.ModelTopology{Unknown: true, Source: "malformed"}
			}
			for _, part := range strings.Split(s, ",") {
				if t := strings.TrimSpace(part); t != "" {
					toks = append(toks, t)
				}
			}
		}
	case []string:
		for _, item := range v {
			for _, part := range strings.Split(item, ",") {
				if t := strings.TrimSpace(part); t != "" {
					toks = append(toks, t)
				}
			}
		}
	default:
		return api.ModelTopology{Unknown: true, Source: "malformed"}
	}
	if len(toks) == 0 {
		return api.ModelTopology{Wildcard: true, Source: "local-model"}
	}
	var slots []string
	for _, t := range toks {
		low := strings.ToLower(t)
		if low == "all" || low == "*" {
			return api.ModelTopology{Wildcard: true, Source: "local-model"}
		}
		if !slices.Contains(slots, t) {
			slots = append(slots, t)
		}
	}
	slices.Sort(slots)
	return api.ModelTopology{Slots: slots, Source: "local-model"}
}

// Pi supplies the inventory. Require a matching direct local-model profile
// before contacting an origin, even for discovery. A proxy on loopback
// could otherwise forward metadata or start a model on demand.
func endpoints(getenv func(string) string) []endpoint {
	if getenv == nil {
		getenv = os.Getenv
	}
	models := harness.PiLoopbackModelMeta(getenv)
	if len(models) == 0 || len(models) > 32 {
		return nil
	}
	out := make([]endpoint, 0, len(models))
	byName := make(map[string]*endpoint)
	count := make(map[string]int)
	for _, name := range slices.Sorted(maps.Keys(models)) {
		meta := models[name]
		out = append(out, endpoint{
			selector:        name,
			origin:          meta.Origin,
			piContextWindow: meta.ContextWindow,
			topology:        api.ModelTopology{Unknown: true, Source: "unmatched"},
		})
		byName[name] = &out[len(out)-1]
		count[meta.Origin]++
	}
	home := getenv("HOME")
	cfgBase := getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(cfgBase) {
		if !filepath.IsAbs(home) {
			for i := range out {
				out[i].topology = api.ModelTopology{Unknown: true, Source: "unconfigured"}
			}
			return out
		}
		cfgBase = filepath.Join(home, ".config")
	}
	dir := filepath.Join(cfgBase, "local-model", "profiles")
	entries, err := os.ReadDir(dir)
	hasProfile := false
	if err == nil {
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".toml") {
				hasProfile = true
				break
			}
		}
	}
	if !hasProfile {
		for i := range out {
			out[i].topology = api.ModelTopology{Unknown: true, Source: "unconfigured"}
		}
		return out
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".toml") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() || st.Size() > 64<<10 {
			continue
		}
		var p struct {
			Backend, Provider, Host, Model string
			Port                           int
			Aliases                        []string `toml:"api_aliases"`
			GPUSlots                       any      `toml:"gpu_slots"`
			Server                         struct {
				Sleep     int64 `toml:"idle-sleep"`
				Unload    int64 `toml:"idle-unload"`
				Llama     int64 `toml:"sleep-idle-seconds"`
				Context   int   `toml:"context"`
				Parallel  int   `toml:"parallel"`
				KVUnified *bool `toml:"kv-unified"`
			}
		}
		if _, err := toml.DecodeFile(path, &p); err != nil || len(p.Aliases) != 1 || p.Model == "" {
			continue
		}
		e := byName[p.Provider+"/"+p.Aliases[0]]
		if p.Host == "localhost" {
			p.Host = "127.0.0.1"
		}
		if e == nil || count[e.origin] != 1 || e.origin != "http://"+net.JoinHostPort(p.Host, strconv.Itoa(p.Port)) {
			continue
		}
		if e.alias != "" {
			e.backend = "" // ambiguous profiles
			e.topology = api.ModelTopology{Unknown: true, Source: "ambiguous"}
			continue
		}
		e.backend, e.alias, e.file = p.Backend, p.Aliases[0], p.Model
		e.profileContext = p.Server.Context
		e.profileParallel = p.Server.Parallel
		e.profileKVUnified = p.Server.KVUnified != nil && *p.Server.KVUnified
		e.topology = normalizeLocalModelSlots(p.GPUSlots)
		for _, idle := range []int64{p.Server.Sleep, p.Server.Unload, p.Server.Llama} {
			if idle > 0 && (e.idleSeconds == 0 || idle < e.idleSeconds) {
				e.idleSeconds = idle
			}
		}
	}
	return out
}

// Probe takes a fresh snapshot of each local selector within one deadline.
func Probe(ctx context.Context, getenv func(string) string, summaryModel string) []api.InferenceModel {
	ctx, cancel := context.WithTimeout(ctx, api.TitleBudget)
	defer cancel()
	local := endpoints(getenv)
	if len(local) == 0 {
		return nil
	}
	out := make([]api.InferenceModel, len(local))
	var wg sync.WaitGroup
	for i, e := range local {
		wg.Go(func() { out[i] = e.probe(ctx, summaryModel, false) })
	}
	wg.Wait()
	return out
}

// ContextDiagnostic describes one local inference context-window check for
// `swarm doctor`. Kind distinguishes:
//   - "mismatch": Pi advertises a larger contextWindow than the verified server limit
//   - "shared_kv_risk": llama.cpp kv-unified shares a pool across parallel > 1 slots where context/parallel < pi contextWindow
//   - "unknown": ready server did not report a verifiable context_window
type ContextDiagnostic struct {
	Model  string
	Kind   string // mismatch | shared_kv_risk | unknown
	Warn   bool
	Detail string
}

// DiagnoseContext checks local Pi loopback models against verified server
// context windows (without waking sleeping servers) and llama.cpp kv-unified
// shared-pool contention risks.
func DiagnoseContext(ctx context.Context, getenv func(string) string) []ContextDiagnostic {
	ctx, cancel := context.WithTimeout(ctx, api.TitleBudget)
	defer cancel()
	local := endpoints(getenv)
	if len(local) == 0 {
		return nil
	}
	probed := make([]api.InferenceModel, len(local))
	var wg sync.WaitGroup
	for i, e := range local {
		wg.Go(func() { probed[i] = e.probe(ctx, "", false) })
	}
	wg.Wait()

	var out []ContextDiagnostic
	for i, e := range local {
		m := probed[i]
		if e.piContextWindow > 0 && m.ContextWindow > 0 && e.piContextWindow > m.ContextWindow {
			out = append(out, ContextDiagnostic{
				Model: e.selector,
				Kind:  "mismatch",
				Warn:  true,
				Detail: fmt.Sprintf("pi models.json contextWindow=%d exceeds verified server context_window=%d (auto-compaction will trigger too late)",
					e.piContextWindow, m.ContextWindow),
			})
		} else if e.backend == "llama.cpp" && e.profileKVUnified && e.profileParallel > 1 && e.profileContext > 0 && e.piContextWindow > 0 {
			perSlot := e.profileContext / e.profileParallel
			if perSlot < e.piContextWindow {
				out = append(out, ContextDiagnostic{
					Model: e.selector,
					Kind:  "shared_kv_risk",
					Warn:  true,
					Detail: fmt.Sprintf("llama.cpp kv-unified with parallel=%d shares %d total context (~%d/slot < pi contextWindow=%d); concurrent long sessions can overflow KV cache or lower max_concurrent/parallel to 1",
						e.profileParallel, e.profileContext, perSlot, e.piContextWindow),
				})
			}
		} else if m.State == api.ModelReady && m.ContextWindow == 0 && e.piContextWindow > 0 {
			out = append(out, ContextDiagnostic{
				Model:  e.selector,
				Kind:   "unknown",
				Warn:   false,
				Detail: fmt.Sprintf("server is ready but context_window is unknown (cannot verify against pi contextWindow=%d)", e.piContextWindow),
			})
		}
	}
	return out
}

func (e endpoint) probe(ctx context.Context, summaryModel string, generate bool) api.InferenceModel {
	m := api.InferenceModel{Model: e.selector, Summary: e.selector == summaryModel, State: api.ModelUnknown}
	switch e.backend {
	case "basalt":
		e.basalt(ctx, &m, generate)
	case "llama.cpp":
		e.llama(ctx, &m, generate)
	}
	return m
}

var localHTTP = http.Client{
	Transport: &http.Transport{
		Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		MaxResponseHeaderBytes: 32 << 10,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// request returns the fallback state on failure and an empty string on
// success. Never log the request or the server's response.
func request(ctx context.Context, url string, body []byte, dst any) string {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return api.ModelUnknown
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := localHTTP.Do(req)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return api.ModelOffline
		}
		return api.ModelUnknown
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return api.ModelUnknown
	}
	const limit = 256 << 10
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) > limit || json.Unmarshal(data, dst) != nil || ctx.Err() != nil {
		return api.ModelUnknown
	}
	return ""
}
