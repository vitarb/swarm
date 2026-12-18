package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/node"
	"github.com/vitarb/swarm/internal/node/spool"
)

// TestPullCommand covers the CLI side; internal/node tests the merge itself.
func TestPullCommand(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "agent.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	answers := map[string]struct {
		status int
		body   any
	}{
		"kid":   {200, node.PullReply{Task: "kid", SHA: "0123456789abcdef0123", Paths: []string{"a.txt", "b/c.txt"}}},
		"again": {200, node.PullReply{Task: "again", SHA: "0123456789abcdef0123", Paths: []string{}, Again: true}},
		"rival": {409, map[string]any{"code": "conflict", "message": "conflicts", "paths": []string{"README"}}},
		"slow":  {409, map[string]any{"code": "conflict", "message": "slow is still running"}},
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req node.PullRequest
		if r.URL.Path != node.PullPath || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", 400)
			return
		}
		a := answers[string(req.Task)]
		w.WriteHeader(a.status)
		json.NewEncoder(w).Encode(a.body)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })

	pull := func(env map[string]string, args ...string) (string, string, int) {
		var out, errOut bytes.Buffer
		code := run(append([]string{"pull"}, args...), &out, &errOut, func(k string) string { return env[k] }, t.TempDir())
		return out.String(), errOut.String(), code
	}
	in := map[string]string{spool.SocketEnv: sock}
	for _, c := range []struct {
		args         []string
		code         int
		stdout, errs string
	}{
		{[]string{"kid"}, 0, "pulled kid (sha 0123456789ab): 2 paths\n  a.txt\n  b/c.txt\n", ""},
		{[]string{"again"}, 0, "again (sha 0123456789ab) is already pulled; nothing changed\n", ""},
		{[]string{"rival"}, exitConflict, "", "Conflicting paths:\n  README\n"},
		{[]string{"slow"}, exitError, "", "slow is still running"},
		{nil, exitUsage, "", "missing arguments"},
	} {
		out, errs, code := pull(in, c.args...)
		if code != c.code || out != c.stdout || !strings.Contains(errs, c.errs) {
			t.Errorf("pull %q: exit %d, stdout %q, stderr %q", c.args, code, out, errs)
		}
	}

	// Outside an agent it says what to use instead.
	defer func(s string) { agentSocket = s }(agentSocket)
	agentSocket = filepath.Join(t.TempDir(), "none.sock")
	if _, errs, code := pull(nil, "kid"); code != exitError || !strings.Contains(errs, "swarm apply") {
		t.Errorf("outside an agent: exit %d, stderr %q", code, errs)
	}
}
