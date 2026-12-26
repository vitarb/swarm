package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/server"
)

// TestEveryRouteServed walks api.Routes: each answers a token-less request
// from another machine with the handler's own unauthorized error (the mux
// would answer an unregistered pattern with 404 or 405), and health answers
// at all.
func TestEveryRouteServed(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	e.srv.local = remote
	for _, rt := range api.Routes {
		args := make([]string, strings.Count(rt.Path, "{"))
		for i := range args {
			args[i] = "x"
		}
		req, err := http.NewRequest(rt.Method, e.hs.URL+rt.Expand(args...), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rt == api.RouteHealth {
			if resp.StatusCode != http.StatusOK {
				t.Errorf("%s: %s", rt.Pattern(), resp.Status)
			}
			continue
		}
		var ae api.Error
		if resp.StatusCode != http.StatusUnauthorized ||
			(rt.Method != http.MethodHead && (json.Unmarshal(body, &ae) != nil || ae.Code != api.CodeUnauthorized)) {
			t.Errorf("%s is not served: %s %s", rt.Pattern(), resp.Status, body)
		}
	}
}

func remote(*http.Request) bool { return false }

// request sends a raw GET with optional headers and does not follow
// redirects.
func request(t *testing.T, e *env, path string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", e.hs.URL+path, nil)
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func TestLocalCallsNeedNoToken(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	if _, err := e.client("").Runs(e.ctx, ""); err != nil {
		t.Fatalf("local call without a token: %v", err)
	}
	if resp := request(t, e, "/", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("local dashboard: %s", resp.Status)
	}
	e.srv.token = "" // no token configured: local calls still work
	if _, err := e.client("").Runs(e.ctx, ""); err != nil {
		t.Fatalf("local call with no server token: %v", err)
	}
}

func TestRemoteCallsNeedToken(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	e.srv.local = remote
	for _, token := range []string{"", "wrong"} {
		_, err := e.client(token).Runs(e.ctx, "")
		mustCode(t, err, api.CodeUnauthorized)
		if !strings.Contains(err.Error(), "token file") {
			t.Errorf("unhelpful refusal: %v", err)
		}
		if h, err := e.client(token).Health(e.ctx); err != nil || !h.OK || h.Protocol != api.ProtocolVersion {
			t.Fatalf("health with token %q: %+v %v", token, h, err)
		}
	}
	if _, err := e.lead.Runs(e.ctx, ""); err != nil {
		t.Fatalf("remote call with the token: %v", err)
	}

	if resp := request(t, e, "/?ticket=wrong", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong ticket link: %s", resp.Status)
	}
	if resp := request(t, e, "/", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("remote dashboard without cookie: %s", resp.Status)
	}
	// Browser Accept: text/html on unauthenticated GET / gets an HTML guidance page.
	if resp := request(t, e, "/", map[string]string{"Accept": "text/html"}); resp.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(resp.Header.Get("Content-Type"), "text/html") ||
		resp.Header.Get("Cache-Control") != "no-store" ||
		resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("HTML 401: %s %v", resp.Status, resp.Header)
	}
	ut, err := e.lead.CreateUITicket(e.ctx)
	if err != nil {
		t.Fatalf("CreateUITicket: %v", err)
	}
	resp := request(t, e, "/?ticket="+ut.Ticket, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" || len(resp.Cookies()) != 1 ||
		resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("ticket link: %s %v", resp.Status, resp.Header)
	}
	if resp.Cookies()[0].Name != cookieUI || resp.Cookies()[0].Value == testToken {
		t.Fatalf("UI cookie must be scoped session, not master token: %+v", resp.Cookies()[0])
	}
	// Single-use ticket cannot be replayed.
	if replay := request(t, e, "/?ticket="+ut.Ticket, nil); replay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed UI ticket: %s, want 401", replay.Status)
	}
	cookie := map[string]string{"Cookie": resp.Cookies()[0].String()}
	if resp := request(t, e, "/", cookie); resp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard with cookie: %s", resp.Status)
	}
	if resp := request(t, e, "/v1/nodes", cookie); resp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard nodes with cookie: %s", resp.Status)
	}
	// UI session cookie is strictly confined to dashboard routes — admin API is forbidden.
	if resp := request(t, e, "/v1/runs", cookie); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin /v1/runs with UI cookie: %s, want 403", resp.Status)
	}

	// Cross-port/same-site CSRF with a valid UI cookie must be blocked on both GET and POST.
	host := strings.TrimPrefix(e.hs.URL, "http://")
	if resp := request(t, e, "/v1/nodes", map[string]string{"Cookie": cookie["Cookie"], "Origin": "http://127.0.0.1:3000"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-port Origin GET with UI cookie: %s, want 403", resp.Status)
	}
	run := e.createRun()
	postWith := func(path string, hdr map[string]string, body string) *http.Response {
		req, _ := http.NewRequest("POST", e.hs.URL+path, strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		return r
	}
	// Missing Origin/Sec-Fetch-Site on cookie mutation is refused.
	if r := postWith(api.RouteRunTitle.Expand(string(run)), cookie, ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("cookie POST without Origin: %s, want 403", r.Status)
	}
	// Cross-port same-site Sec-Fetch-Site is refused even on allowed UI route.
	if r := postWith(api.RouteRunTitle.Expand(string(run)), map[string]string{
		"Cookie": cookie["Cookie"], "Origin": "http://127.0.0.1:3000", "Sec-Fetch-Site": "same-site",
	}, ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-port cookie POST: %s, want 403", r.Status)
	}
	// Same-origin UI cookie POST to /title is allowed (empty body).
	if r := postWith(api.RouteRunTitle.Expand(string(run)), map[string]string{
		"Cookie": cookie["Cookie"], "Origin": "http://" + host, "Sec-Fetch-Site": "same-origin",
	}, ""); r.StatusCode != http.StatusOK && r.StatusCode != http.StatusNoContent && r.StatusCode != http.StatusConflict {
		t.Fatalf("same-origin UI POST /title: %s", r.Status)
	}
	// UI cookie cannot call admin mutation POST /v1/runs even same-origin.
	if r := postWith(api.RouteRunCreate.Expand(), map[string]string{
		"Cookie": cookie["Cookie"], "Origin": "http://" + host, "Sec-Fetch-Site": "same-origin", "Content-Type": "application/json",
	}, "{}"); r.StatusCode != http.StatusForbidden {
		t.Fatalf("UI cookie POST /v1/runs: %s, want 403", r.Status)
	}
	// Non-JSON text/plain body is rejected by decode() even with operator token.
	if r := postWith(api.RouteRunCreate.Expand(), map[string]string{
		"Authorization": "Bearer " + testToken, "Content-Type": "text/plain",
	}, "{}"); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("text/plain POST /v1/runs: %s, want 400", r.Status)
	}
	// RouteInsightsAck is registered and callable by operator, forbidden for UI cookie.
	if _, err := e.lead.AckAlerts(e.ctx, api.AckAlertsRequest{All: true}); err != nil {
		t.Fatalf("operator AckAlerts: %v", err)
	}
	if r := postWith(api.RouteInsightsAck.Expand(), map[string]string{
		"Cookie": cookie["Cookie"], "Origin": "http://" + host, "Sec-Fetch-Site": "same-origin", "Content-Type": "application/json",
	}, `{"ids":["test-alert"]}`); r.StatusCode != http.StatusForbidden {
		t.Fatalf("UI cookie POST /v1/insights/ack: %s, want 403", r.Status)
	}
	// Reverse-proxy HTTPS with X-Forwarded-Host + matching Origin works with UI cookie.
	if resp := request(t, e, "/v1/nodes", map[string]string{
		"Cookie":            cookie["Cookie"],
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Host":  "swarm.example.com",
		"Origin":            "https://swarm.example.com",
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("proxied UI cookie GET /v1/nodes: %s, want 200", resp.Status)
	}

	e.srv.token = "" // no token configured: nothing from elsewhere gets in
	_, err = e.client("").Runs(e.ctx, "")
	mustCode(t, err, api.CodeUnauthorized)
}

// TestCrossSite: a token-less local call is refused when a page from another
// site could have made it, and let in with the token.
func TestCrossSite(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	host := strings.TrimPrefix(e.hs.URL, "http://")
	_, port, _ := strings.Cut(host, ":")
	bearer := "Bearer " + testToken
	for _, tc := range []struct {
		name string
		hdr  map[string]string
		ok   bool
	}{
		{"same origin", map[string]string{"Origin": "http://" + host}, true},
		{"localhost", map[string]string{"Host": "localhost:" + port}, true},
		{"loopback v6", map[string]string{"Host": "[::1]:" + port}, true},
		{"other origin", map[string]string{"Origin": "http://evil.example"}, false},
		{"null origin", map[string]string{"Origin": "null"}, false},
		{"rebound name", map[string]string{"Host": "evil.example:" + port}, false},
		{"rebound name, same origin", map[string]string{"Host": "evil.example:" + port, "Origin": "http://evil.example:" + port}, false},
	} {
		resp := request(t, e, "/v1/runs", tc.hdr)
		if ok := resp.StatusCode == http.StatusOK; ok != tc.ok {
			t.Errorf("%s without token: %s", tc.name, resp.Status)
		}
		if !tc.ok && resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %s, want forbidden", tc.name, resp.Status)
		}
		withToken := map[string]string{"Authorization": bearer}
		for k, v := range tc.hdr {
			withToken[k] = v
		}
		if resp := request(t, e, "/v1/runs", withToken); resp.StatusCode != http.StatusOK {
			t.Errorf("%s with token: %s", tc.name, resp.Status)
		}
	}
}

