package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/install"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/runtime"
	"github.com/vitarb/swarm/internal/server/httpapi"
)

// machine is one computer in the join tests: its own home, and an
// environment that holds only what the test sets.
type machine struct {
	t    *testing.T
	home string
	vars map[string]string
}

func newMachine(t *testing.T, stubs string) *machine {
	home := t.TempDir()
	return &machine{t: t, home: home, vars: map[string]string{
		"HOME":               home,
		"XDG_CONFIG_HOME":    filepath.Join(home, "config"),
		"XDG_STATE_HOME":     filepath.Join(home, "state"),
		"XDG_CACHE_HOME":     filepath.Join(home, "cache"),
		"PATH":               stubs,
		"SWARM_AGENT_SOCKET": "off",
	}}
}

func (m *machine) env(k string) string { return m.vars[k] }

func (m *machine) sh(args ...string) (int, string) {
	var out bytes.Buffer
	code := run(args, &out, &out, m.env, m.home)
	return code, out.String()
}

func (m *machine) file(path, body string) {
	m.t.Helper()
	write(m.t, path, body)
}

func (m *machine) read(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func (m *machine) conf() string  { return config.MachineFile(m.env) }
func (m *machine) token() string { return filepath.Join(m.home, "state", config.AppName, "token") }
func (m *machine) nodeToken() string {
	return filepath.Join(m.home, "state", config.AppName, "node-token")
}

// joinRig stubs the process-level pieces: systemctl (for client.StopServer,
// which runs it from the process PATH, and for the installer through
// installRun), this binary's path, linger and the outbound address.
type joinRig struct {
	stubs string
	mu    sync.Mutex
	calls []string
	// onRestart runs when the node's unit is restarted, standing in for the
	// node it would start.
	onRestart func()
}

func newJoinRig(t *testing.T) *joinRig {
	r := &joinRig{stubs: t.TempDir()}
	// Not active, as far as any query goes.
	if err := os.WriteFile(filepath.Join(r.stubs, "systemctl"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", r.stubs+string(os.PathListSeparator)+os.Getenv("PATH"))
	oldBin, oldRun, oldIP, oldVPN, oldSSH, oldLinger, oldCheckHost, oldStop, oldProbe, oldWait := installBinary, installRun, outboundIP, detectVPN, sshExec, lingerOff, checkHost, stopLocalServer, previousServerProbe, joinWait
	t.Cleanup(func() {
		installBinary, installRun, outboundIP, detectVPN, sshExec, lingerOff, checkHost, stopLocalServer, previousServerProbe, joinWait = oldBin, oldRun, oldIP, oldVPN, oldSSH, oldLinger, oldCheckHost, oldStop, oldProbe, oldWait
	})
	stopLocalServer = func(ctx context.Context, cfg *config.Config, getenv func(string) string) (bool, error) {
		if cfg.Client.Server == "http://127.0.0.1:8743" || cfg.Client.Server == "http://localhost:8743" {
			t.Fatalf("test attempted to stop the workstation's default local server %s; configure a test-owned [client] server", cfg.Client.Server)
		}
		return client.StopServer(ctx, cfg, getenv)
	}
	previousServerProbe = func(ctx context.Context, cfg *config.Config, env func(string) string, oldID model.NodeID, hadExplicitServer bool) (func() error, error) {
		if cfg.Client.Server == "http://127.0.0.1:8743" || cfg.Client.Server == "http://localhost:8743" {
			t.Fatalf("test attempted to probe the workstation's default local server %s; configure a test-owned [client] server", cfg.Client.Server)
		}
		return defaultPreviousServerProbe(ctx, cfg, env, oldID, hadExplicitServer)
	}
	installBinary = func() (string, error) { return "/opt/sw/bin/swarm", nil }
	installRun = func(_ context.Context, c install.Cmd) ([]byte, error) {
		r.mu.Lock()
		r.calls = append(r.calls, strings.Join(c.Args, " "))
		r.mu.Unlock()
		if slices.Contains(c.Args, "restart") && r.onRestart != nil {
			go r.onRestart()
		}
		return nil, nil
	}
	outboundIP = func() (net.IP, error) { return net.IPv4(127, 0, 0, 1), nil }
	detectVPN = func() (string, string) { return "", "" }
	lingerOff = func(context.Context) bool { return true }
	checkHost = func(context.Context) []runtime.Finding { return nil }
	joinWait = 10 * time.Second
	return r
}

func (r *joinRig) takeCalls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.calls
	r.calls = nil
	return c
}

// testServer is a real server's API on a loopback port.
func testServer(t *testing.T) (url, token string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null") // git, run by the object store, reads the process environment
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	objects, err := repo.Open(t.Context(), filepath.Join(dir, "objects.git"))
	if err != nil {
		t.Fatal(err)
	}
	token = "0123abcd"
	srv, err := httpapi.Open(t.Context(), httpapi.Options{Dir: filepath.Join(dir, "server"), Objects: objects, Token: token, Version: version})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { hs.Close(); srv.Close() })
	return hs.URL, token
}

// unusedURL is a loopback address nothing listens on.
func unusedURL(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return "http://" + l.Addr().String()
}

func TestNodesAddNeedsAReachableListen(t *testing.T) {
	r := newJoinRig(t)
	a := newMachine(t, r.stubs)
	code, out := a.sh("nodes", "add")
	for _, want := range []string{
		"it listens on 127.0.0.1:8743 only", "Run `swarm nodes add --listen <vpn-or-lan-ip>`",
		"pass `--url https://...` behind a reverse proxy",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if code != exitError || strings.Contains(out, "node join") || strings.Contains(out, "[server]\n") {
		t.Errorf("exit %d:\n%s", code, out)
	}

	// When a VPN interface is detected, suggest that exact IP instead of 0.0.0.0.
	detectVPN = func() (string, string) { return "100.64.0.10", "hub.tailnet.ts.net" }
	code, out = a.sh("nodes", "add")
	if code != exitError || !strings.Contains(out, "Run `swarm nodes add --listen 100.64.0.10`") {
		t.Errorf("VPN listen advice: exit %d:\n%s", code, out)
	}
}

// TestNodesAddListen: --listen sets [server] listen in the machine file,
// in the [server] table it already has, keeping the port and every other
// line, and goes on to print a short-lived ticket join line (never leaking the
// cluster admin token).
func TestNodesAddListen(t *testing.T) {
	r := newJoinRig(t)
	url, token := testServer(t)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(url, "http://"))
	a := newMachine(t, r.stubs)
	mine := "# mine\n[client]\nserver = \"" + url + "\"\n\n[server]\nnode = false  # keep\nlisten = \"127.0.0.1:" + port + "\"\n"
	a.file(a.conf(), mine)
	a.file(a.token(), token+"\n")
	code, out := a.sh("nodes", "add", "--listen", "0.0.0.0")
	if code != exitOK || !strings.Contains(out, "set [server] listen = \"0.0.0.0:"+port+"\"") || !strings.Contains(out, "--ticket 'swj_") {
		t.Fatalf("nodes add --listen: exit %d:\n%s", code, out)
	}
	if strings.Contains(out, token) {
		t.Errorf("nodes add leaked permanent cluster token into join output:\n%s", out)
	}
	if got, want := a.read(a.conf()), strings.Replace(mine, "listen = \"127.0.0.1:", "listen = \"0.0.0.0:", 1); got != want {
		t.Errorf("machine file:\n%s\nwant\n%s", got, want)
	}
	// This test server was not started by `swarm server`, so it cannot be
	// stopped from here; that is said, and the line printed all the same.
	if !strings.Contains(out, "could not stop the running server") {
		t.Errorf("output:\n%s", out)
	}

	// One address with its own port is taken as it is; a server on another
	// machine is not this machine's to change.
	code, out = a.sh("nodes", "add", "--listen", "127.0.0.1:"+port)
	if code != exitError || !strings.Contains(out, "listens on 127.0.0.1:"+port+" only") {
		t.Errorf("listen on loopback: exit %d:\n%s", code, out)
	}
	a.file(a.conf(), "[client]\nserver = \"http://192.0.2.1:8743\"\n")
	code, out = a.sh("nodes", "add", "--listen", "0.0.0.0")
	if code != exitError || !strings.Contains(out, "on another machine") {
		t.Errorf("remote server: exit %d:\n%s", code, out)
	}
}

// TestJoin: `nodes add` on the server's machine prints the line; `node
// join` from it on another machine writes the token and the server address,
// stops the machine's own server and installs the node's service; `node
// leave` undoes it.
func TestJoin(t *testing.T) {
	r := newJoinRig(t)
	url, token := testServer(t)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(url, "http://"))

	a := newMachine(t, r.stubs)
	a.file(a.conf(), "[client]\nserver = \""+url+"\"\n[server]\nlisten = \"0.0.0.0:"+port+"\"\n")
	a.file(a.token(), token+"\n")
	code, out := a.sh("nodes", "add")
	line := regexp.MustCompile(`(?m)^  (mkdir .*)$`).FindStringSubmatch(out)
	if code != exitOK || line == nil {
		t.Fatalf("nodes add: exit %d:\n%s", code, out)
	}
	ticketMatch := regexp.MustCompile(`--ticket '(swj_[^']+)'`).FindStringSubmatch(line[1])
	if ticketMatch == nil {
		t.Fatalf("join line missing short-lived ticket:\n%s", line[1])
	}
	if strings.Contains(out, token) {
		t.Fatalf("nodes add output leaked permanent cluster token:\n%s", out)
	}
	if want := joinTicketLine(url, ticketMatch[1]); line[1] != want {
		t.Errorf("join line\n%s\nwant\n%s", line[1], want)
	}
	for _, want := range []string{"Run this on the other machine (Linux):", "127.0.0.1 is a guess", "bubblewrap and passt",
		"`swarm install --service` keeps this server running"} {
		if !strings.Contains(out, want) {
			t.Errorf("nodes add output lacks %q:\n%s", want, out)
		}
	}

	b := newMachine(t, r.stubs)
	own := unusedURL(t)
	mine := "# b's own settings\n[node]\nname = \"b\"  # keep\n\n[client]\nserver = \"" + own + "\"\n"
	b.file(b.conf(), mine)
	b.file(b.token(), "b-local-operator-token\n")
	code, out = b.sh("node", "join", url, "--ticket", ticketMatch[1], "--no-service")
	if code != exitOK {
		t.Fatalf("join: exit %d:\n%s", code, out)
	}
	if got, want := b.read(b.conf()), strings.Replace(mine, own, url, 1); got != want {
		t.Errorf("machine file:\n%s\nwant\n%s", got, want)
	}
	scopedTok := strings.TrimSpace(b.read(b.nodeToken()))
	if info, err := os.Stat(b.nodeToken()); err != nil || info.Mode().Perm() != 0o600 || !strings.HasPrefix(scopedTok, "swn_") {
		t.Fatalf("scoped node-token file: %v %v %q", info, err, scopedTok)
	}
	if got := strings.TrimSpace(b.read(b.token())); got != "b-local-operator-token" {
		t.Fatalf("ticket join clobbered local operator token: %q", got)
	}
	for _, want := range []string{"the server at " + url + " answers", "exchanged join ticket for scoped token for node b",
		"wrote the token to " + b.nodeToken(), "set [client] server = \"" + url + "\" in " + b.conf(), "run `swarm node` to start the node"} {
		if !strings.Contains(out, want) {
			t.Errorf("join output lacks %q:\n%s", want, out)
		}
	}
	if calls := r.takeCalls(); len(calls) != 0 {
		t.Errorf("--no-service ran %q", calls)
	}

	// Again with the service (using the scoped token from above): the unit is
	// installed and restarted, and the node it starts reports.
	r.onRestart = func() {
		c, _ := api.New(url, scopedTok)
		c.Register(context.Background(), "b", api.NodeInfo{Protocol: api.ProtocolVersion, Epoch: uint64(time.Now().Unix()) + 1,
			Harnesses: map[string]api.HarnessStatus{
				"claude": {Installed: true, Ready: true},
				"codex":  {Installed: true, Detail: "the Codex login has expired; run `codex login`"},
				"pi":     {},
			}})
	}
	code, out = b.sh("node", "join", url, scopedTok)
	if code != exitOK {
		t.Fatalf("join with the service: exit %d:\n%s", code, out)
	}
	unit := install.UnitFile(b.env, b.home, install.NodeUnitName())
	if !strings.Contains(b.read(unit), "ExecStart=/opt/sw/bin/swarm node\n") {
		t.Errorf("unit:\n%s", b.read(unit))
	}
	want := []string{"--user daemon-reload", "--user enable swarm-node.service", "--user restart swarm-node.service"}
	if calls := r.takeCalls(); !slices.Equal(calls, want) {
		t.Errorf("systemctl calls %q, want %q", calls, want)
	}
	for _, want := range []string{"node b is ready; agents can run here with claude\n",
		"  codex: the Codex login has expired; run `codex login`\n", "run `loginctl enable-linger`"} {
		if !strings.Contains(out, want) {
			t.Errorf("join output lacks %q:\n%s", want, out)
		}
	}

	code, out = b.sh("node", "leave")
	if code != exitOK {
		t.Fatalf("leave: exit %d:\n%s", code, out)
	}
	want = []string{"--user disable --now swarm-node.service", "--user daemon-reload"}
	if calls := r.takeCalls(); !slices.Equal(calls, want) || exists(unit) {
		t.Errorf("systemctl calls %q, want %q; unit left: %v", calls, want, exists(unit))
	}
	if got, want := b.read(b.conf()), "# b's own settings\n[node]\nname = \"b\"  # keep\n\n[client]\n"; got != want {
		t.Errorf("machine file after leave:\n%q\nwant\n%q", got, want)
	}
	if exists(b.nodeToken()) {
		t.Error("the scoped node-token is still there")
	}
	if got := strings.TrimSpace(b.read(b.token())); got != "b-local-operator-token" {
		t.Errorf("node leave removed unrelated local operator token: %q", got)
	}
	if !strings.Contains(out, "the server at "+url+" no longer lists this node") {
		t.Errorf("leave output:\n%s", out)
	}
	lead, _ := api.New(url, token)
	if nodes, err := lead.Nodes(t.Context()); err != nil || len(nodes) != 0 {
		t.Errorf("the server still lists %+v %v", nodes, err)
	}
	if code, out = b.sh("node", "leave"); code != exitOK || !strings.Contains(out, "was not joined") {
		t.Errorf("leave twice: exit %d:\n%s", code, out)
	}

	// A server that cannot be reached does not stop the leave.
	gone := unusedURL(t)
	b.file(b.conf(), "[client]\nserver = \""+gone+"\"\n")
	b.file(b.token(), token+"\n")
	code, out = b.sh("node", "leave")
	if code != exitOK || !strings.Contains(out, "could not tell the server at "+gone) || exists(b.token()) {
		t.Errorf("leave with the server gone: exit %d:\n%s", code, out)
	}
}

