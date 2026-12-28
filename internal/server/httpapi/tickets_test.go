package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/server"
	"github.com/vitarb/swarm/internal/store"
)

func TestJoinTicketsAndScopedNodeTokens(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	e.srv.local = remote
	ctx := e.ctx

	// Mint a 2-use ticket as admin.
	tr, err := e.lead.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 120, MaxUses: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tr.Ticket, ticketPrefix) || tr.MaxUses != 2 {
		t.Fatalf("unexpected ticket: %+v", tr)
	}

	// Ticket may download /v1/binary without consuming a use, but cannot access other routes.
	ticketCl := e.client(tr.Ticket)
	body, sha, err := ticketCl.GetBinary(ctx)
	if err != nil {
		t.Fatalf("binary download with join ticket: %v", err)
	}
	io.Copy(io.Discard, body)
	body.Close()
	if sha == "" {
		t.Fatal("missing Swarm-Binary-SHA256 header")
	}
	if _, err := ticketCl.Nodes(ctx); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("ticket on /v1/nodes = %v, want unauthorized", err)
	}

	// Invalid node name must fail BEFORE consuming a ticket use.
	if _, err := ticketCl.Join(ctx, api.JoinRequest{NodeID: "BAD NAME!"}); errCode(err) != api.CodeInvalid {
		t.Fatalf("invalid node id join = %v, want invalid", err)
	}

	// Redeem both uses for n1 and n2; a 3rd redemption must fail.
	j1, err := ticketCl.Join(ctx, api.JoinRequest{NodeID: "n1"})
	if err != nil || !strings.HasPrefix(j1.Token, nodeTokenPrefix) || j1.NodeID != "n1" {
		t.Fatalf("join n1 = %+v, %v", j1, err)
	}
	j2, err := ticketCl.Join(ctx, api.JoinRequest{NodeID: "n2"})
	if err != nil || !strings.HasPrefix(j2.Token, nodeTokenPrefix) || j2.Token == j1.Token {
		t.Fatalf("join n2 = %+v, %v", j2, err)
	}
	if _, err := ticketCl.Join(ctx, api.JoinRequest{NodeID: "n3"}); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("3rd use of 2-use ticket = %v, want unauthorized", err)
	}

	// Register both nodes with their own scoped tokens.
	c1 := e.client(j1.Token)
	c2 := e.client(j2.Token)
	reg1, err := c1.Register(ctx, "n1", nodeInfo(1, 2, nil))
	if err != nil {
		t.Fatalf("n1 register with scoped token: %v", err)
	}
	if reg1.ServerBinary == nil || reg1.ServerBinary.SHA256 == "" {
		t.Fatalf("register response missing ServerBinary: %+v", reg1)
	}
	if _, err := c2.Register(ctx, "n2", nodeInfo(1, 2, nil)); err != nil {
		t.Fatalf("n2 register with scoped token: %v", err)
	}

	// n1's GET /v1/nodes sees ONLY n1 (not n2).
	ns, err := c1.Nodes(ctx)
	if err != nil || len(ns) != 1 || ns[0].ID != "n1" {
		t.Fatalf("scoped c1.Nodes = %+v, %v (want only n1)", ns, err)
	}

	// Cross-node impersonation and admin/Lead actions must be refused (403).
	if _, err := c1.Register(ctx, "n2", nodeInfo(2, 2, nil)); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 registering as n2 = %v, want forbidden", err)
	}
	if _, err := c1.Poll(ctx, "n2", api.PollRequest{Epoch: 1}); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 polling n2 = %v, want forbidden", err)
	}
	if err := c1.Drain(ctx, "n2", api.DrainRequest{Drain: true}); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 draining n2 = %v, want forbidden", err)
	}
	if err := c1.Leave(ctx, "n2"); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 leaving n2 = %v, want forbidden", err)
	}
	if _, err := c1.CreateRun(ctx, api.CreateRunRequest{Spec: testSpec(), Base: e.base}); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 CreateRun = %v, want forbidden", err)
	}
	if _, err := c1.Runs(ctx, ""); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 Runs = %v, want forbidden", err)
	}
	if _, err := c1.CreateJoinTicket(ctx, api.JoinTicketRequest{}); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 CreateJoinTicket = %v, want forbidden", err)
	}
	if err := c1.RevokeNode(ctx, "n2"); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 RevokeNode = %v, want forbidden", err)
	}
	if resp := request(t, e, "/", map[string]string{"Authorization": "Bearer " + j1.Token}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("n1 dashboard / = %s, want 403", resp.Status)
	}
	if resp := request(t, e, "/ui/runs", map[string]string{"Authorization": "Bearer " + j1.Token}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("n1 /ui/runs = %s, want 403", resp.Status)
	}

	// Place one task on n1 and one on n2, then verify attempt scoping & isolation.
	run := e.createRun()
	t1 := task("t1")
	t1.Placement.Node = "n1"
	t2 := task("t2")
	t2.Placement.Node = "n2"
	e.declare(run, t1, t2)

	p1, err := c1.Poll(ctx, "n1", api.PollRequest{Epoch: 1})
	if err != nil || len(p1.Assignments) != 1 {
		t.Fatalf("n1 poll = %+v, %v", p1, err)
	}
	p2, err := c2.Poll(ctx, "n2", api.PollRequest{Epoch: 1})
	if err != nil || len(p2.Assignments) != 1 {
		t.Fatalf("n2 poll = %+v, %v", p2, err)
	}
	a1, a2 := p1.Assignments[0].Attempt, p2.Assignments[0].Attempt

	// n1 can upload logs and forward Swarm-Attempt calls for a1, NEVER for a2 or bare.
	if _, err := c1.PutLog(ctx, a1, api.LogStream, 0, strings.NewReader("ok\n")); err != nil {
		t.Fatalf("n1 PutLog own attempt: %v", err)
	}
	if _, err := c1.PutLog(ctx, a2, api.LogStream, 0, strings.NewReader("bad\n")); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 PutLog n2 attempt = %v, want forbidden", err)
	}
	if _, err := c1.Records(ctx, a2, api.RecordsRequest{Node: "n2", Epoch: 1}); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 Records n2 attempt = %v, want forbidden", err)
	}
	if _, err := c1.Run(ctx, run, 0, 0); errCode(err) != api.CodeForbidden {
		t.Fatalf("bare n1 Run read = %v, want forbidden", err)
	}
	if _, err := c1.WithAttempt(a1).Run(ctx, run, 0, 0); err != nil {
		t.Fatalf("n1 forwarded Run for own active attempt a1: %v", err)
	}
	if _, err := c1.WithAttempt(a2).Run(ctx, run, 0, 0); errCode(err) != api.CodeForbidden {
		t.Fatalf("n1 forwarded Run for n2's attempt a2 = %v, want forbidden", err)
	}

	// Revoking n1 invalidates ONLY n1's token; n2 keeps working.
	if err := e.lead.RevokeNode(ctx, "n1"); err != nil {
		t.Fatalf("RevokeNode n1: %v", err)
	}
	if _, err := c1.Nodes(ctx); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("revoked n1 token still accepted: %v", err)
	}
	if _, err := c2.Nodes(ctx); err != nil {
		t.Fatalf("n2 affected by n1 revoke: %v", err)
	}

	// n2 leaving revokes its own token automatically.
	if err := c2.Drain(ctx, "n2", api.DrainRequest{Drain: true}); err != nil {
		t.Fatalf("n2 self-drain: %v", err)
	}
	if err := c2.Leave(ctx, "n2"); err != nil {
		t.Fatalf("n2 self-leave: %v", err)
	}
	if _, err := c2.Nodes(ctx); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("n2 token survived leave: %v", err)
	}
}