// TestAttemptScope checks the table "Calls scoped to an attempt".
func TestAttemptScope(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	ctx := e.ctx
	run := e.createRun()
	t1 := task("t1")
	two := 2
	t1.MaxChildren = &two
	e.declare(run, t1, task("t2"))
	n := e.node("n1", nodeInfo(1, 4, nil))
	as := n.assignment()
	if as.Task.ID != "t1" {
		t.Fatalf("first assignment is %s", as.Task.ID)
	}
	if _, err := e.lead.PutLog(ctx, as.Attempt, api.LogStream, 0, strings.NewReader("log\n")); err != nil {
		t.Fatal(err)
	}
	ac := e.lead.WithAttempt(as.Attempt)

	refused := map[string]error{}
	refused["display summary"] = ac.RequestSummary(ctx, run)
	refused["display title"] = ac.RequestTitle(ctx, run)
	_, refused["create run"] = ac.CreateRun(ctx, api.CreateRunRequest{Spec: testSpec(), Base: e.base})
	_, refused["applied"] = ac.Applied(ctx, run, api.AppliedRequest{Tasks: []model.TaskID{"t1"}, Patch: digest("p")})
	_, refused["register"] = ac.Register(ctx, "n2", nodeInfo(1, 1, nil))
	_, refused["poll"] = ac.Poll(ctx, n.id, api.PollRequest{Epoch: 1})
	_, refused["nodes"] = ac.Nodes(ctx)
	refused["drain"] = ac.Drain(ctx, n.id, api.DrainRequest{Drain: true})
	_, refused["records"] = ac.Records(ctx, as.Attempt, api.RecordsRequest{Node: n.id, Epoch: 1})
	_, refused["log upload"] = ac.PutLog(ctx, as.Attempt, api.LogStream, 4, strings.NewReader("more"))
	refused["bundle upload"] = ac.PutBundle(ctx, bundleOf(t, e.objects, e.base.Commit))
	_, refused["cancel other"] = ac.CancelTask(ctx, run, "t2", api.CancelRequest{})
	_, refused["retry other"] = ac.RetryTask(ctx, run, "t2", api.RetryRequest{})
	_, refused["update other"] = ac.UpdateTask(ctx, run, "t2", api.UpdateTaskRequest{})
	_, refused["accept other"] = ac.AcceptTask(ctx, run, "t2", api.AcceptTaskRequest{Attempt: "x"})
	_, refused["close run"] = ac.CloseRun(ctx, run, api.CloseRunRequest{})
	_, refused["stats"] = ac.Stats(ctx, "", time.Time{})
	_, refused["create join ticket"] = ac.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	refused["revoke node"] = ac.RevokeNode(ctx, n.id)
	for what, err := range refused {
		if errCode(err) != api.CodeForbidden {
			t.Errorf("%s: %v, want forbidden", what, err)
		}
	}
	for _, dashPath := range []string{"/", "/ui/runs"} {
		resp := request(t, e, dashPath, map[string]string{
			"Authorization":   "Bearer " + testToken,
			api.HeaderAttempt: string(as.Attempt),
		})
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("attempt-scoped GET %s = %s, want 403", dashPath, resp.Status)
		}
	}

	// Allowed: reads, declaring children, messages, artifact upload.
	if _, err := ac.Run(ctx, run, 0, 0); err != nil {
		t.Errorf("read run: %v", err)
	}
	if _, err := ac.Events(ctx, run, 0, 0); err != nil {
		t.Errorf("read events: %v", err)
	}
	if _, _, err := ac.GetLog(ctx, as.Attempt, api.LogStream, 0, 0, io.Discard); err != nil {
		t.Errorf("read log: %v", err)
	}
	if got := readArtifact(t, ac, as.Task.Prompt); got != "do t1" {
		t.Errorf("read prompt: %q", got)
	}
	sandbox, err := repo.Open(ctx, filepath.Join(t.TempDir(), "sandbox.git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sandbox.Fetch(ctx, ac, e.base.Commit); err != nil {
		t.Errorf("fetch git objects: %v", err)
	}
	d, err := ac.Upload(ctx, strings.NewReader("attachment"))
	if err != nil {
		t.Errorf("upload artifact: %v", err)
	}
	if _, err := ac.PostMessage(ctx, run, api.MessageRequest{To: "lead", Kind: model.MsgQuestion, Body: "?",
		Artifacts: []model.File{{Path: "a.txt", Digest: d, Size: 10}}}); err != nil {
		t.Errorf("post: %v", err)
	}
	if _, err := ac.Declare(ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{task("child")}}); err != nil {
		t.Fatalf("declare: %v", err)
	}
	if parent := e.view(run).Run.Task("child").Spec.Parent; parent != "t1" {
		t.Errorf("child's parent is %q", parent)
	}
	if _, err := ac.CancelTask(ctx, run, "child", api.CancelRequest{}); err != nil {
		t.Errorf("cancel own child: %v", err)
	}

	// Cancellation revokes write authority before the node polls for a stop.
	if _, err := e.lead.CancelTask(ctx, run, "t1", api.CancelRequest{}); err != nil {
		t.Fatal(err)
	}
	_, err = ac.PostMessage(ctx, run, api.MessageRequest{To: "lead", Kind: model.MsgNote, Body: "late"})
	mustCode(t, err, api.CodeConflict)

	// An unknown attempt is no one.
	_, err = e.lead.WithAttempt("r-nope-1").Run(ctx, run, 0, 0)
	mustCode(t, err, api.CodeForbidden)
}

