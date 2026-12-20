// Package inference checks direct, local Pi inference servers. It never
// launches a harness, takes a model lease or contacts a cloud provider.
package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	topology                               api.ModelTopology
}

// DiscoverTopology returns the local-model GPU exclusivity topology for every
// direct local Pi loopback selector on this host, matching local-model's
// backend.py lock semantics: missing gpu_slots, empty [], or ["all"] all imply
// a global exclusive GPU lock (Wildcard: true). Unmatched or ambiguous local
// profiles are marked Unknown: true so the scheduler treats them conservatively.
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

// normalizeLocalModelSlots matches local-model/backend.py: missing, empty, or
// containing "all"/"*" maps to a wildcard exclusive GPU lock; supports both
// TOML string arrays (["0","1"]) and comma-separated strings ("0,1").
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
	models := harness.PiLoopbackModels(getenv)
	if len(models) == 0 || len(models) > 32 {
		return nil
	}
	out := make([]endpoint, 0, len(models))
	byName := make(map[string]*endpoint)
	count := make(map[string]int)
	for _, name := range slices.Sorted(maps.Keys(models)) {
		out = append(out, endpoint{
			selector: name,
			origin:   models[name],
			topology: api.ModelTopology{Unknown: true, Source: "unmatched"},
		})
		byName[name] = &out[len(out)-1]
		count[models[name]]++
	}
	home := getenv("HOME")
	if !filepath.IsAbs(home) {
		return out
	}
	dir := filepath.Join(home, ".config", "local-model", "profiles")
	entries, _ := os.ReadDir(dir)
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
				Sleep  int64 `toml:"idle-sleep"`
				Unload int64 `toml:"idle-unload"`
				Llama  int64 `toml:"sleep-idle-seconds"`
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
