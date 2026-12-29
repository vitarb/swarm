package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

const token = "s3cret"

// hit is what the stub saw of one request.
type hit struct {
	pattern string // the route ServeMux matched
	path    string
	query   url.Values
	header  http.Header
	body    []byte
}

// stub serves every route through a real ServeMux, so a client path that the
// server's pattern would not match fails the test. handle answers; nil
// answers 200 with an empty JSON object.
func stub(t *testing.T, handle http.HandlerFunc, opts ...Option) (*Client, <-chan hit) {
	t.Helper()
	hits := make(chan hit, 16)
	mux := http.NewServeMux()
	for _, r := range Routes {
		mux.HandleFunc(r.Pattern(), func(w http.ResponseWriter, req *http.Request) {
			h := hit{pattern: req.Pattern, path: req.URL.EscapedPath(), query: req.URL.Query(), header: req.Header}
			if handle == nil || req.Header.Get("Content-Type") == "application/json" {
				h.body, _ = io.ReadAll(req.Body)
			}
			select {
			case hits <- h:
			default: // a test that does not read hits must not stall the server
			}
			if handle == nil {
				w.Write([]byte("{}"))
				return
			}
			handle(w, req)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, token, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c, hits
}

func jsonEqual(t *testing.T, what string, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: %v in %s", what, err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%s: bad expectation: %v", what, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("%s:\n got  %s\n want %s", what, got, want)
	}
}

func seqAnswer(seq uint64, err error) (any, error) { return SeqResponse{Seq: seq}, err }

func haveAnswer(have []model.GitHash, err error) (any, error) { return HaveResponse{Have: have}, err }

func TestJSONCalls(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		call  func(c *Client) (any, error)
		route Route
		path  string
		query url.Values // nil: none
		body  string     // expected request JSON; "" for no body
		reply string
	}{
		{"Health", func(c *Client) (any, error) { return c.Health(ctx) },
			RouteHealth, "/v1/health", nil, "", `{"ok":true,"protocol":1,"version":"v"}`},
		{"Register", func(c *Client) (any, error) {
			return c.Register(ctx, "n1", NodeInfo{Protocol: 1, OS: "linux", Arch: "amd64", CPU: 4, MemoryMiB: 8, MaxTasks: 2})
		}, RouteNodeRegister, "/v1/nodes/n1/register", nil,
			`{"protocol":1,"version":"","epoch":0,"os":"linux","arch":"amd64","cpu":4,"memory_mib":8,"cpu_overcommit":0,"max_tasks":2,"harnesses":null}`,
			`{"poll_seconds":20,"lease_seconds":60}`},
		{"Poll", func(c *Client) (any, error) {
			return c.Poll(ctx, "n1", PollRequest{Epoch: 3, Attempts: []AttemptReport{{Attempt: "a-1", Stage: StageRunning}}})
		}, RouteNodePoll, "/v1/nodes/n1/poll", nil,
			`{"epoch":3,"wait_seconds":0,"attempts":[{"attempt":"a-1","stage":"running","progress":{"usage":{}}}]}`,
			`{"stop":["a-2"],"drain":true}`},
		{"Nodes", func(c *Client) (any, error) { return c.Nodes(ctx) },
			RouteNodes, "/v1/nodes", nil, "", `[{"id":"n1","state":"ready","info":{"protocol":1,"version":"","epoch":0,"os":"","arch":"","cpu":0,"memory_mib":0,"cpu_overcommit":0,"max_tasks":0,"harnesses":null},"last_seen":"2026-01-02T03:04:05Z","attempts":1,"reserved_cpu":2,"reserved_mib":512}]`},
		{"Drain", func(c *Client) (any, error) { return nil, c.Drain(ctx, "n1", DrainRequest{Drain: true}) },
			RouteNodeDrain, "/v1/nodes/n1/drain", nil, `{"drain":true}`, `{}`},
		{"Records", func(c *Client) (any, error) {
			return c.Records(ctx, "r-1-1", RecordsRequest{Node: "n1", Epoch: 2,
				Records: []Record{{Seq: 1, Started: &model.AttemptStarted{Attempt: "r-1-1", StartTree: "t"}}}})
		}, RouteRecords, "/v1/attempts/r-1-1/records", nil,
			`{"node":"n1","epoch":2,"records":[{"seq":1,"started":{"attempt":"r-1-1","start_tree":"t"}}]}`,
			`{"acked":1}`},
		{"GitHave", func(c *Client) (any, error) { return haveAnswer(c.GitHave(ctx, []model.GitHash{"c1", "c2"})) },
			RouteGitHave, "/v1/git/have", nil, `{"commits":["c1","c2"]}`, `{"have":["c2"]}`},
		{"GitAncestry", func(c *Client) (any, error) { return haveAnswer(c.GitAncestry(ctx, "c9")) },
			RouteGitAncestry, "/v1/git/ancestry", url.Values{"commit": {"c9"}}, "", `{"have":["c9","c8"]}`},
		{"CreateRun", func(c *Client) (any, error) {
			return c.CreateRun(ctx, CreateRunRequest{Spec: model.RunSpec{Goal: "g"}, Base: model.Base{Tree: "t", Commit: "c"}, Key: "k"})
		}, RouteRunCreate, "/v1/runs", nil, "", `{"run":"r-1"}`},
		{"Runs", func(c *Client) (any, error) { return c.Runs(ctx, "sess") },
			RouteRuns, "/v1/runs", url.Values{"session": {"sess"}}, "",
			`[{"id":"r-1","status":"open","created":"2026-01-02T03:04:05Z","seq":4,"tasks":{"done":1}}]`},
		{"Runs/all", func(c *Client) (any, error) { return c.Runs(ctx, "") },
			RouteRuns, "/v1/runs", nil, "", `[]`},
		{"Run", func(c *Client) (any, error) { return c.Run(ctx, "r-1", 7, 1500*time.Millisecond) },
			RouteRun, "/v1/runs/r-1", url.Values{"after": {"7"}, "wait": {"2"}}, "", `{"run":null,"version":8}`},
		{"Run/now", func(c *Client) (any, error) { return c.Run(ctx, "r-1", 0, 0) },
			RouteRun, "/v1/runs/r-1", url.Values{"after": {"0"}}, "", `{"run":null,"version":1}`},
		{"RequestSummary", func(c *Client) (any, error) { return nil, c.RequestSummary(ctx, "r-1") }, RouteRunSummary, "/v1/runs/r-1/summary", nil, "", ""},
		{"RequestTitle", func(c *Client) (any, error) { return nil, c.RequestTitle(ctx, "r-1") }, RouteRunTitle, "/v1/runs/r-1/title", nil, "", ""},
		{"Events", func(c *Client) (any, error) { return c.Events(ctx, "r-1", 3, 5*time.Second) },
			RouteRunEvents, "/v1/runs/r-1/events", url.Values{"after": {"3"}, "wait": {"5"}}, "",
			`{"events":[{"seq":4,"t":"2026-01-02T03:04:05Z","type":"run.closed","actor":"lead","body":{"reason":"x"}}],"seq":4}`},
		{"CloseRun", func(c *Client) (any, error) {
			return seqAnswer(c.CloseRun(ctx, "r-1", CloseRunRequest{Reason: "done", Force: true}))
		}, RouteRunClose, "/v1/runs/r-1/close", nil, `{"reason":"done","force":true}`, `{"seq":11}`},
		{"Stats", func(c *Client) (any, error) {
			return c.Stats(ctx, "swarm", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
		}, RouteStats, "/v1/stats", url.Values{"repo": {"swarm"}, "since": {"2026-01-02T03:04:05Z"}}, "",
			`{"repo":"swarm","summary":{"runs":1,"agents":2,"avg_agents":2,"attempts":2,"retries":0,"retry_wins":0,"gates":0,"accepted_partial":0,"demotions":0},"rows":[]}`},
		{"Declare", func(c *Client) (any, error) {
			return c.Declare(ctx, "r-1", DeclareRequest{Tasks: []TaskRequest{{ID: "t1", Prompt: "p"}}, Key: "k1"})
		}, RouteTasks, "/v1/runs/r-1/tasks", nil, "", `{"tasks":["t1"],"seq":5}`},
		{"UpdateTask", func(c *Client) (any, error) {
			hold := false
			return seqAnswer(c.UpdateTask(ctx, "r-1", "t1", UpdateTaskRequest{ExpectedRev: 2, Hold: &hold}))
		}, RouteTaskUpdate, "/v1/runs/r-1/tasks/t1/update", nil, `{"expected_rev":2,"hold":false}`, `{"seq":6}`},
		{"AcceptTask", func(c *Client) (any, error) {
			return seqAnswer(c.AcceptTask(ctx, "r-1", "t1", AcceptTaskRequest{Attempt: "r-1-1", Reason: "partial"}))
		}, RouteTaskAccept, "/v1/runs/r-1/tasks/t1/accept", nil, `{"attempt":"r-1-1","reason":"partial"}`, `{"seq":7}`},
		{"CancelTask", func(c *Client) (any, error) {
			return seqAnswer(c.CancelTask(ctx, "r-1", "t1", CancelRequest{Reason: "no"}))
		},
			RouteTaskCancel, "/v1/runs/r-1/tasks/t1/cancel", nil, `{"reason":"no"}`, `{"seq":6}`},
		{"RetryTask", func(c *Client) (any, error) {
			return seqAnswer(c.RetryTask(ctx, "r-1", "t1", RetryRequest{ExpectedRev: 2}))
		},
			RouteTaskRetry, "/v1/runs/r-1/tasks/t1/retry", nil, `{"expected_rev":2}`, `{"seq":7}`},
		{"PostMessage", func(c *Client) (any, error) {
			return c.PostMessage(ctx, "r-1", MessageRequest{To: "lead", Kind: model.MsgQuestion, Body: "why?"})
		}, RouteMessages, "/v1/runs/r-1/messages", nil, `{"to":"lead","kind":"question","body":"why?"}`, `{"id":"m1","seq":8}`},
		{"Applied", func(c *Client) (any, error) {
			return seqAnswer(c.Applied(ctx, "r-1", AppliedRequest{Tasks: []model.TaskID{"t1"}, Patch: "p"}))
		}, RouteApplied, "/v1/runs/r-1/applied", nil, `{"tasks":["t1"],"patch":"p"}`, `{"seq":10}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, hits := stub(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, tc.reply) })
			got, err := tc.call(c)
			if err != nil {
				t.Fatal(err)
			}
			h := <-hits
			if h.pattern != tc.route.Pattern() || h.path != tc.path {
				t.Errorf("request matched %q at %s, want %q at %s", h.pattern, h.path, tc.route.Pattern(), tc.path)
			}
			if len(h.query) != 0 || tc.query != nil {
				if !reflect.DeepEqual(h.query, tc.query) {
					t.Errorf("query %v, want %v", h.query, tc.query)
				}
			}
			if auth := h.header.Get("Authorization"); (tc.route == RouteHealth) != (auth == "") {
				t.Errorf("Authorization %q on %s", auth, tc.name)
			} else if auth != "" && auth != "Bearer "+token {
				t.Errorf("Authorization %q", auth)
			}
			if h.header.Get(HeaderAttempt) != "" {
				t.Errorf("unscoped client sent %s", HeaderAttempt)
			}
			if tc.body != "" {
				jsonEqual(t, "request body", h.body, tc.body)
			}
			if tc.route.Method == "GET" && len(h.body) != 0 {
				t.Errorf("GET with a body: %s", h.body)
			}
			if got != nil {
				data, _ := json.Marshal(got)
				jsonEqual(t, "decoded answer", data, tc.reply)
			}
		})
	}
}

func TestWithAttempt(t *testing.T) {
	c, hits := stub(t, nil)
	scoped := c.WithAttempt("r-1-3")
	if err := scoped.Drain(context.Background(), "n1", DrainRequest{}); err != nil {
		t.Fatal(err)
	}
	if h := <-hits; h.header.Get(HeaderAttempt) != "r-1-3" || h.header.Get("Authorization") != "Bearer "+token {
		t.Errorf("scoped headers: %v", h.header)
	}
	// The original is unchanged.
	if err := c.Drain(context.Background(), "n1", DrainRequest{}); err != nil {
		t.Fatal(err)
	}
	if h := <-hits; h.header.Get(HeaderAttempt) != "" {
		t.Errorf("WithAttempt changed the original client")
	}
}

func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		name, ctype, body string
		status            int
		code, contains    string
	}{
		{"json", "application/json", `{"code":"budget","message":"max_children 2"}`, 409, CodeBudget, "max_children 2"},
		{"html", "text/html", "<html>Bad Gateway</html>", 502, CodeInternal, "502 Bad Gateway: <html>"},
		{"plain 404", "text/plain", "404 page not found\n", 404, CodeNotFound, "page not found"},
		{"empty 401", "", "", 401, CodeUnauthorized, "401 Unauthorized"},
		{"json without code", "application/json", `{"error":"x"}`, 400, CodeInvalid, `{"error":"x"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.ctype != "" {
					w.Header().Set("Content-Type", tc.ctype)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			_, err := c.Declare(context.Background(), "r-1", DeclareRequest{})
			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("error %T %v is not *Error", err, err)
			}
			if apiErr.Code != tc.code || !strings.Contains(apiErr.Message, tc.contains) {
				t.Errorf("got %+v, want code %s and message with %q", apiErr, tc.code, tc.contains)
			}
		})
	}
}

func TestLongPollCancel(t *testing.T) {
	c, hits := stub(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-hits; cancel() }()
	start := time.Now()
	_, err := c.Events(ctx, "r-1", 0, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("cancel took %v", d)
	}
}

func TestLongPollOutlastsTimeout(t *testing.T) {
	c, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		io.WriteString(w, `{"events":[],"seq":1}`)
	}, WithTimeout(100*time.Millisecond))
	// The wait extends the bound: the server answers within timeout + wait.
	if _, err := c.Events(context.Background(), "r-1", 0, time.Second); err != nil {
		t.Fatalf("long-poll cut short: %v", err)
	}
	// Without a wait the same slow answer is a timeout.
	_, err := c.Events(context.Background(), "r-1", 0, 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a deadline", err)
	}
	// Poll takes its wait from the body.
	if _, err := c.Poll(context.Background(), "n1", PollRequest{WaitSeconds: 1}); err != nil {
		t.Fatalf("poll cut short: %v", err)
	}
}

func TestUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "swarm-api")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var got atomic.Value
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.URL.Path + " " + r.Header.Get(HeaderAttempt))
		io.WriteString(w, `{"ok":true,"protocol":1,"version":"x"}`)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	c, err := New("unix://"+sock, token)
	if err != nil {
		t.Fatal(err)
	}
	h, err := c.WithAttempt("r-1-1").Health(context.Background())
	if err != nil || !h.OK {
		t.Fatalf("Health over the socket: %+v, %v", h, err)
	}
	if got.Load() != "/v1/health r-1-1" {
		t.Errorf("server saw %v", got.Load())
	}
}

func TestNewRejects(t *testing.T) {
	for _, u := range []string{"ftp://x", "unix://", "http://", "://"} {
		if _, err := New(u, token); err == nil {
			t.Errorf("New(%q) accepted", u)
		}
	}
	c, err := New("http://127.0.0.1:1/prefix/", token)
	if err != nil || c.base.String() != "http://127.0.0.1:1/prefix" {
		t.Errorf("prefix: %v, %v", c, err)
	}
}

func TestErrorsAuthoritativeAndIntermediary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		ctype    string
		swarmHdr bool
		body     string
		wantCode string
		wantAuth bool
	}{
		{"swarm json 403", 403, "application/json", true, `{"code":"forbidden","message":"wrong node"}`, CodeForbidden, true},
		{"swarm json 409 conflict", 409, "application/json", true, `{"code":"conflict","message":"stale epoch"}`, CodeConflict, true},
		{"gateway json 403 without swarm header", 403, "application/json", false, `{"code":"forbidden","message":"waf"}`, CodeForbidden, false},
		{"gateway json 404 without swarm header", 404, "application/json", false, `{"code":"not_found","message":"proxy"}`, CodeNotFound, false},
		{"proxy html 403", 403, "text/html", false, `<html>Forbidden by proxy</html>`, CodeForbidden, false},
		{"proxy plain 404", 404, "text/plain", false, "404 page not found", CodeNotFound, false},
		{"proxy 407 auth required", 407, "text/plain", false, "proxy auth required", CodeInternal, false},
		{"proxy 429 rate limit", 429, "text/plain", false, "too many requests", CodeInternal, false},
		{"proxy json unknown code", 403, "application/json", true, `{"code":"waf_blocked","message":"no"}`, CodeForbidden, false},
		{"proxy json mismatched status", 429, "application/json", true, `{"code":"invalid","message":"rate"}`, CodeInvalid, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.ctype != "" {
					w.Header().Set("Content-Type", tc.ctype)
				}
				if tc.swarmHdr {
					w.Header().Set(HeaderError, "1")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			_, err := c.Nodes(context.Background())
			var ae *Error
			if !errors.As(err, &ae) {
				t.Fatalf("got %T %v, want *Error", err, err)
			}
			if ae.Code != tc.wantCode || ae.Authoritative != tc.wantAuth {
				t.Errorf("got (%s, authoritative=%v), want (%s, authoritative=%v)", ae.Code, ae.Authoritative, tc.wantCode, tc.wantAuth)
			}
		})
	}
}