// TestJoinRefusals: each refusal says what to do, and a refused join
// leaves the machine file as it was.
func TestJoinRefusals(t *testing.T) {
	r := newJoinRig(t)
	health := api.Health{OK: true, Protocol: api.ProtocolVersion, Version: version}
	nodes := http.StatusOK
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case api.RouteHealth.Path:
			json.NewEncoder(w).Encode(health)
		case api.RouteNodes.Path:
			w.WriteHeader(nodes)
			if nodes != http.StatusOK {
				json.NewEncoder(w).Encode(api.Error{Code: api.CodeUnauthorized, Message: "no"})
				return
			}
			w.Write([]byte("[]"))
		}
	}))
	defer hs.Close()

	m := newMachine(t, r.stubs)
	mine := "client.server = \"" + unusedURL(t) + "\"\n"
	m.file(m.conf(), mine)
	m.file(m.token(), "existing-operator-token\n")
	m.file(m.nodeToken(), "swn_existing\n")
	join := func(url, want string) {
		t.Helper()
		code, out := m.sh("node", "join", url, "tok-secret-value", "--no-service")
		if code != exitError || !strings.Contains(out, want) {
			t.Errorf("join %s: exit %d, want %q:\n%s", url, code, want, out)
		}
		if strings.Contains(out, "tok-secret-value") {
			t.Errorf("join error leaked credential:\n%s", out)
		}
		if got := m.read(m.conf()); got != mine {
			t.Errorf("the machine file changed:\n%s", got)
		}
		if got := m.read(m.token()); got != "existing-operator-token\n" {
			t.Errorf("the operator token changed: %q", got)
		}
		if got := m.read(m.nodeToken()); got != "swn_existing\n" {
			t.Errorf("the node token changed: %q", got)
		}
	}
	join("10.0.0.5:8743", "give it as http://HOST:PORT")
	join(unusedURL(t), "cannot reach the server at")
	health.Protocol = 0
	join(hs.URL, "they must match. Fetch the server's binary (`swarm nodes add` on its machine prints how) and retry")
	health.Protocol = api.ProtocolVersion
	nodes = http.StatusUnauthorized
	join(hs.URL, "refused the token: run `swarm nodes add` on its machine")
	// The server answers, but the dotted key would clash with the table the
	// edit adds: preflight rejects BEFORE touching credentials or config!
	nodes = http.StatusOK
	join(hs.URL, "add these two lines to it by hand:\n\n  [client]\n  server = \""+hs.URL+"\"")

	// Ticket join with clashing TOML must ALSO fail before redeeming the ticket!
	srvURL, srvTok := testServer(t)
	lead, _ := api.New(srvURL, srvTok)
	tr, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	code, out := m.sh("node", "join", srvURL, "--ticket", tr.Ticket, "--no-service")
	if code != exitError || !strings.Contains(out, "add these two lines to it by hand") {
		t.Fatalf("ticket join with bad TOML: exit %d:\n%s", code, out)
	}
	if strings.Contains(out, tr.Ticket) {
		t.Errorf("ticket join error leaked ticket:\n%s", out)
	}
	if m.read(m.nodeToken()) != "swn_existing\n" || m.read(m.token()) != "existing-operator-token\n" {
		t.Fatal("failed ticket join altered existing token files")
	}
	// Ticket must STILL be unconsumed (can be redeemed by a valid node!).
	tcl, _ := api.New(srvURL, tr.Ticket)
	if _, err := tcl.Join(t.Context(), api.JoinRequest{NodeID: "still-valid"}); err != nil {
		t.Fatalf("failed preflight consumed the join ticket: %v", err)
	}
}