func TestDashboardHook(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	if resp := request(t, e, "/ui/runs", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("/ui/ without a dashboard = %d, want 404", resp.StatusCode)
	}
	e.srv.SetUI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header().Set("X-UI", r.URL.Path) }))
	for _, path := range []string{"/", "/ui/runs"} {
		if resp := request(t, e, path, nil); resp.StatusCode != http.StatusOK || resp.Header.Get("X-UI") != path {
			t.Errorf("GET %s = %d, served by %q", path, resp.StatusCode, resp.Header.Get("X-UI"))
		}
	}
}

// TestShutdownOnlyFromThisMachine: a local call stops the server, even
// without a token; another machine cannot, even with it; nor can an agent.
func TestShutdownOnlyFromThisMachine(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	mustCode(t, e.client("").Shutdown(e.ctx), api.CodeConflict) // no Shutdown hook: refused, not ignored
	var stops atomic.Int32
	e.srv.shutdown = func() { stops.Add(1) }

	e.srv.local = remote
	mustCode(t, e.lead.Shutdown(e.ctx), api.CodeForbidden)
	mustCode(t, e.client("").Shutdown(e.ctx), api.CodeUnauthorized)
	e.srv.local = fromLoopback
	mustCode(t, e.lead.WithAttempt("r-nope-1").Shutdown(e.ctx), api.CodeForbidden)
	if n := stops.Load(); n != 0 {
		t.Fatalf("stopped %d times by calls that may not", n)
	}

	if err := e.client("").Shutdown(e.ctx); err != nil {
		t.Fatalf("local shutdown: %v", err)
	}
	if n := stops.Load(); n != 1 {
		t.Fatalf("a local shutdown stopped %d times", n)
	}
	if h, err := e.client("").Health(e.ctx); err != nil || h.PID != os.Getpid() {
		t.Errorf("health names process %+v %v, want %d", h, err, os.Getpid())
	}
}