func TestTokenRefresherRetriesOnlySingle401(t *testing.T) {
	var currentTok atomic.Value
	currentTok.Store("tok-v1")
	var declareHits, runHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+currentTok.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"code":"unauthorized","message":"rotated"}`)
			return
		}
		switch r.URL.Path {
		case "/v1/runs/r-1/tasks":
			declareHits.Add(1)
			// Rotate token immediately after the mutation succeeds.
			currentTok.Store("tok-v2")
			io.WriteString(w, `{"tasks":["t1"],"seq":2}`)
		case "/v1/runs/r-1":
			runHits.Add(1)
			io.WriteString(w, `{"run":null,"version":2}`)
		default:
			io.WriteString(w, `{}`)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL, "tok-v1", WithTokenRefresher(func() (string, error) {
		return currentTok.Load().(string), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	// Step 1: mutation succeeds with tok-v1, triggering server token rotation.
	if _, err := c.Declare(context.Background(), "r-1", DeclareRequest{Tasks: []TaskRequest{{ID: "t1", Prompt: "p"}}}); err != nil {
		t.Fatalf("Declare: %v", err)
	}
	// Step 2: follow-up GET gets 401 -> client refreshes token and retries ONLY the GET.
	if _, err := c.Run(context.Background(), "r-1", 0, 0); err != nil {
		t.Fatalf("Run after rotation: %v", err)
	}
	if declareHits.Load() != 1 || runHits.Load() != 1 {
		t.Fatalf("hits declare=%d run=%d, want 1/1", declareHits.Load(), runHits.Load())
	}
}

func TestHTTPSAndProxyHandling(t *testing.T) {
	// Run the HTTP_PROXY assertions in an isolated subprocess so Go's
	// process-wide http.ProxyFromEnvironment sync.Once never caches stale values.
	cmd := exec.Command(os.Args[0], "-test.run=^TestHTTPSAndProxyHandlingSubprocess$")
	cmd.Env = append(os.Environ(), "SWARM_PROXY_SUBPROCESS=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("proxy subprocess failed: %v\n%s", err, out)
	}

	// HTTPS TLS server works end to end.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"protocol":4,"version":"tls-ok"}`)
	}))
	defer tlsSrv.Close()
	tlsCl, err := New(tlsSrv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	tlsCl.hc.Transport = tlsSrv.Client().Transport
	h, err := tlsCl.Health(context.Background())
	if err != nil || h.Version != "tls-ok" {
		t.Fatalf("https client = %+v %v", h, err)
	}
}

