package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

// Exercise the actual top command through its first run list request. Stop
// the monitor by closing its output pipe when the server sees the query.
func TestTopSessionScope(t *testing.T) {
	for _, tc := range []struct {
		name, envSession, want string
		args                   []string
	}{
		{"monitor", "", "", nil},
		{"grid", "", "", []string{"--panes-only"}},
		{"session", "", "named", []string{"--session", "named"}},
		{"environment", "selected", "selected", nil},
		{"explicit checkout", "", "dir-", []string{"--dir", "."}},
		{"all overrides environment", "selected", "", []string{"--all"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			reader, writer := io.Pipe()
			defer writer.Close()
			go io.Copy(io.Discard, reader)
			seen := make(chan string, 1)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, req *http.Request) {
				_ = json.NewEncoder(w).Encode(api.Health{OK: true, Protocol: api.ProtocolVersion})
			})
			mux.HandleFunc("GET /v1/nodes", func(w http.ResponseWriter, req *http.Request) {
				io.WriteString(w, "[]")
			})
			mux.HandleFunc("GET /v1/runs", func(w http.ResponseWriter, req *http.Request) {
				seen <- req.URL.Query().Get(api.ParamSession)
				reader.Close()
				io.WriteString(w, `[{"id":"r-live","repo":"example","session":"named","status":"open","tasks":{"running":1}}]`)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			config := filepath.Join(home, "machine.toml")
			if err := os.WriteFile(config, []byte(fmt.Sprintf("[client]\nserver=%q\n", srv.URL)), 0600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"HOME": home, "SWARM_NO_AUTOSTART": "1", "SWARM_AGENT_SOCKET": "off", "SWARM_CONFIG": config, "SWARM_SESSION": tc.envSession}
			var stderr bytes.Buffer
			run(append([]string{"top"}, tc.args...), writer, &stderr, func(k string) string { return env[k] }, home)
			select {
			case got := <-seen:
				if got != tc.want && !(tc.want == "dir-" && strings.HasPrefix(got, tc.want)) {
					t.Errorf("run list session=%q, want %q", got, tc.want)
				}
			default:
				t.Fatalf("top did not request runs: %s", stderr.String())
			}
		})
	}
}