// TestBinary: another machine with the token downloads the server's own
// executable; without the token it cannot, and neither can an agent.
func TestBinary(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	e.srv.binary = filepath.Join(t.TempDir(), "swarm")
	if err := os.WriteFile(e.srv.binary, []byte("\x7fELF build"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.srv.local = remote
	get := func(hdr map[string]string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", e.hs.URL+api.RouteBinary.Path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(body)
	}
	bearer := "Bearer " + testToken
	if resp, body := get(map[string]string{"Authorization": bearer}); resp.StatusCode != http.StatusOK || body != "\x7fELF build" {
		t.Fatalf("with the token: %s %q", resp.Status, body)
	}
	if resp, _ := get(nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("without the token: %s", resp.Status)
	}
	if resp, _ := get(map[string]string{"Authorization": bearer, api.HeaderAttempt: "r-x-1"}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("as an attempt: %s", resp.Status)
	}
}

// TestServeSeveralListeners: Serve answers on every listener it is given
// and stops them all when its context ends.
func TestServeSeveralListeners(t *testing.T) {
	objects, err := repo.Open(t.Context(), filepath.Join(t.TempDir(), "objects.git"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Open(t.Context(), Options{Dir: t.TempDir(), Objects: objects, Token: testToken})
	if err != nil {
		t.Fatal(err)
	}
	var ls []net.Listener
	for range 2 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ls = append(ls, l)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ls...) }()
	for _, l := range ls {
		c, _ := api.New("http://"+l.Addr().String(), "")
		if h, err := c.Health(t.Context()); err != nil || !h.OK {
			t.Errorf("health on %s: %+v %v", l.Addr(), h, err)
		}
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("serve: %v", err)
	}
	for _, l := range ls {
		if c, err := net.Dial("tcp", l.Addr().String()); err == nil {
			c.Close()
			t.Errorf("%s still accepts connections", l.Addr())
		}
	}
}

// TestLeave: a node that leaves is no longer listed; an agent cannot make a
// node leave; leaving twice says the node is unknown.
func TestLeave(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	e.node("n1", nodeInfo(1, 4, nil))
	e.node("n2", nodeInfo(1, 4, nil))
	mustCode(t, e.lead.WithAttempt("r-x-1").Leave(e.ctx, "n1"), api.CodeForbidden)
	if err := e.lead.Leave(e.ctx, "n1"); err != nil {
		t.Fatal(err)
	}
	nodes, err := e.lead.Nodes(e.ctx)
	if err != nil || len(nodes) != 1 || nodes[0].ID != "n2" {
		t.Fatalf("nodes after n1 left: %+v %v", nodes, err)
	}
	mustCode(t, e.lead.Leave(e.ctx, "n1"), api.CodeNotFound)
}