func TestReverseProxyAndLoopbackTokenHardening(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	ctx := e.ctx
	// e.srv.local is real loopback here (127.0.0.1).

	// 1. Proxied loopback requests without credentials MUST NOT bypass auth
	// (including arbitrary X-Forwarded-* headers).
	for _, hdr := range []map[string]string{
		{"X-Forwarded-For": "203.0.113.9"},
		{"X-Forwarded-Proto": "https"},
		{"X-Forwarded-Host": "swarm.example.com"},
		{"X-Forwarded-Prefix": "/swarm"},
		{"Forwarded": "for=203.0.113.9;proto=https"},
	} {
		if resp := request(t, e, "/v1/runs", hdr); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("proxied loopback %v allowed: %s, want 401", hdr, resp.Status)
		}
		if resp := request(t, e, "/", hdr); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("proxied loopback / %v allowed: %s, want 401", hdr, resp.Status)
		}
	}

	// 2. Presented invalid token on loopback MUST return 401 (no loopback fallback).
	if _, err := e.client("wrong-token").Runs(ctx, ""); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("wrong token over loopback = %v, want 401", err)
	}

	// 3. Scoped node token arriving over loopback (e.g. ssh -R tunnel) stays node-scoped!
	tr, err := e.lead.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	jr, err := e.client(tr.Ticket).Join(ctx, api.JoinRequest{NodeID: "tunneled"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client(jr.Token).CreateRun(ctx, api.CreateRunRequest{Spec: testSpec(), Base: e.base}); errCode(err) != api.CodeForbidden {
		t.Fatalf("scoped node token over loopback escalated to CreateRun: %v", err)
	}

	// 4. Dashboard /?ticket=... behind HTTPS proxy marks cookie Secure (including
	// multi-hop X-Forwarded-Proto and quoted RFC 7239 Forwarded headers).
	for _, hdr := range []map[string]string{
		{"X-Forwarded-Proto": "https"},
		{"X-Forwarded-Proto": `"https", http`},
		{"X-Forwarded-Proto": "https, http"},
		{"Forwarded": `for=203.0.113.9;proto="https"`},
	} {
		ut, err := e.lead.CreateUITicket(ctx)
		if err != nil {
			t.Fatal(err)
		}
		resp := request(t, e, "/?ticket="+ut.Ticket, hdr)
		if resp.StatusCode != http.StatusSeeOther || len(resp.Cookies()) != 1 || !resp.Cookies()[0].Secure {
			t.Fatalf("expected Secure cookie for %v, got %s %+v", hdr, resp.Status, resp.Cookies())
		}
	}

	// 5. RequireAuth enforces bearer/cookie auth even on direct loopback (e.g. ssh -R tunnels).
	e.srv.requireAuth = true
	if resp := request(t, e, "/v1/runs", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("RequireAuth loopback /v1/runs without token = %s, want 401", resp.Status)
	}
	if resp := request(t, e, "/", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("RequireAuth loopback / without token = %s, want 401", resp.Status)
	}
	if _, err := e.lead.Runs(ctx, ""); err != nil {
		t.Fatalf("RequireAuth loopback with operator token: %v", err)
	}
	e.srv.requireAuth = false
}

func TestTicketCollisionReplaceRevokeAndLeaveSemantics(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	e.srv.local = remote
	ctx := e.ctx

	// Legacy shared-token node cannot be revoked via RevokeNode (409 conflict, not misleading 200).
	e.node("legacy", nodeInfo(1, 2, nil))
	if err := e.lead.RevokeNode(ctx, "legacy"); errCode(err) != api.CodeConflict {
		t.Fatalf("RevokeNode(legacy shared-token) = %v, want conflict", err)
	}
	if err := e.lead.RevokeNode(ctx, "never-existed"); errCode(err) != api.CodeNotFound {
		t.Fatalf("RevokeNode(unknown) = %v, want not_found", err)
	}

	// Mint 1-use ticket without Replace: colliding with an existing registered node
	// ("legacy") must return 409 WITHOUT consuming the ticket!
	tr, err := e.lead.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 120, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	tcl := e.client(tr.Ticket)
	if _, err := tcl.Join(ctx, api.JoinRequest{NodeID: "legacy"}); errCode(err) != api.CodeConflict {
		t.Fatalf("join colliding with registered node = %v, want conflict", err)
	}
	// Ticket is still valid after rejected collision; redeem for "w1" (never registers: --no-service).
	j1, err := tcl.Join(ctx, api.JoinRequest{NodeID: "w1"})
	if err != nil {
		t.Fatalf("join w1 after rejected collision: %v", err)
	}
	// Register w1 with a high epoch so we test active-attempt refusal on
	// replace, shared-token hijack refusal, and that explicit Replace clears
	// live registration + epoch + drain flag.
	niHigh := nodeInfo(1, 2, nil)
	niHigh.Epoch = 500
	if _, err := e.client(j1.Token).Register(ctx, "w1", niHigh); err != nil {
		t.Fatalf("register w1: %v", err)
	}
	// Shared-token registration and shared-token Leave cannot hijack or revoke a scoped-token identity.
	if _, err := e.lead.Register(ctx, "w1", niHigh); errCode(err) != api.CodeConflict {
		t.Fatalf("shared-token register over scoped w1 = %v, want conflict", err)
	}
	if err := e.lead.Leave(ctx, "w1"); errCode(err) != api.CodeConflict {
		t.Fatalf("shared-token Leave over scoped w1 = %v, want conflict", err)
	}
	// Replace MUST be refused while w1 holds an active attempt (leaving old token & ticket intact).
	runBusy := e.createRun()
	tw := task("busy")
	tw.Placement.Node = "w1"
	e.declare(runBusy, tw)
	trBusy, err := e.lead.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 120, MaxUses: 1, Replace: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client(trBusy.Ticket).Join(ctx, api.JoinRequest{NodeID: "w1"}); errCode(err) != api.CodeConflict {
		t.Fatalf("replace while w1 holds active attempt = %v, want conflict", err)
	}
	// LeaveIdle MUST ALSO be refused while w1 holds an active attempt, keeping
	// both registration and scoped token intact!
	if err := e.client(j1.Token).LeaveIdle(ctx, "w1"); errCode(err) != api.CodeConflict {
		t.Fatalf("LeaveIdle while w1 holds active attempt = %v, want conflict", err)
	}
	if !e.srv.eng.HasNode("w1") {
		t.Fatal("LeaveIdle removed busy w1 registration")
	}
	// Finish the active attempt on w1 so it holds zero live work, then drain it.
	pBusy, err := e.client(j1.Token).Poll(ctx, "w1", api.PollRequest{Epoch: niHigh.Epoch})
	if err != nil || len(pBusy.Assignments) != 1 {
		t.Fatalf("w1 poll busy = %+v %v", pBusy, err)
	}
	fin := model.AttemptFinished{Outcome: model.OutcomeDone}
	if _, err := e.client(j1.Token).Records(ctx, pBusy.Assignments[0].Attempt, api.RecordsRequest{
		Node: "w1", Epoch: niHigh.Epoch, Records: []api.Record{{Seq: 1, Finished: &fin}},
	}); err != nil {
		t.Fatalf("finish busy attempt on w1: %v", err)
	}
	if err := e.lead.Drain(ctx, "w1", api.DrainRequest{Drain: true}); err != nil {
		t.Fatalf("drain w1: %v", err)
	}
	// A second ticket without Replace must ALSO refuse colliding with w1.
	tr2, err := e.lead.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 120, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client(tr2.Ticket).Join(ctx, api.JoinRequest{NodeID: "w1"}); errCode(err) != api.CodeConflict {
		t.Fatalf("join colliding with enrolled w1 = %v, want conflict", err)
	}
	// Explicit Replace=true ticket replaces w1's credential, invalidates the old
	// token, AND immediately retires the previous engine registration (epoch/drain).
	trRep, err := e.lead.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 120, MaxUses: 1, Replace: true})
	if err != nil {
		t.Fatal(err)
	}
	j1New, err := e.client(trRep.Ticket).Join(ctx, api.JoinRequest{NodeID: "w1"})
	if err != nil {
		t.Fatalf("replace join w1: %v", err)
	}
	if e.srv.eng.HasNode("w1") {
		t.Fatal("replace did not retire previous w1 registration")
	}
	if _, err := e.client(j1.Token).Nodes(ctx); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("replaced old w1 token still valid: %v", err)
	}
	// Stale Leave using the replaced token must return 401 and NOT revoke j1New!
	if err := e.client(j1.Token).Leave(ctx, "w1"); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("stale Leave with replaced token = %v, want unauthorized", err)
	}
	// Replacement can register with a lower epoch (no clock-skew refusal) and is NOT draining.
	niLow := nodeInfo(1, 2, nil)
	niLow.Epoch = 10
	if _, err := e.client(j1New.Token).Register(ctx, "w1", niLow); err != nil {
		t.Fatalf("replacement register with lower epoch: %v", err)
	}
	if ns, err := e.client(j1New.Token).Nodes(ctx); err != nil || len(ns) != 1 || ns[0].State != api.NodeReady {
		t.Fatalf("replacement node state = %+v %v, want ready (not draining)", ns, err)
	}
	// LeaveIdle revokes idle w1 cleanly; test unregistered (--no-service) LeaveIdle too.
	if err := e.client(j1New.Token).LeaveIdle(ctx, "w1"); err != nil {
		t.Fatalf("w1 LeaveIdle: %v", err)
	}
	if _, err := e.client(j1New.Token).Nodes(ctx); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("w1 token survived LeaveIdle: %v", err)
	}
	trNoSvc, err := e.lead.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 120, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	jNoSvc, err := e.client(trNoSvc.Ticket).Join(ctx, api.JoinRequest{NodeID: "nosvc"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.client(jNoSvc.Token).LeaveIdle(ctx, "nosvc"); err != nil {
		t.Fatalf("unregistered nosvc LeaveIdle: %v", err)
	}
	if _, err := e.client(jNoSvc.Token).Nodes(ctx); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("unregistered nosvc token survived Leave: %v", err)
	}

	// Concurrent Register vs RevokeNode must finish cleanly with no ghost node left registered.
	trRace, err := e.lead.CreateJoinTicket(ctx, api.JoinTicketRequest{TTLSeconds: 120, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	jRace, err := e.client(trRace.Ticket).Join(ctx, api.JoinRequest{NodeID: "racer"})
	if err != nil {
		t.Fatal(err)
	}
	racerCl := e.client(jRace.Token)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 5 {
			ni := nodeInfo(1, 2, nil)
			ni.Epoch = uint64(i + 1)
			_, _ = racerCl.Register(ctx, "racer", ni)
		}
	}()
	go func() {
		defer wg.Done()
		_ = e.lead.RevokeNode(ctx, "racer")
	}()
	wg.Wait()
	ni99 := nodeInfo(1, 2, nil)
	ni99.Epoch = 99
	if _, err := racerCl.Register(ctx, "racer", ni99); errCode(err) != api.CodeUnauthorized {
		t.Fatalf("revoked racer registered after revoke: %v", err)
	}
	if e.srv.eng.HasNode("racer") {
		t.Fatal("revoked racer remained registered after concurrent register/revoke")
	}
}

func TestTicketExpiryAndTokenPersistenceAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	objects, err := repo.Open(t.Context(), filepath.Join(dir, "objects.git"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	srvDir := filepath.Join(dir, "server")
	dbPath := filepath.Join(srvDir, "events.db")
	if err := os.MkdirAll(srvDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bolt, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Open(t.Context(), Options{Dir: srvDir, Objects: objects, Events: bolt, Token: testToken, Now: clock, Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	tok1, _, _, err := srv.auth.mintTicket(60, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	// Advance past expiry -> must fail.
	now = now.Add(61 * time.Second)
	if _, err := srv.auth.consumeTicketAndMintNodeToken(tok1, "n1", nil, nil); err == nil {
		t.Fatal("expired ticket accepted")
	}
	// Mint valid ticket and redeem for n1.
	tok2, _, _, err := srv.auth.mintTicket(60, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	nodeTok, err := srv.auth.consumeTicketAndMintNodeToken(tok2, "n1", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Verify node_tokens.json exists with mode 0600 (and events.db has zero extra run buckets).
	tokInfo, err := os.Stat(filepath.Join(srvDir, "node_tokens.json"))
	if err != nil || tokInfo.Mode().Perm() != 0o600 {
		t.Fatalf("node_tokens.json stat = %v %v, want 0600", tokInfo, err)
	}
	srv.Close()
	bolt.Close()

	// Reopen bbolt + Server: events.db lists zero runs (safe for rollback to main!),
	// and n1's scoped token still authenticates from node_tokens.json!
	bolt2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer bolt2.Close()
	if runs, err := bolt2.Runs(); err != nil || len(runs) != 0 {
		t.Fatalf("bbolt Runs() after node token persistence = %v %v, want empty (rollback safety)", runs, err)
	}
	srv2, err := Open(t.Context(), Options{Dir: srvDir, Objects: objects, Events: bolt2, Token: testToken, Now: clock, Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Close()
	if id, _, ok := srv2.auth.matchNodeToken(nodeTok); !ok || id != model.NodeID("n1") {
		t.Fatalf("persisted node token after restart = (%q, %v), want (n1, true)", id, ok)
	}
}

func TestBinaryCrossPlatformAndTraversal(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	e.srv.version = "v2.0"
	foreignArch := "arm64"
	if goruntime.GOARCH == "arm64" {
		foreignArch = "amd64"
	}
	binDir := e.srv.binariesDir
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	crossPath := filepath.Join(binDir, "swarm-linux-"+foreignArch)

	// 1. Arbitrary non-Go bytes MUST be rejected even with a matching .version sidecar!
	if err := os.WriteFile(crossPath, []byte("not-a-go-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(crossPath+".version", []byte("v2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.lead.GetBinaryForPlatform(e.ctx, "linux", foreignArch); errCode(err) != api.CodeNotFound {
		t.Fatalf("non-Go payload accepted: %v, want not_found", err)
	}

	// 2. Wrong-arch Go executable (native test binary placed at foreign path) MUST be rejected!
	if exe, err := os.Executable(); err == nil {
		if raw, err := os.ReadFile(exe); err == nil {
			_ = os.WriteFile(crossPath, raw, 0o755)
			if _, _, err := e.lead.GetBinaryForPlatform(e.ctx, "linux", foreignArch); errCode(err) != api.CodeNotFound {
				t.Fatalf("wrong-arch Go binary accepted: %v, want not_found", err)
			}
		}
	}

	// 3. Real cross-compiled cmd/swarm binary for foreignArch with embedded v2.0 version:
	build := exec.CommandContext(e.ctx, "go", "build", "-buildvcs=false", "-ldflags", "-X main.version=v2.0", "-o", crossPath, "github.com/vitarb/swarm/cmd/swarm")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+foreignArch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("cross-build swarm for linux/%s: %v\n%s", foreignArch, err, out)
	}
	rawCross, err := os.ReadFile(crossPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(rawCross)
	wantSHA := hex.EncodeToString(sum[:])

	// Missing .version sidecar with no VCS metadata on a release server -> rejected!
	_ = os.Remove(crossPath + ".version")
	if _, _, err := e.lead.GetBinaryForPlatform(e.ctx, "linux", foreignArch); errCode(err) != api.CodeNotFound {
		t.Fatalf("unverified release cross-binary without sidecar/VCS accepted: %v, want not_found", err)
	}
	// Unbound .version sidecar (missing SHA-256) -> rejected!
	if err := os.WriteFile(crossPath+".version", []byte("v2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.lead.GetBinaryForPlatform(e.ctx, "linux", foreignArch); errCode(err) != api.CodeNotFound {
		t.Fatalf("unbound .version sidecar accepted: %v, want not_found", err)
	}
	// Wrong-SHA .version sidecar -> rejected!
	if err := os.WriteFile(crossPath+".version", []byte("v2.0 "+strings.Repeat("0", 64)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.lead.GetBinaryForPlatform(e.ctx, "linux", foreignArch); errCode(err) != api.CodeNotFound {
		t.Fatalf("wrong-SHA .version sidecar accepted: %v, want not_found", err)
	}
	// SHA-bound matching .version sidecar -> served with exact SHA!
	if err := os.WriteFile(crossPath+".version", []byte("v2.0 "+wantSHA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	body, sha, err := e.lead.GetBinaryForPlatform(e.ctx, "linux", foreignArch)
	if err != nil {
		t.Fatalf("GetBinaryForPlatform linux/%s: %v", foreignArch, err)
	}
	got, _ := io.ReadAll(body)
	body.Close()
	if len(got) != len(rawCross) || sha != wantSHA {
		t.Fatalf("got (len=%d, sha=%q), want (len=%d, sha=%q)", len(got), sha, len(rawCross), wantSHA)
	}

	// Stale .version sidecar -> rejected as 404!
	if err := os.WriteFile(crossPath+".version", []byte("v1.0-stale "+wantSHA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.lead.GetBinaryForPlatform(e.ctx, "linux", foreignArch); errCode(err) != api.CodeNotFound {
		t.Fatalf("stale cross-arch binary = %v, want not_found", err)
	}

	// Missing arch -> 404.
	if _, _, err := e.lead.GetBinaryForPlatform(e.ctx, "linux", "riscv64"); errCode(err) != api.CodeNotFound {
		t.Fatalf("missing arch = %v, want not_found", err)
	}
	// Traversal attempt -> 404 (rejected by validPlatformToken).
	if _, _, err := e.lead.GetBinaryForPlatform(e.ctx, "../etc", "passwd"); errCode(err) != api.CodeNotFound {
		t.Fatalf("traversal arch = %v, want not_found", err)
	}
}