func TestJoinRefusesReenrollWithActiveWork(t *testing.T) {
	r := newJoinRig(t)
	srvURL, srvTok := testServer(t)
	lead, _ := api.New(srvURL, srvTok)
	tr, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}

	m := newMachine(t, r.stubs)
	m.file(m.conf(), "[node]\nname = \"old-name\"\n[client]\nserver = \""+srvURL+"\"\n")
	m.file(m.nodeToken(), "swn_old\n")
	m.file(filepath.Join(config.StateDir(m.env), "node", "attempts", "r-busy-1", "spool", "state.json"), "{}")

	// Switching node identity while a local spool exists must refuse before redeeming ticket.
	code, out := m.sh("node", "join", srvURL, "--ticket", tr.Ticket, "--name", "new-name", "--no-service")
	if code != exitError || !strings.Contains(out, "local attempt r-busy-1 is still present") {
		t.Fatalf("re-enroll with active work: exit %d:\n%s", code, out)
	}
	if m.read(m.nodeToken()) != "swn_old\n" {
		t.Fatal("refused re-enroll overwrote token")
	}
	// Ticket remains unconsumed.
	tcl, _ := api.New(srvURL, tr.Ticket)
	if _, err := tcl.Join(t.Context(), api.JoinRequest{NodeID: "after-refusal"}); err != nil {
		t.Fatalf("refused re-enroll consumed ticket: %v", err)
	}
}

func TestUIRefusesScopedWorkerToken(t *testing.T) {
	r := newJoinRig(t)
	m := newMachine(t, r.stubs)
	m.file(m.conf(), "[client]\nserver = \""+unusedURL(t)+"\"\n")
	m.file(m.token(), "swn_worker_only_secret\n")
	code, out := m.sh("ui", "--no-open")
	if code != exitError || !strings.Contains(out, "scoped worker token") {
		t.Fatalf("swarm ui with worker token: exit %d:\n%s", code, out)
	}
	if strings.Contains(out, "swn_worker_only_secret") || strings.Contains(out, "?ticket=") || strings.Contains(out, "?token=") {
		t.Fatalf("swarm ui leaked scoped token into URL/output:\n%s", out)
	}
}

func TestJoinMissingReport(t *testing.T) {
	r := newJoinRig(t)
	url, token := testServer(t)
	m := newMachine(t, r.stubs)
	// Rejoin the test server. Leaving client.server at its default would
	// make join shut down the developer's own server before awaiting b.
	m.file(m.conf(), "[node]\nname = \"b\"\n[client]\nserver = \""+url+"\"\n")
	joinWait = time.Millisecond
	code, out := m.sh("node", "join", url, token)
	if code != exitError || !strings.Contains(out, "node b has not reported") || !strings.Contains(out, "journalctl --user") {
		t.Fatalf("join without a report: exit %d:\n%s", code, out)
	}
	if !exists(install.UnitFile(m.env, m.home, install.NodeUnitName())) {
		t.Fatal("a slow node should keep trying to register")
	}
}

func TestJoinHostProblems(t *testing.T) {
	n := api.NodeView{ID: "b", State: api.NodeReady, Info: api.NodeInfo{
		Harnesses: map[string]api.HarnessStatus{"claude": {Installed: true, Ready: true}},
		Problems:  []string{"pasta: missing"},
	}}
	out := strings.Join(nodeReport(n), "\n")
	if strings.Contains(out, "is ready") || strings.Contains(out, "agents can run") || !strings.Contains(out, "pasta: missing") {
		t.Fatalf("join with a failed host check:\n%s", out)
	}
}

func TestNodeLeaveBusy(t *testing.T) {
	for _, tt := range []struct {
		name        string
		local, race bool
	}{
		{name: "placed on the server"},
		{name: "placed while leaving", race: true},
		{name: "local spool while offline", local: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newJoinRig(t)
			m := newMachine(t, r.stubs)
			url := unusedURL(t)
			if tt.local {
				m.file(filepath.Join(config.StateDir(m.env), "node", "attempts", "r-example-1", "spool", "final.json"), "{}")
			} else {
				var drained atomic.Bool
				hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					switch req.URL.Path {
					case api.RouteNodes.Path:
						n := api.NodeView{ID: "b", State: api.NodeReady, Attempts: 1}
						if drained.Load() {
							n.State = api.NodeDraining
						} else if tt.race {
							n.Attempts = 0
						}
						json.NewEncoder(w).Encode([]api.NodeView{n})
					case api.RouteNodeDrain.Expand("b"):
						if !tt.race {
							t.Error("leave changed the drain state of a busy node")
						}
						drained.Store(true)
						w.Write([]byte("{}"))
					case api.RouteNodeLeave.Expand("b"):
						w.Write([]byte("{}"))
					default:
						t.Errorf("unexpected request %s", req.URL.Path)
					}
				}))
				defer hs.Close()
				url = hs.URL
			}
			mine := "[node]\nname = \"b\"\n[client]\nserver = \"" + url + "\"\n"
			m.file(m.conf(), mine)
			if !install.NodeService(t.Context(), (&cli{env: m.env, stdout: &bytes.Buffer{}}).installOptions("/opt/sw/bin/swarm"), false) {
				t.Fatal("install node service")
			}
			r.takeCalls()
			m.file(m.token(), "test-token\n")
			unit := install.UnitFile(m.env, m.home, install.NodeUnitName())
			code, out := m.sh("node", "leave")
			if code != exitError || !strings.Contains(out, "swarm drain b") || !strings.Contains(out, "--force") {
				t.Fatalf("busy leave: exit %d:\n%s", code, out)
			}
			if calls := r.takeCalls(); len(calls) != 0 || !exists(unit) || m.read(m.conf()) != mine || m.read(m.token()) != "test-token\n" {
				t.Fatalf("busy leave changed the installation, systemctl calls %q", calls)
			}
			code, out = m.sh("node", "leave", "--force")
			if code != exitOK || exists(unit) || exists(m.token()) || strings.Contains(m.read(m.conf()), "server =") {
				t.Fatalf("forced leave: exit %d:\n%s", code, out)
			}
		})
	}
}

func TestDoctorServer(t *testing.T) {
	health := api.Health{OK: true, Protocol: api.ProtocolVersion, Version: "v1.2"}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(health)
	}))
	defer hs.Close()
	check := func(server, level, detail string) {
		t.Helper()
		l, d := doctorServer(t.Context(), &config.Config{Client: config.Client{Server: server}})
		if l != level || !strings.Contains(d, detail) {
			t.Errorf("%s: %s %s, want %s %q", server, l, d, level, detail)
		}
	}
	check(unusedURL(t), "ok", "not running (starts on first use)")
	check(hs.URL, "ok", "running at "+hs.URL+", version v1.2")
	health.Protocol = 0
	check(hs.URL, "fail", "the next call restarts it with this version")
}

