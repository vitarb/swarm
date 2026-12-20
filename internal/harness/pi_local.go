package harness

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// PiLocalModelMeta holds non-secret loopback discovery metadata for one
// explicit Pi model selector from ~/.pi/agent/models.json.
type PiLocalModelMeta struct {
	Origin        string
	ContextWindow int
}

// PiLoopbackModels returns explicit Pi selectors and their local HTTP
// origins. Never forward credentials, custom headers or arbitrary URL paths.
func PiLoopbackModels(getenv func(string) string) map[string]string {
	meta := PiLoopbackModelMeta(getenv)
	if len(meta) == 0 {
		return nil
	}
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		out[k] = v.Origin
	}
	return out
}

// PiLoopbackModelMeta returns explicit Pi loopback selectors along with their
// advertised contextWindow (0 when omitted) from ~/.pi/agent/models.json.
func PiLoopbackModelMeta(getenv func(string) string) map[string]PiLocalModelMeta {
	path := filepath.Join(piAgentDir(envOrOS(getenv)), "models.json")
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return nil
	}
	models, _ := readLogin(path, "Pi models", "pi")
	providers, _ := models["providers"].(map[string]any)
	out := make(map[string]PiLocalModelMeta)
	for _, selector := range piAdvertised(models, nil) {
		name, id, _ := strings.Cut(selector, "/")
		cfg, _ := providers[name].(map[string]any)
		raw := strings.TrimSuffix(str(cfg, "baseUrl"), "/")
		port, ok := loopbackPort(raw)
		u, err := url.Parse(raw)
		if !ok || err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
			u.Fragment != "" || u.RawPath != "" || u.Path != "" && u.Path != "/v1" || id == "*" {
			continue
		}
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			host = "127.0.0.1"
		}
		ctxWin := piModelContextWindow(cfg, id)
		out[selector] = PiLocalModelMeta{
			Origin:        "http://" + net.JoinHostPort(host, strconv.Itoa(port)),
			ContextWindow: ctxWin,
		}
	}
	return out
}

func piModelContextWindow(providerCfg map[string]any, modelID string) int {
	list, _ := providerCfg["models"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		if str(m, "id") != modelID {
			continue
		}
		if f, ok := m["contextWindow"].(float64); ok && f > 0 {
			return int(f)
		}
	}
	return 0
}
