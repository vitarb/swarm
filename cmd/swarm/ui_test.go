package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
)

func TestDashboardURL(t *testing.T) {
	tests := []struct{ server, ticket, want string }{
		{"http://127.0.0.1:8742", "", "http://127.0.0.1:8742/"},
		{"http://10.0.0.2:8742/", "swu_abc 123", "http://10.0.0.2:8742/?ticket=swu_abc+123"},
	}
	for _, tt := range tests {
		if got := dashboardURL(tt.server, tt.ticket); got != tt.want {
			t.Errorf("dashboardURL(%q, %q) = %q, want %q", tt.server, tt.ticket, got, tt.want)
		}
	}
	for s, want := range map[string]bool{
		"http://127.0.0.1:1": true, "http://localhost:1": true, "http://[::1]:1": true,
		"http://10.0.0.2:1": false, "http://box.vpn:1": false,
	} {
		if loopbackURL(s) != want {
			t.Errorf("loopbackURL(%q) = %v", s, !want)
		}
	}
}

// TestUIServesDashboard starts `swarm server`, asks `swarm ui --no-open` for
// the address and fetches the page and the rail from it.
func TestUIServesDashboard(t *testing.T) {
	home := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	vars := map[string]string{
		"HOME":               home,
		"XDG_STATE_HOME":     filepath.Join(home, "state"),
		"XDG_CONFIG_HOME":    filepath.Join(home, "config"),
		"XDG_CACHE_HOME":     filepath.Join(home, "cache"),
		"SWARM_NO_AUTOSTART": "1",
		"SWARM_AGENT_SOCKET": "off",
	}
	for k, v := range vars {
		t.Setenv(k, v) // git, run by the object store, reads the process environment
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	env := func(k string) string { return vars[k] }
	conf := filepath.Join(home, "config", config.AppName, "swarm.toml")
	os.MkdirAll(filepath.Dir(conf), 0o755)
	if err := os.WriteFile(conf, fmt.Appendf(nil, "[client]\nserver = \"http://%s\"\n", addr), 0o644); err != nil {
		t.Fatal(err)
	}

	// Without a server, the command says what to do.
	var stderr bytes.Buffer
	if code := run([]string{"ui", "--no-open"}, io.Discard, &stderr, env, home); code == exitOK || !strings.Contains(stderr.String(), "server") {
		t.Errorf("no server: exit %d, %q", code, stderr.String())
	}

	exit := make(chan int, 1)
	go func() {
		exit <- run([]string{"server", "--listen", addr, "--no-node"}, io.Discard, io.Discard, env, home)
	}()
	c, _ := api.New("http://"+addr, "")
	for i := 0; ; i++ {
		if _, err := c.Health(t.Context()); err == nil {
			break
		}
		if i > 100 {
			t.Fatal("the server did not come up")
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer func() {
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
		if code := <-exit; code != exitOK {
			t.Errorf("server exit %d", code)
		}
	}()

	var out bytes.Buffer
	stderr.Reset()
	if code := run([]string{"ui", "--no-open"}, &out, &stderr, env, home); code != exitOK {
		t.Fatalf("ui: exit %d: %s", code, stderr.String())
	}
	url := strings.TrimSpace(out.String())
	if url != "http://"+addr+"/" {
		t.Fatalf("ui printed %q", url)
	}
	for path, want := range map[string]string{"": "<title>swarm</title>", "ui/runs": "[]"} {
		resp, err := http.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(body), want) {
			t.Errorf("GET /%s: %d, %.200s", path, resp.StatusCode, body)
		}
		if path == "" && resp.Header.Get("Content-Security-Policy") == "" {
			t.Error("the dashboard has no Content-Security-Policy")
		}
	}
}
