package harness

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// PiLoopbackModels returns explicit Pi selectors and their local HTTP
// origins. Never forward credentials, custom headers or arbitrary URL paths.
func PiLoopbackModels(getenv func(string) string) map[string]string {
	path := filepath.Join(piAgentDir(envOrOS(getenv)), "models.json")
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return nil
	}
	models, _ := readLogin(path, "Pi models", "pi")
	providers, _ := models["providers"].(map[string]any)
	out := make(map[string]string)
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
		out[selector] = "http://" + net.JoinHostPort(host, strconv.Itoa(port))
	}
	return out
}
