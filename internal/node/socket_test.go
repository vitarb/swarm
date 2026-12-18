package node

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/node/spool"
)

func TestSocketProxyScrubsOutboundMessages(t *testing.T) {
	const (
		volatileSecret   = "volatile-oauth-token-1234567890"
		structuralSecret = "ghp_1234567890abcdefghij1234567890ab"
	)

	var gotBody string
	var gotAttempt, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAttempt = r.Header.Get(api.HeaderAttempt)
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		var req api.MessageRequest
		if err := json.Unmarshal(b, &req); err != nil {
			t.Errorf("upstream decode: %v (%q)", err, string(b))
		}
		gotBody = req.Body
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"m1","seq":5}`)
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	dir := spool.Dir(t.TempDir())
	if err := dir.Create(); err != nil {
		t.Fatal(err)
	}
	if err := spool.WriteJSON(dir.Job(), spool.Job{Attempt: "att-1", Secrets: []string{volatileSecret}}); err != nil {
		t.Fatal(err)
	}
	a := &attempt{
		n:   &Node{id: "n1", upstream: u, transport: upstream.Client().Transport, o: Options{Token: "srv-tok"}, log: slog.New(slog.DiscardHandler)},
		id:  "att-1",
		dir: dir,
		log: slog.New(slog.DiscardHandler),
	}

	payload, _ := json.Marshal(api.MessageRequest{
		To:   "lead",
		Kind: "question",
		Body: "found " + volatileSecret + " and " + structuralSecret,
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/runs/r1/messages", bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	a.proxy().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if gotAttempt != "att-1" || gotAuth != "Bearer srv-tok" {
		t.Errorf("headers attempt=%q auth=%q", gotAttempt, gotAuth)
	}
	if strings.Contains(gotBody, volatileSecret) || strings.Contains(gotBody, structuralSecret) {
		t.Errorf("unscrubbed secret reached server: %q", gotBody)
	}
	if !strings.Contains(gotBody, "[REDACTED:") {
		t.Errorf("expected redaction marker in %q", gotBody)
	}
}