// TestNodesAddFromAJoinedMachine: a machine that is itself a node of a
// server on another machine prints that server's address and its own copy
// of the token.
func TestNodesAddFromAJoinedMachine(t *testing.T) {
	var ip string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			ip = n.IP.String()
			break
		}
	}
	if ip == "" {
		t.Skip("no address other than loopback")
	}
	r := newJoinRig(t)
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	t.Setenv("all_proxy", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
	objects, err := repo.Open(t.Context(), filepath.Join(t.TempDir(), "objects.git"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := httpapi.Open(t.Context(), httpapi.Options{Dir: t.TempDir(), Objects: objects, Token: "remote-token", Version: version})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewUnstartedServer(srv.Handler())
	hs.Listener.Close()
	hs.Listener = l
	hs.Start()
	t.Cleanup(func() { hs.Close(); srv.Close() })

	m := newMachine(t, r.stubs)
	m.file(m.conf(), "[client]\nserver = \""+hs.URL+"\"\n")
	m.file(m.token(), "remote-token\n")
	code, out := m.sh("nodes", "add")
	if code != exitOK || !strings.Contains(out, "--ticket 'swj_") || strings.Contains(out, "remote-token") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if strings.Contains(out, "guess") || strings.Contains(out, "install --service") {
		t.Errorf("a remote server's address is no guess, and its service is not this machine's:\n%s", out)
	}
}

func TestNodesAddURLAndSSHPushAndRevoke(t *testing.T) {
	r := newJoinRig(t)
	srvURL, token := testServer(t)
	a := newMachine(t, r.stubs)
	// Loopback [server] listen works cleanly when --url advertises an HTTPS reverse proxy!
	a.file(a.conf(), "[client]\nserver = \""+srvURL+"\"\n[server]\nlisten = \"127.0.0.1:8743\"\n")
	a.file(a.token(), token+"\n")
	code, out := a.sh("nodes", "add", "--url", "https://swarm.example.com", "--ttl", "15m", "--uses", "3")
	if code != exitOK || !strings.Contains(out, "https://swarm.example.com/v1/binary") || !strings.Contains(out, "3 uses") {
		t.Fatalf("nodes add --url: exit %d:\n%s", code, out)
	}

	// Sub-second, fractional-second, and >24h TTLs are rejected upfront.
	if code, out := a.sh("nodes", "add", "--url", "https://swarm.example.com", "--ttl", "500ms"); code != exitError || !strings.Contains(out, "at least 1s") {
		t.Fatalf("sub-second ttl: exit %d:\n%s", code, out)
	}
	if code, out := a.sh("nodes", "add", "--url", "https://swarm.example.com", "--ttl", "1500ms"); code != exitError || !strings.Contains(out, "whole number of seconds") {
		t.Fatalf("fractional ttl: exit %d:\n%s", code, out)
	}
	if code, out := a.sh("nodes", "add", "--url", "https://swarm.example.com", "--ttl", "48h"); code != exitError || !strings.Contains(out, "at most 24h") {
		t.Fatalf("excessive ttl: exit %d:\n%s", code, out)
	}

	// SSH push mode: probes uname, checks health & mints ticket BEFORE pushing,
	// falls back to server binary when local SHA differs from server's, stages
	// with .prev rollback, and pipes single-use ticket over stdin only.
	fakeLocalBin := filepath.Join(t.TempDir(), "swarm")
	if err := os.WriteFile(fakeLocalBin, []byte("different-local-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldSelf := updateSelf
	t.Cleanup(func() { updateSelf = oldSelf })
	updateSelf = func() (string, error) { return fakeLocalBin, nil }

	unameMachine := "x86_64"
	if goruntime.GOARCH == "arm64" {
		unameMachine = "aarch64"
	}

	type sshCall struct {
		target, cmd, stdin string
	}
	var calls []sshCall
	var receivedTicket string
	failJoin := false
	sshExec = func(_ context.Context, target, cmd string, stdin io.Reader, stdout, _ io.Writer) error {
		var in []byte
		if stdin != nil {
			in, _ = io.ReadAll(stdin)
		}
		calls = append(calls, sshCall{target: target, cmd: cmd, stdin: string(in)})
		switch {
		case cmd == "uname -s -m":
			io.WriteString(stdout, "Linux "+unameMachine+"\n")
		case strings.HasPrefix(cmd, "rm -f "):
			// Best-effort cleanup after a failed join: nothing to model.
		case strings.Contains(decodeShBootstrap(t, cmd), "node join"):
			receivedTicket = strings.TrimSpace(string(in))
			if failJoin {
				return errors.New("exit status 1")
			}
			io.WriteString(stdout, "node gpu1 is ready; agents can run here with pi\n")
		}
		return nil
	}

	code, out = a.sh("nodes", "add", "vit@gpu-box", "--url", srvURL, "--name", "gpu1", "--max-tasks", "2")
	if code != exitOK || len(calls) != 3 {
		t.Fatalf("ssh push: exit %d calls=%d\n%s", code, len(calls), out)
	}
	// Because fakeLocalBin's SHA differs from testServer's /proc/self/exe, SSH push
	// MUST stream the server's authoritative executable rather than fakeLocalBin!
	if calls[1].stdin == "different-local-binary" || len(calls[1].stdin) == 0 {
		t.Fatalf("expected authoritative server binary stream, got len=%d prefix=%q", len(calls[1].stdin), calls[1].stdin[:min(len(calls[1].stdin), 24)])
	}
	// Push stages ONLY into an attempt-specific swarm.new.<hex> file (never
	// overwriting swarm before commit, never sharing the stage with another
	// concurrent enrollment!), and the script travels base64-encoded through a
	// fixed POSIX bootstrap so non-POSIX remote login shells (fish, tcsh)
	// cannot break it.
	inner := decodeShBootstrap(t, calls[1].cmd)
	stage1 := extractStagePath(t, inner)
	if strings.Contains(calls[1].cmd, "mv -f") {
		t.Fatalf("push command must never move over the installed binary: %q", calls[1].cmd)
	}
	inner2 := decodeShBootstrap(t, calls[2].cmd)
	if !strings.Contains(inner2, stage1+" node join") || !strings.Contains(inner2, "--ticket-stdin") || !strings.Contains(inner2, "--name 'gpu1'") || !strings.Contains(inner2, "--max-tasks 2") || !strings.Contains(inner2, "trap - EXIT") {
		t.Fatalf("remote join cmd = %q (inner %q)", calls[2].cmd, inner2)
	}
	if !strings.Contains(inner2, "trap 'rm -f "+stage1+"' EXIT") {
		t.Fatalf("join script must clean up exactly its own stage %s: %q", stage1, inner2)
	}
	if strings.Contains(calls[2].cmd, "swj_") || !strings.HasPrefix(receivedTicket, "swj_") {
		t.Fatalf("ticket must pass via stdin only: cmd=%q stdin=%q", calls[2].cmd, receivedTicket)
	}

	// Verify SSH push returns error if remote join fails (the remote trap and the
	// best-effort cleanup ssh remove the staged binary), and that a SECOND push
	// stages into a DIFFERENT file so concurrent enrollments cannot clobber or
	// delete each other's staged binary.
	calls = nil
	failJoin = true
	if code, _ := a.sh("nodes", "add", "vit@gpu-box", "--url", srvURL, "--name", "gpu1"); code != exitError {
		t.Fatalf("failed remote join returned %d, want error", code)
	}
	if len(calls) != 4 {
		t.Fatalf("failed remote join: %v", calls)
	}
	stage2 := extractStagePath(t, decodeShBootstrap(t, calls[1].cmd))
	if stage2 == stage1 {
		t.Fatalf("two enrollments shared the staging path %s", stage2)
	}
	if want := "rm -f " + stage2; calls[3].cmd != want {
		t.Fatalf("failed remote join cleanup = %q, want exactly %q", calls[3].cmd, want)
	}
	failJoin = false

	// Redeem the first ticket via `node join --ticket-stdin --name gpu1 --max-tasks 2 --no-service`
	// on a second isolated machine, then revoke it from the primary via `swarm nodes revoke gpu1`!
	b := newMachine(t, r.stubs)
	b.file(b.conf(), "[client]\nserver = \""+unusedURL(t)+"\"\n")
	var bOut bytes.Buffer
	bCli := &cli{stdin: strings.NewReader(receivedTicket + "\n"), stdout: &bOut, stderr: &bOut, env: b.env, cwd: b.home}
	if bCode := runNodeJoin(bCli, []string{srvURL, "--ticket-stdin", "--name", "gpu1", "--max-tasks", "2", "--no-service"}); bCode != exitOK {
		t.Fatalf("node join --ticket-stdin: exit %d\n%s", bCode, bOut.String())
	}
	cfg, err := config.Load(config.Options{Env: b.env})
	if err != nil || cfg.Node.Name != "gpu1" || cfg.Node.MaxTasks != 2 {
		t.Fatalf("joined machine config = %+v, err=%v", cfg, err)
	}
	scopedTok := strings.TrimSpace(b.read(b.nodeToken()))
	if !strings.HasPrefix(scopedTok, "swn_") {
		t.Fatalf("expected scoped node-token, got %q", scopedTok)
	}
	if exists(b.token()) {
		t.Fatalf("ticket join should write node-token, not operator token file")
	}
	code, out = a.sh("nodes", "revoke", "gpu1")
	if code != exitOK || !strings.Contains(out, "revoked node gpu1") {
		t.Fatalf("nodes revoke: exit %d\n%s", code, out)
	}
	cl, _ := api.New(srvURL, scopedTok)
	if _, err := cl.Nodes(t.Context()); !hasAPICode(err, api.CodeUnauthorized) {
		t.Fatalf("revoked gpu1 token still works: %v", err)
	}
}

func TestJoinLineQuotesIPv6(t *testing.T) {
	got := joinTicketLine("http://[fd00::1]:8743", "swj_abc123")
	for _, want := range []string{
		"'http://[fd00::1]:8743/v1/binary?os=linux&arch='$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')",
		"node join 'http://[fd00::1]:8743' --ticket 'swj_abc123'",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("joinTicketLine = %q, want %q", got, want)
		}
	}
}

// extractStagePath recovers the attempt-specific staging path (~/.local/bin/
// swarm.new.<hex>) from an emitted remote script.
func extractStagePath(t *testing.T, inner string) string {
	t.Helper()
	m := regexp.MustCompile(`cat > (\S+)`).FindStringSubmatch(inner)
	if m == nil {
		t.Fatalf("emitted script has no staging file: %q", inner)
	}
	stage := m[1]
	if !regexp.MustCompile(`^~/\.local/bin/swarm\.new\.[0-9a-f]{16}$`).MatchString(stage) {
		t.Fatalf("staging path %q is not an attempt-specific swarm.new.<hex> path", stage)
	}
	return stage
}

// decodeShBootstrap recovers the remote script from the base64 sshBootstrap
// wrapper and verifies the outer command is login-shell-safe: exactly two
// single quotes and no '!' (which tcsh history-expands even noninteractively).
func decodeShBootstrap(t *testing.T, cmd string) string {
	t.Helper()
	const prefix = "sh -c 's=$(printf %s "
	const suffix = " | base64 -d) && eval \"$s\"'"
	if !strings.HasPrefix(cmd, prefix) || !strings.HasSuffix(cmd, suffix) {
		t.Fatalf("command not wrapped in the base64 ssh bootstrap (remote login shells like fish/tcsh would break on raw POSIX syntax): %q", cmd)
	}
	if strings.Contains(cmd, "!") || strings.Count(cmd, "'") != 2 {
		t.Fatalf("outer bootstrap must contain no '!' and no single quotes beyond the pair: %q", cmd)
	}
	raw, err := base64.StdEncoding.DecodeString(cmd[len(prefix) : len(cmd)-len(suffix)])
	if err != nil {
		t.Fatalf("bootstrap payload is not base64: %v", err)
	}
	return string(raw)
}

// TestPushNodeSSHEmittedCommandsUnderLoginShells executes the EXACT emitted
// ssh command string under /bin/sh and, when installed, bash and fish, with a
// URL containing an apostrophe and an exclamation mark: binary stdin (the
// staged file) and ticket stdin must arrive byte-identical, a failed chmod
// must clean up the staged file via the trap, and a failed join must remove
// the staged file without touching a committed binary.
func TestPushNodeSSHEmittedCommandsUnderLoginShells(t *testing.T) {
	// A URL path that breaks naive quoting: fish 4.x rejects the nested quotes
	// and tcsh history-expands the '!'.
	const nastyURL = "http://gpu-box:8080/it's!/path"
	// The staged "binary": a runnable script whose bytes include the nasty
	// characters, so cat must preserve stdin byte-for-byte.
	const fakeBin = "#!/bin/sh\n# it's a binary! with 'quotes', \"dquotes\", $(stuff), `ticks` and \\backslash\nexit 0\n"

	shells := []string{"/bin/sh"}
	for _, extra := range []string{"bash", "fish", "tcsh"} {
		if p, err := exec.LookPath(extra); err == nil {
			shells = append(shells, p)
		}
	}

	for _, shell := range shells {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			stage := "~/.local/bin/" + config.AppName + ".new.0a1b2c3d"
			pushCmd, joinCmd := sshPushScripts(stage, "dev", nastyURL, "gpu1", 2, nil)

			// Push: binary stdin lands byte-identical at the attempt's stage file, verified.
			home := t.TempDir()
			runSh := func(cmd string, stdin []byte, env ...string) error {
				c := exec.Command(shell, "-c", cmd)
				c.Stdin = bytes.NewReader(stdin)
				c.Env = append(os.Environ(), append([]string{"HOME=" + home}, env...)...)
				return c.Run()
			}
			if err := runSh(sshBootstrap(pushCmd), []byte(fakeBin)); err != nil {
				t.Fatalf("push under %s: %v", shell, err)
			}
			staged := filepath.Join(home, ".local", "bin", config.AppName+".new.0a1b2c3d")
			got, err := os.ReadFile(staged)
			if err != nil {
				t.Fatalf("staged file missing: %v", err)
			}
			if string(got) != fakeBin {
				t.Fatalf("binary stdin corrupted: got %q, want %q", got, fakeBin)
			}

			// Join: ticket stdin arrives untouched and the server URL keeps its
			// apostrophe and '!' through every shell layer.
			os.Remove(staged)
			ticket := "swj_it's!ticket\n"
			fakeJoin := "#!/bin/sh\nprintf '%s' \"$*\" > \"$HOME/join_args\"\ncat > \"$HOME/join_ticket\"\nexit 0\n"
			if err := os.WriteFile(staged, []byte(fakeJoin), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := runSh(sshBootstrap(joinCmd), []byte(ticket)); err != nil {
				t.Fatalf("join under %s: %v", shell, err)
			}
			if got := mustRead(t, filepath.Join(home, "join_ticket")); got != ticket {
				t.Fatalf("ticket stdin corrupted: got %q, want %q", got, ticket)
			}
			if got := mustRead(t, filepath.Join(home, "join_args")); !strings.Contains(got, nastyURL) || !strings.Contains(got, "--name gpu1") || !strings.Contains(got, "--max-tasks 2") || !strings.Contains(got, "--ticket-stdin") {
				t.Fatalf("join args under %s = %q, want the raw nasty URL and flags", shell, got)
			}

			// Failed join: the trap removes swarm.new (pre-commit), exit code kept.
			if err := os.WriteFile(staged, []byte("#!/bin/sh\nexit 7\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := runSh(sshBootstrap(joinCmd), []byte(ticket)); err == nil {
				t.Fatalf("failed join under %s returned success", shell)
			}
			if exists(staged) {
				t.Fatalf("failed join under %s left swarm.new behind", shell)
			}

			// Failed staging (chmod fails): the EXIT trap removes the staged file.
			os.Remove(staged)
			stub := t.TempDir()
			if err := os.WriteFile(filepath.Join(stub, "chmod"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := runSh(sshBootstrap(pushCmd), []byte(fakeBin), "PATH="+stub+string(os.PathListSeparator)+os.Getenv("PATH")); err == nil {
				t.Fatalf("failed push under %s returned success", shell)
			}
			if exists(staged) {
				t.Fatalf("failed staging under %s left the stage file behind", shell)
			}

			// Attempt-specific staging: two concurrent enrollments stage into
			// separate files, and one attempt's failure cleanup (its trap removing
			// its own stage) leaves the OTHER attempt's staged binary intact.
			if shell == "/bin/sh" {
				home2 := t.TempDir()
				stageA := "~/.local/bin/" + config.AppName + ".new.aaaaaaaa"
				stageB := "~/.local/bin/" + config.AppName + ".new.bbbbbbbb"
				pushA, _ := sshPushScripts(stageA, "dev", nastyURL, "", 0, nil)
				pushB, _ := sshPushScripts(stageB, "dev", nastyURL, "", 0, nil)
				runIn := func(cmd string) error {
					c := exec.Command(shell, "-c", cmd)
					c.Stdin = bytes.NewReader([]byte(fakeBin))
					c.Env = append(os.Environ(), "HOME="+home2)
					return c.Run()
				}
				if err := runIn(sshBootstrap(pushA)); err != nil {
					t.Fatalf("push A under %s: %v", shell, err)
				}
				if err := runIn(sshBootstrap(pushB)); err != nil {
					t.Fatalf("push B under %s: %v", shell, err)
				}
				// Attempt B fails after staging and its trap cleans up B only.
				if err := runIn("rm -f " + stageB); err != nil {
					t.Fatal(err)
				}
				if exists(filepath.Join(home2, ".local", "bin", config.AppName+".new.aaaaaaaa")) == false {
					t.Fatalf("attempt B's cleanup deleted attempt A's staged binary under %s", shell)
				}
				if exists(filepath.Join(home2, ".local", "bin", config.AppName+".new.bbbbbbbb")) {
					t.Fatalf("attempt B's stage survived its own cleanup under %s", shell)
				}
			}
		})
	}
}

// TestSSHBootstrapDecodeFailure: a corrupted payload exits non-zero and never
// evals the script.
func TestSSHBootstrapDecodeFailure(t *testing.T) {
	const prefix = "sh -c 's=$(printf %s "
	const suffix = " | base64 -d) && eval \"$s\"'"
	cmd := sshBootstrap("touch $HOME/MUST_NOT_EXIST")
	// Corrupt one payload character (a valid base64 char, so decoding still
	// runs but produces garbage that never reaches the script's commands).
	rest := cmd[len(prefix):]
	i := strings.Index(rest, " | base64")
	payload := rest[:i]
	repl := "A"
	if payload[:1] == "A" {
		repl = "B"
	}
	cmd = prefix + repl + payload[1:] + rest[i:] + suffix
	home := t.TempDir()
	c := exec.Command("/bin/sh", "-c", cmd)
	c.Env = append(os.Environ(), "HOME="+home)
	if err := c.Run(); err == nil {
		t.Fatal("corrupted bootstrap payload still exited zero")
	}
	if exists(filepath.Join(home, "MUST_NOT_EXIST")) {
		t.Fatal("decode failure still eval'd the script")
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(b)
}

// TestPushNodeSSHRunsUnderPOSIXSh executes the generated remote commands with
// /bin/sh -c to prove the POSIX syntax survives the `sh -c` quoting, both on
// success and on the failure branch that must clean up swarm.new.
func TestPushNodeSSHRunsUnderPOSIXSh(t *testing.T) {
	r := newJoinRig(t)
	srvURL, token := testServer(t) // testServer points HOME at a fresh temp dir
	a := newMachine(t, r.stubs)
	a.file(a.conf(), "[client]\nserver = \""+srvURL+"\"\n[server]\nlisten = \"127.0.0.1:8743\"\n")
	a.file(a.token(), token+"\n")

	unameMachine := "x86_64"
	if goruntime.GOARCH == "arm64" {
		unameMachine = "aarch64"
	}
	// The pushed "binary" stands in for the real one: it succeeds for any
	// argument except `node join`, which fails with exit 7 when failJoin is set.
	var failJoin bool
	// The stage file is attempt-specific (swarm.new.<hex>); find it by glob.
	stagedGlob := filepath.Join(os.Getenv("HOME"), ".local", "bin", "swarm.new.*")
	sshExec = func(_ context.Context, _, cmd string, stdin io.Reader, stdout, _ io.Writer) error {
		if cmd == "uname -s -m" {
			io.WriteString(stdout, "Linux "+unameMachine+"\n")
			return nil
		}
		// Execute the EXACT emitted command string under /bin/sh (the login
		// shell stand-in), substituting the fake "binary" for the real download
		// on stdin; every other byte (stdin, quoting, traps) passes through.
		script := "#!/bin/sh\n# it's a fake!\n[ \"$1\" = node ] && exit " + strconv.Itoa(map[bool]int{false: 0, true: 7}[failJoin]) + "\nexit 0\n"
		c := exec.Command("/bin/sh", "-c", cmd)
		c.Stdin = strings.NewReader(script)
		c.Stdout, c.Stderr = stdout, os.Stderr
		return c.Run()
	}

	// Success: the inner POSIX command runs cleanly, the stage file stays
	// staged until the (real) join commits it, and the push reports success.
	code, _ := a.sh("nodes", "add", "vit@gpu-box", "--url", srvURL, "--name", "gpu1")
	staged, _ := filepath.Glob(stagedGlob)
	if code != exitOK || len(staged) != 1 {
		t.Fatalf("successful push: exit %d, staged=%v", code, staged)
	}
	for _, f := range staged {
		os.Remove(f)
	}

	// Failure: `node join` exits 7, so the trap must remove the stage file and
	// propagate the failure exit code.
	failJoin = true
	if code, _ := a.sh("nodes", "add", "vit@gpu-box", "--url", srvURL); code != exitError {
		t.Fatalf("failed push returned %d, want error", code)
	}
	if staged, _ := filepath.Glob(stagedGlob); len(staged) != 0 {
		t.Fatalf("failed remote join left the staged binary behind: %v", staged)
	}
}

// TestJoinLegacyTokenMigrationNote: moving an already-remote worker from the
// legacy shared token file to the scoped node-token prints one migration note;
// a first join from a machine without a configured server stays silent.
func TestJoinLegacyTokenMigrationNote(t *testing.T) {
	r := newJoinRig(t)
	oldRemote := unusedURL(t)
	srvURL, srvTok := testServer(t)
	lead, _ := api.New(srvURL, srvTok)

	// Migrate: previously joined to another machine's server, legacy token on disk.
	m := newMachine(t, r.stubs)
	m.file(m.conf(), "[node]\nname = \"mig\"\n[client]\nserver = \""+oldRemote+"\"\n")
	m.file(m.token(), "legacy-operator-secret\n")
	tr, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	code, out := m.sh("node", "join", srvURL, "--ticket", tr.Ticket, "--no-service")
	if code != exitOK {
		t.Fatalf("migrating join: exit %d:\n%s", code, out)
	}
	if !strings.HasPrefix(strings.TrimSpace(m.read(m.nodeToken())), "swn_") {
		t.Fatalf("migrating join wrote %q to node-token", m.read(m.nodeToken()))
	}
	if want := "note: legacy " + m.token() + " is still on disk; remove it if this machine no longer needs operator access"; !strings.Contains(out, want) {
		t.Errorf("migration join output lacks %q:\n%s", want, out)
	}

	// Join from a machine whose OWN local server is configured: no note even
	// with a legacy token file on disk.
	own := unusedURL(t)
	_, ownPort, _ := net.SplitHostPort(strings.TrimPrefix(own, "http://"))
	m2 := newMachine(t, r.stubs)
	m2.file(m2.conf(), "[node]\nname = \"own\"\n[server]\nlisten = \"127.0.0.1:"+ownPort+"\"\n[client]\nserver = \""+own+"\"\n")
	m2.file(m2.token(), "legacy-operator-secret\n")
	tr2, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	code, out = m2.sh("node", "join", srvURL, "--ticket", tr2.Ticket, "--no-service")
	if code != exitOK || strings.Contains(out, "note: legacy") {
		t.Fatalf("join from a machine with its own local server: exit %d:\n%s", code, out)
	}

	// Re-enrolling a worker that ALREADY used the scoped node-token stays
	// silent even with the legacy file on disk: no conversion happened.
	m3 := newMachine(t, r.stubs)
	m3.file(m3.conf(), "[node]\nname = \"re\"\n[client]\nserver = \""+unusedURL(t)+"\"\n")
	m3.file(m3.token(), "legacy-operator-secret\n")
	m3.file(m3.nodeToken(), "swn_already_scoped\n")
	tr3, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	code, out = m3.sh("node", "join", srvURL, "--ticket", tr3.Ticket, "--no-service")
	if code != exitOK {
		t.Fatalf("re-enrolling an already scoped worker: exit %d:\n%s", code, out)
	}
	if strings.Contains(out, "note: legacy") {
		t.Fatalf("re-enrollment repeated the migration note for an already-scoped worker:\n%s", out)
	}

	// A worker ALREADY using the node-token file with a SHARED (non-swn_)
	// credential stays silent too: the notice is about where the previous
	// credential lived, not its contents — an unused legacy file is not a
	// migration.
	m4 := newMachine(t, r.stubs)
	m4.file(m4.conf(), "[node]\nname = \"shared\"\n[client]\nserver = \""+unusedURL(t)+"\"\n")
	m4.file(m4.token(), "legacy-operator-secret\n")
	m4.file(m4.nodeToken(), "shared-worker-secret\n")
	tr4, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	code, out = m4.sh("node", "join", srvURL, "--ticket", tr4.Ticket, "--no-service")
	if code != exitOK {
		t.Fatalf("joining a worker with a shared credential in node-token: exit %d:\n%s", code, out)
	}
	if strings.Contains(out, "note: legacy") {
		t.Fatalf("migration note fired for a shared credential already in node-token:\n%s", out)
	}
}

// TestStageTargetOf: both staging forms resolve cleanly to the final binary
// path — pull-mode `swarm.new` and the attempt-specific `swarm.new.<hex>` —
// while an installed binary whose path merely mentions ".new" is never
// mistaken for a staging file.
func TestStageTargetOf(t *testing.T) {
	type want struct {
		target string
		staged bool
	}
	for tc, want := range map[string]want{
		"/home/u/.local/bin/swarm.new":                  {"/home/u/.local/bin/swarm", true},
		"/home/u/.local/bin/swarm.new.0a1b2c3d4e5f6789": {"/home/u/.local/bin/swarm", true},
		"/home/u/.local/bin/swarm.new.a":                {"/home/u/.local/bin/swarm.new.a", false},
		"/home/u/.local/bin/swarm":                      {"/home/u/.local/bin/swarm", false},
		"/opt/new.dir/swarm":                            {"/opt/new.dir/swarm", false},
		"/home/u/.local/bin/swarm.new.NOTEAM":           {"/home/u/.local/bin/swarm.new.NOTEAM", false},
	} {
		got, staged := stageTargetOf(tc)
		if got != want.target || staged != want.staged {
			t.Errorf("stageTargetOf(%q) = (%q, %v), want (%q, %v)", tc, got, staged, want.target, want.staged)
		}
	}
}

// TestStagedBinPathUnique: every push enrollment derives a different
// attempt-specific staging path, so concurrent enrollments never share (or
// delete) one staged binary.
func TestStagedBinPathUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		p, err := stagedBinPath("~/.local/bin/" + config.AppName)
		if err != nil {
			t.Fatal(err)
		}
		if seen[p] {
			t.Fatalf("stagedBinPath repeated %s", p)
		}
		seen[p] = true
		if target, staged := stageTargetOf(p); !staged || target != "~/.local/bin/"+config.AppName {
			t.Fatalf("stageTargetOf(%q) = (%q, %v), want the installed binary path", p, target, staged)
		}
	}
}

// TestIsOwnServerCaseInsensitive: host aliases differing only in case name
// the same local server (an old client URL of http://LOCALHOST:PORT against a
// 127.0.0.1:PORT listener), so the migration notice never misidentifies it.
func TestIsOwnServerCaseInsensitive(t *testing.T) {
	for _, tc := range []struct {
		client, listen string
		own            bool
	}{
		{"http://LOCALHOST:8743", "127.0.0.1:8743", true},
		{"http://LocalHost:123", "127.0.0.1:123", true},
		{"http://127.0.0.1:8743", "127.0.0.1:8743", true},
		{"http://127.0.0.1:8744", "127.0.0.1:8743", false},
		{"http://gpu-box:8743", "127.0.0.1:8743", false},
	} {
		if got := isOwnServer(tc.client, tc.listen); got != tc.own {
			t.Errorf("isOwnServer(%q, %q) = %v, want %v", tc.client, tc.listen, got, tc.own)
		}
	}
	if !loopbackURL("http://LOCALHOST:9") {
		t.Error("loopbackURL misses an uppercase LOCALHOST")
	}
}

func TestNodeLeavePreservesOwnServerToken(t *testing.T) {
	r := newJoinRig(t)
	m := newMachine(t, r.stubs)
	m.file(m.conf(), "[server]\nlisten = \"0.0.0.0:19876\"\n\n[client]\nserver = \"http://127.0.0.1:19876\"\n")
	m.file(m.token(), "local-server-token\n")
	code, out := m.sh("node", "leave")
	if code != exitOK {
		t.Fatalf("node leave exit %d:\n%s", code, out)
	}
	if got := strings.TrimSpace(m.read(m.token())); got != "local-server-token" {
		t.Fatalf("own server token was altered or removed: %q", got)
	}
}

func TestJoinDefaultEmbeddedNodeRefusesActiveWork(t *testing.T) {
	r := newJoinRig(t)
	srvURL, srvTok := testServer(t)
	lead, _ := api.New(srvURL, srvTok)
	tr, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Default embedded node: NO config.toml, NO node unit, NO node-token, SAME hostname!
	m := newMachine(t, r.stubs)
	m.file(filepath.Join(config.StateDir(m.env), "node", "attempts", "r-emb-1", "spool", "state.json"), "{}")
	code, out := m.sh("node", "join", srvURL, "--ticket", tr.Ticket, "--no-service")
	if code != exitError || !strings.Contains(out, "local attempt r-emb-1 is still present") {
		t.Fatalf("embedded node active-work refusal: exit %d:\n%s", code, out)
	}
	// Ticket must remain unconsumed.
	tcl, _ := api.New(srvURL, tr.Ticket)
	if _, err := tcl.Join(t.Context(), api.JoinRequest{NodeID: "after-embedded-refusal"}); err != nil {
		t.Fatalf("ticket consumed despite embedded active-work refusal: %v", err)
	}
}

func TestCredentialSeparationTransitionsAndGuards(t *testing.T) {
	r := newJoinRig(t)
	srvURL, srvTok := testServer(t)
	lead, _ := api.New(srvURL, srvTok)
	tr, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}

	m := newMachine(t, r.stubs)
	// Explicit empty token_file = "" must still place scoped worker token in node-token,
	// preserving any prior local operator <state>/token.
	m.file(m.conf(), "[node]\nname = \"w1\"\n[client]\nserver = \""+unusedURL(t)+"\"\ntoken_file = \"\"\n")
	m.file(m.token(), "local-operator-secret\n")
	code, out := m.sh("node", "join", srvURL, "--ticket", tr.Ticket, "--no-service")
	if code != exitOK {
		t.Fatalf("ticket join with empty token_file: exit %d:\n%s", code, out)
	}
	if !strings.HasPrefix(strings.TrimSpace(m.read(m.nodeToken())), "swn_") {
		t.Fatalf("expected swn_ in node-token, got %q", m.read(m.nodeToken()))
	}
	if strings.TrimSpace(m.read(m.token())) != "local-operator-secret" {
		t.Fatalf("ticket join overwrote local operator token: %q", m.read(m.token()))
	}

	// Enrolled worker pointing at a different server (or even a same-port loopback
	// ssh -R tunnel!) MUST NOT leak its prior local operator token via `swarm ui`
	// or `client.Open`!
	code, out = m.sh("ui", "--no-open")
	if code != exitError || !strings.Contains(out, "enrolled as a worker") || strings.Contains(out, "local-operator-secret") {
		t.Fatalf("swarm ui on ticket-enrolled worker: exit %d:\n%s", code, out)
	}
	if _, err := client.Open(t.Context(), client.Options{Dir: m.home, Getenv: m.env, Stderr: io.Discard}); err == nil || !strings.Contains(err.Error(), "enrolled as a worker") {
		t.Fatalf("client.Open on ticket-enrolled worker = %v, want worker refusal", err)
	}
	// Verify same-port loopback tunnel (127.0.0.1:8743 matching server.listen) is ALSO guarded while node-token exists.
	mTunnel := newMachine(t, r.stubs)
	mTunnel.file(mTunnel.conf(), "[server]\nlisten = \"127.0.0.1:19444\"\n[client]\nserver = \"http://127.0.0.1:19444\"\n")
	mTunnel.file(mTunnel.token(), "local-operator-secret\n")
	mTunnel.file(mTunnel.nodeToken(), "swn_tunneled\n")
	if code, out := mTunnel.sh("ui", "--no-open"); code != exitError || !strings.Contains(out, "enrolled as a worker") || strings.Contains(out, "local-operator-secret") {
		t.Fatalf("same-port loopback tunnel swarm ui: exit %d:\n%s", code, out)
	}

	// Switching back to a direct shared-token join clears the server's scoped
	// token reservation AND removes the superseded node-token so registering w1
	// with the shared token succeeds cleanly!
	code, out = m.sh("node", "join", srvURL, srvTok, "--no-service")
	if code != exitOK {
		t.Fatalf("direct shared-token re-join: exit %d:\n%s", code, out)
	}
	if exists(m.nodeToken()) {
		t.Fatal("direct shared-token join left stale node-token behind")
	}
	cfg, err := config.Load(config.Options{Env: m.env})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := readNodeToken(cfg, m.env); err != nil || got != srvTok {
		t.Fatalf("readNodeToken after shared-token switch = (%q, %v), want %q", got, err, srvTok)
	}
	sharedCl, err := api.New(srvURL, srvTok)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sharedCl.Register(t.Context(), "w1", api.NodeInfo{Protocol: api.ProtocolVersion, Epoch: 1, OS: goruntime.GOOS, Arch: goruntime.GOARCH}); err != nil {
		t.Fatalf("register w1 with shared token after conversion failed: %v", err)
	}
}

func TestStagedBinaryCommitAndPreflightAndLeaveServerError(t *testing.T) {
	r := newJoinRig(t)
	srvURL, srvTok := testServer(t)
	lead, _ := api.New(srvURL, srvTok)

	// 1. Directory at node-token path fails preflight BEFORE consuming ticket.
	tr1, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	mDir := newMachine(t, r.stubs)
	mDir.file(mDir.conf(), "[client]\nserver = \""+unusedURL(t)+"\"\n")
	if err := os.MkdirAll(mDir.nodeToken(), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, out := mDir.sh("node", "join", srvURL, "--ticket", tr1.Ticket, "--no-service"); code != exitError || !strings.Contains(out, "is a directory") {
		t.Fatalf("directory at node-token: exit %d:\n%s", code, out)
	}
	// Ticket was NOT consumed!
	if _, err := api.New(srvURL, tr1.Ticket); err == nil {
		tcl, _ := api.New(srvURL, tr1.Ticket)
		if _, err := tcl.Join(t.Context(), api.JoinRequest{NodeID: "unconsumed-ok"}); err != nil {
			t.Fatalf("preflight failure consumed ticket: %v", err)
		}
	}

	// 2. Staged binary on real temp filesystem, in the SSH-push form
	//    (swarm.new.<hex>):
	//    - Pre-commit failure (bad TOML) leaves existing `swarm` untouched!
	//    - Post-commit timeout (`awaitNode` timeout) commits the stage -> `swarm`
	//      and installs `swarm-node.service` pointing at `swarm` (not the stage)!
	binDir := t.TempDir()
	realBin := filepath.Join(binDir, "swarm")
	stagedBin := realBin + ".new.0a1b2c3d4e5f6789"
	if err := os.WriteFile(realBin, []byte("old-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedBin, []byte("new-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	installBinary = func() (string, error) { return stagedBin, nil }

	mBad := newMachine(t, r.stubs)
	mBad.file(mBad.conf(), "client.server = \""+unusedURL(t)+"\"\n")
	if code, _ := mBad.sh("node", "join", srvURL, srvTok, "--no-service"); code != exitError {
		t.Fatalf("expected pre-commit failure, got exit %d", code)
	}
	if got, _ := os.ReadFile(realBin); string(got) != "old-bin" {
		t.Fatalf("pre-commit failure modified existing binary: %q", got)
	}

	// Now valid config + immediate registration timeout: binary MUST be committed and service pointed at realBin!
	mGood := newMachine(t, r.stubs)
	mGood.file(mGood.conf(), "[node]\nname = \"staged\"\n[client]\nserver = \""+unusedURL(t)+"\"\n")
	joinWait = time.Millisecond
	if code, out := mGood.sh("node", "join", srvURL, srvTok); code != exitError || !strings.Contains(out, "has not reported") {
		t.Fatalf("staged timeout join: exit %d:\n%s", code, out)
	}
	if got, _ := os.ReadFile(realBin); string(got) != "new-bin" {
		t.Fatalf("post-commit timeout failed to install staged binary: %q", got)
	}
	if exists(stagedBin) {
		t.Fatal("staged binary still exists after commit")
	}
	unit := install.UnitFile(mGood.env, mGood.home, install.NodeUnitName())
	if !strings.Contains(mGood.read(unit), "ExecStart="+realBin+" node\n") {
		t.Fatalf("service unit should reference committed binary %s, got:\n%s", realBin, mGood.read(unit))
	}

	// 3. editMachineFile preserves restrictive mode and symlink targets.
	mSym := newMachine(t, r.stubs)
	targetConf := filepath.Join(t.TempDir(), "real-swarm.toml")
	if err := os.WriteFile(targetConf, []byte("[node]\nname = \"sym\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(mSym.conf()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetConf, mSym.conf()); err != nil {
		t.Fatal(err)
	}
	if err := editMachineFile(mSym.env, func(b []byte) []byte { return config.SetString(b, "client", "server", srvURL) }); err != nil {
		t.Fatalf("editMachineFile symlink: %v", err)
	}
	if li, err := os.Lstat(mSym.conf()); err != nil || li.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("editMachineFile replaced symlink: %v %v", li, err)
	}
	if ti, err := os.Stat(targetConf); err != nil || ti.Mode().Perm() != 0o600 {
		t.Fatalf("editMachineFile changed target mode: %v %v", ti, err)
	}

	// 4. `node leave` against a server returning 500 Internal OR a non-authoritative
	//    proxy 404 MUST abort without removing local config/token unless --force is passed,
	//    AND restore the drain flag that prepareLeave set!
	leaveStatus := http.StatusInternalServerError
	leaveSwarmHdr := true
	var errnodeDrained atomic.Bool
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case api.RouteNodes.Path:
			w.Header().Set("Content-Type", "application/json")
			st := api.NodeReady
			if errnodeDrained.Load() {
				st = api.NodeDraining
			}
			json.NewEncoder(w).Encode([]api.NodeView{{ID: "errnode", State: st}})
		case api.RouteNodeDrain.Expand("errnode"):
			var dr api.DrainRequest
			_ = json.NewDecoder(req.Body).Decode(&dr)
			errnodeDrained.Store(dr.Drain)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("{}"))
		case api.RouteNodeLeave.Expand("errnode"):
			if leaveSwarmHdr {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(api.HeaderError, "1")
				w.WriteHeader(leaveStatus)
				json.NewEncoder(w).Encode(api.Error{Code: api.CodeInternal, Message: "disk full"})
			} else {
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(leaveStatus)
				w.Write([]byte("proxy 404"))
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("{}"))
		}
	}))
	defer failSrv.Close()
	mLeave := newMachine(t, r.stubs)
	mLeave.file(mLeave.conf(), "[node]\nname = \"errnode\"\n[client]\nserver = \""+failSrv.URL+"\"\n")
	mLeave.file(mLeave.nodeToken(), "swn_still_active\n")
	if code, out := mLeave.sh("node", "leave"); code != exitError || !strings.Contains(out, "failed to revoke") {
		t.Fatalf("leave on server 500: exit %d:\n%s", code, out)
	}
	if errnodeDrained.Load() {
		t.Fatal("failed leave did not restore errnode drain flag to false")
	}
	if !exists(mLeave.nodeToken()) || !strings.Contains(mLeave.read(mLeave.conf()), failSrv.URL) {
		t.Fatal("failed server leave deleted local config/token without --force")
	}
	// Non-authoritative proxy 404 MUST ALSO refuse and undrain (not treat proxy 404 as revoked!).
	leaveStatus, leaveSwarmHdr = http.StatusNotFound, false
	if code, out := mLeave.sh("node", "leave"); code != exitError || !strings.Contains(out, "failed to revoke") {
		t.Fatalf("leave on proxy 404: exit %d:\n%s", code, out)
	}
	if errnodeDrained.Load() {
		t.Fatal("proxy 404 leave did not restore errnode drain flag to false")
	}
	if !exists(mLeave.nodeToken()) {
		t.Fatal("proxy 404 leave deleted local token without --force")
	}
	if code, out := mLeave.sh("node", "leave", "--force"); code != exitOK || exists(mLeave.nodeToken()) {
		t.Fatalf("forced leave: exit %d:\n%s", code, out)
	}

	// 5. Re-enrolling while another node process holds agent.lock is refused
	//    BEFORE redeeming the ticket.
	trLock, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	mLock := newMachine(t, r.stubs)
	mLock.file(mLock.conf(), "[node]\nname = \"locked\"\n[client]\nserver = \""+unusedURL(t)+"\"\n")
	unlock, err := lockNodeDir(config.StateDir(mLock.env))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if code, out := mLock.sh("node", "join", srvURL, "--ticket", trLock.Ticket, "--no-service"); code != exitError || !strings.Contains(out, "another node agent") {
		t.Fatalf("join while agent.lock held: exit %d:\n%s", code, out)
	}
	// Ticket was NOT consumed!
	tclLock, _ := api.New(srvURL, trLock.Ticket)
	if _, err := tclLock.Join(t.Context(), api.JoinRequest{NodeID: "after-lock-refusal"}); err != nil {
		t.Fatalf("lock refusal consumed ticket: %v", err)
	}

	// 6. Installed local swarm.service MUST be refused unconditionally — even
	//    when re-enrolling from a remote server to another server!
	mLocalSvc := newMachine(t, r.stubs)
	mLocalSvc.file(mLocalSvc.conf(), "[node]\nname = \"svcnode\"\n[client]\nserver = \"http://198.51.100.10:8743\"\n")
	mLocalSvc.file(install.UnitFile(mLocalSvc.env, mLocalSvc.home, config.AppName+".service"), "[Service]\n")
	if code, out := mLocalSvc.sh("node", "join", srvURL, srvTok, "--no-service"); code != exitError || !strings.Contains(out, "uninstall --service") {
		t.Fatalf("remote-to-remote join with local swarm.service: exit %d:\n%s", code, out)
	}

	// 7. When re-enrollment fails after draining and stopping the previous node
	//    unit, recovery errors from undrain or systemctl start MUST be reported
	//    explicitly instead of discarded.
	mRec := newMachine(t, r.stubs)
	mRec.file(mRec.conf(), "[node]\nname = \"recnode\"\n[client]\nserver = \""+unusedURL(t)+"\"\n")
	mRec.file(install.UnitFile(mRec.env, mRec.home, install.NodeUnitName()), "[Service]\n")
	previousServerProbe = func(context.Context, *config.Config, func(string) string, model.NodeID, bool) (func() error, error) {
		return func() error { return errors.New("undrain boom") }, nil
	}
	origInstallRun := installRun
	installRun = func(_ context.Context, c install.Cmd) ([]byte, error) {
		if slices.Contains(c.Args, "start") {
			return []byte("unit start failed"), errors.New("exit 1")
		}
		return nil, nil
	}
	defer func() { installRun = origInstallRun }()
	code, out := mRec.sh("node", "join", srvURL, "--ticket", "swj_invalid_ticket", "--no-service")
	if code != exitError || !strings.Contains(out, "also failed to restore previous worker") ||
		!strings.Contains(out, "undrain boom") || !strings.Contains(out, "unit start failed") {
		t.Fatalf("recovery error reporting: exit %d:\n%s", code, out)
	}
}
