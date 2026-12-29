package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// DefaultTimeout bounds how long a call waits for the server's answer, on top
// of any long-poll wait it asked for.
const DefaultTimeout = 30 * time.Second

// errorBodyLimit caps how much of an error response is read.
const errorBodyLimit = 64 << 10

type tokenState struct {
	mu      sync.RWMutex
	token   string
	refresh func() (string, error)
}

func (ts *tokenState) get() string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.token
}

func (ts *tokenState) set(tok string) {
	ts.mu.Lock()
	ts.token = tok
	ts.mu.Unlock()
}

// Client calls the server's API. It is safe for concurrent use.
type Client struct {
	base     url.URL // scheme, host and an optional path prefix
	auth     *tokenState
	attempt  model.AttemptID
	member   string
	clientID string
	timeout  time.Duration
	hc       *http.Client
}

type Option func(*Client)

// WithTimeout replaces DefaultTimeout.
func WithTimeout(d time.Duration) Option { return func(c *Client) { c.timeout = d } }

// WithTokenRefresher reloads the bearer token on a 401 Unauthorized response
// and retries only that single refused request (when its body is replayable).
func WithTokenRefresher(fn func() (string, error)) Option {
	return func(c *Client) { c.auth.refresh = fn }
}

// New returns a client for the server at baseURL: http://host:port[/prefix],
// or unix:///path/to.sock for an attempt's socket.
func New(baseURL, token string, opts ...Option) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("api: server URL: %w", err)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Loopback and unix sockets must never go through HTTP(S)_PROXY; remote
	// servers honor standard proxy environment variables for cloud/corporate egress.
	tr.Proxy = nil
	switch u.Scheme {
	case "http", "https":
		if u.Host == "" {
			return nil, fmt.Errorf("api: server URL %q has no host", baseURL)
		}
		if !isLoopbackHost(u.Hostname()) {
			tr.Proxy = http.ProxyFromEnvironment
		}
	case "unix":
		sock := u.Path
		if sock == "" {
			return nil, fmt.Errorf("api: server URL %q has no socket path", baseURL)
		}
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return DialUnix(ctx, sock)
		}
		// The host only fills the Host header; the dialer ignores it.
		u = &url.URL{Scheme: "http", Host: "swarm"}
	default:
		return nil, fmt.Errorf("api: server URL %q: scheme must be http, https or unix", baseURL)
	}
	c := &Client{
		base:    url.URL{Scheme: u.Scheme, Host: u.Host, Path: strings.TrimSuffix(u.Path, "/")},
		auth:    &tokenState{token: token},
		timeout: DefaultTimeout,
		// No Client.Timeout: it would cover reading a streamed body too.
		// Calls bound the wait for headers themselves (see do).
		// API calls carry scoped credentials and never redirect. Even a
		// different port on the same host can be an unrelated service.
		hc: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// WithAttempt returns a copy that scopes every call to the attempt. A node
// agent uses it to forward calls made inside that attempt's sandbox.
func (c *Client) WithAttempt(id model.AttemptID) *Client {
	cp := *c
	cp.attempt = id
	cp.member = ""
	cp.clientID = ""
	return &cp
}

// WithMember returns a copy that binds every external call to member and
// clientID without mutating the shared Client.
func (c *Client) WithMember(member, clientID string) *Client {
	cp := *c
	cp.attempt = ""
	cp.member = member
	cp.clientID = clientID
	return &cp
}

// request is one call. path is already expanded.
type request struct {
	route    Route
	path     string
	query    url.Values
	body     io.Reader
	ctype    string
	rangeHdr string
	allow416 bool
	// limit bounds the wait for response headers: the client timeout plus
	// any long-poll wait. Zero means no bound, for uploads whose request body
	// may take as long as it takes.
	limit time.Duration
}

// do sends r and returns the response once its headers arrive. A non-2xx
// answer is returned as *Error. The body is then read under ctx alone; the
// caller must close it.
func (c *Client) do(ctx context.Context, r request) (*http.Response, error) {
	return c.doAttempt(ctx, r, false)
}

func (c *Client) doAttempt(ctx context.Context, r request, retriedAuth bool) (*http.Response, error) {
	rctx, cancel := context.WithCancel(ctx)
	var timer *time.Timer
	if r.limit > 0 {
		timer = time.AfterFunc(r.limit, cancel)
	}
	// r.path is escaped already; joining strings keeps url.URL from escaping
	// it twice.
	target := c.base.String() + r.path
	if q := r.query.Encode(); q != "" {
		target += "?" + q
	}
	req, err := http.NewRequestWithContext(rctx, r.route.Method, target, r.body)
	if err != nil {
		cancel()
		return nil, err
	}
	getBody := req.GetBody
	if r.ctype != "" {
		req.Header.Set("Content-Type", r.ctype)
	}
	if r.rangeHdr != "" {
		req.Header.Set("Range", r.rangeHdr)
	}
	usedTok := ""
	if r.route != RouteHealth {
		usedTok = c.auth.get()
		req.Header.Set("Authorization", "Bearer "+usedTok)
	}
	if c.attempt != "" {
		req.Header.Set(HeaderAttempt, string(c.attempt))
	} else {
		if c.member != "" {
			req.Header.Set(HeaderMember, c.member)
		}
		if c.clientID != "" {
			req.Header.Set(HeaderClient, c.clientID)
		}
	}
	resp, err := c.hc.Do(req)
	if timer != nil && !timer.Stop() {
		if err == nil {
			resp.Body.Close()
		}
		cancel()
		return nil, fmt.Errorf("api: %s %s: no answer within %v: %w", r.route.Method, r.path, r.limit, context.DeadlineExceeded)
	}
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode/100 != 2 && !(r.allow416 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable) {
		apiErr := decodeError(resp)
		resp.Body.Close()
		cancel()
		if resp.StatusCode == http.StatusUnauthorized && !retriedAuth && r.route != RouteHealth && c.auth.refresh != nil {
			if newTok, rerr := c.auth.refresh(); rerr == nil && newTok != "" && newTok != usedTok {
				c.auth.set(newTok)
				if r.body == nil {
					return c.doAttempt(ctx, r, true)
				}
				if getBody != nil {
					if fresh, berr := getBody(); berr == nil {
						r2 := r
						r2.body = fresh
						return c.doAttempt(ctx, r2, true)
					}
				}
			}
		}
		return nil, apiErr
	}
	resp.Body = cancelOnClose{resp.Body, cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// decodeError turns a non-2xx response into *Error, even when the body is
// not one (a proxy's HTML page, a panic's plain text). Authoritative is true
// only when the Swarm server's HeaderError discriminator is present and the
// JSON error code is known and matches its HTTP status, so generic proxy or
// gateway responses (even JSON 403/404) never trigger permanent worker discards.
func decodeError(resp *http.Response) *Error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
	var e Error
	if json.Unmarshal(data, &e) == nil && isKnownCode(e.Code) {
		e.Authoritative = resp.Header.Get(HeaderError) == "1" && StatusForCode(e.Code) == resp.StatusCode
		return &e
	}
	msg := resp.Status
	if text := strings.TrimSpace(string(data)); text != "" {
		msg += ": " + text
	}
	return &Error{Code: codeForStatus(resp.StatusCode), Message: msg}
}

func isKnownCode(code string) bool {
	switch code {
	case CodeInvalid, CodeUnauthorized, CodeForbidden, CodeNotFound,
		CodeConflict, CodeBudget, CodeClosed, CodeProtocol, CodeInternal:
		return true
	}
	return false
}

func codeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return CodeInvalid
	case http.StatusUnauthorized:
		return CodeUnauthorized
	case http.StatusForbidden:
		return CodeForbidden
	case http.StatusNotFound:
		return CodeNotFound
	case http.StatusConflict:
		return CodeConflict
	case http.StatusUpgradeRequired:
		return CodeProtocol
	case http.StatusProxyAuthRequired, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return CodeInternal
	}
	if status >= 500 {
		return CodeInternal
	}
	return CodeInvalid
}