func TestHTTPSAndProxyHandlingSubprocess(t *testing.T) {
	if os.Getenv("SWARM_PROXY_SUBPROCESS") != "1" {
		t.Skip("helper subprocess for TestHTTPSAndProxyHandling")
	}
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"protocol":4,"version":"via-proxy"}`)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")

	// Non-loopback remote URL honors HTTP_PROXY.
	remoteCl, err := New("http://swarm.invalid:8743", token)
	if err != nil {
		t.Fatal(err)
	}
	h, err := remoteCl.Health(context.Background())
	if err != nil || h.Version != "via-proxy" || proxyHits.Load() != 1 {
		t.Fatalf("remote through HTTP_PROXY = %+v %v hits=%d", h, err, proxyHits.Load())
	}

	// Loopback URL MUST bypass HTTP_PROXY even when HTTP_PROXY is set.
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"protocol":4,"version":"direct-loopback"}`)
	}))
	defer direct.Close()
	localCl, err := New(direct.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	h, err = localCl.Health(context.Background())
	if err != nil || h.Version != "direct-loopback" || proxyHits.Load() != 1 {
		t.Fatalf("loopback bypassed proxy = %+v %v proxyHits=%d", h, err, proxyHits.Load())
	}
}

func TestRetry(t *testing.T) {
	retryMin, retryMax = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { retryMin, retryMax = 250*time.Millisecond, 10*time.Second })
	ctx := context.Background()

	var calls atomic.Int32
	c, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		switch n := calls.Add(1); {
		case n <= 2:
			http.Error(w, "busy", http.StatusServiceUnavailable)
		case r.URL.Path == "/v1/nodes/n1/drain":
			w.Header().Set(HeaderError, "1")
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"code":"conflict","message":"no"}`)
		default:
			io.WriteString(w, `{"poll_seconds":20}`)
		}
	})
	var resp *RegisterResponse
	err := Retry(ctx, func(ctx context.Context) (err error) {
		resp, err = c.Register(ctx, "n1", NodeInfo{})
		return err
	})
	if err != nil || resp.PollSeconds != 20 || calls.Load() != 3 {
		t.Fatalf("after 5xx: %v, %v, %d calls", resp, err, calls.Load())
	}

	// A refusal is final.
	calls.Store(10)
	err = Retry(ctx, func(ctx context.Context) error { return c.Drain(ctx, "n1", DrainRequest{}) })
	if calls.Load() != 11 {
		t.Errorf("conflict retried: %d calls, %v", calls.Load()-10, err)
	}

	// A server that is not there is retried until the context ends.
	dead, _ := New("http://127.0.0.1:1", token)
	tries := 0
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	err = Retry(ctx, func(ctx context.Context) error {
		tries++
		_, err := dead.Nodes(ctx)
		return err
	})
	if err == nil || tries < 3 {
		t.Errorf("connection refused: %d tries, %v", tries, err)
	}
}

func TestDoNotFollowServerRedirects(t *testing.T) {
	var redirected atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		redirected.Store(true)
		w.Write([]byte("[]"))
	}))
	defer other.Close()
	cl, _ := stub(t, func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, other.URL, http.StatusTemporaryRedirect)
	})
	if _, err := cl.Nodes(t.Context()); err == nil || redirected.Load() {
		t.Fatalf("client followed API redirect: hit=%v, err=%v", redirected.Load(), err)
	}
}