// StatusForCode is the HTTP status a server answers an error code with: the
// inverse of codeForStatus, except that budget and closed share 409 with
// conflict and the client reads them from the body.
func StatusForCode(code string) int {
	switch code {
	case CodeInvalid:
		return http.StatusBadRequest
	case CodeUnauthorized:
		return http.StatusUnauthorized
	case CodeForbidden:
		return http.StatusForbidden
	case CodeNotFound:
		return http.StatusNotFound
	case CodeConflict, CodeBudget, CodeClosed:
		return http.StatusConflict
	case CodeProtocol:
		return http.StatusUpgradeRequired
	}
	return http.StatusInternalServerError
}

// call sends in as JSON (nil: no body) and decodes the answer into out (nil:
// discard it). wait is the long-poll wait the request asks the server for.
func (c *Client) call(ctx context.Context, route Route, path string, q url.Values, wait time.Duration, in, out any) error {
	r := request{route: route, path: path, query: q, limit: c.timeout + wait}
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		r.body, r.ctype = bytes.NewReader(data), "application/json"
	}
	resp, err := c.do(ctx, r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("api: %s %s: decode answer: %w", route.Method, path, err)
	}
	return nil
}

// waitParam renders a long-poll wait in whole seconds, rounded up so a short
// wait does not become "return at once".
func waitParam(q url.Values, wait time.Duration) {
	if wait > 0 {
		q.Set(ParamWait, strconv.FormatInt(int64((wait+time.Second-1)/time.Second), 10))
	}
}

// Backoff bounds for Retry.
var (
	retryMin = 250 * time.Millisecond
	retryMax = 10 * time.Second
)

// Retry calls fn until it succeeds, fails in a way a retry cannot fix, or ctx
// ends. Only connection failures, timeouts and server errors (5xx) are
// retried, with capped exponential backoff. Use it only for idempotent calls,
// and build any request body inside fn: each try needs a fresh reader.
func Retry(ctx context.Context, fn func(context.Context) error) error {
	delay := retryMin
	for {
		err := fn(ctx)
		if err == nil || ctx.Err() != nil || !transient(err) {
			return err
		}
		// Full jitter keeps many nodes from retrying in step after an outage.
		t := time.NewTimer(rand.N(delay) + time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
		delay = min(2*delay, retryMax)
	}
}

func transient(err error) bool {
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == CodeInternal || !apiErr.Authoritative
	}
	var urlErr *url.Error
	var netErr net.Error
	return errors.As(err, &urlErr) || errors.As(err, &netErr) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF)
}
