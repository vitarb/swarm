package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

const (
	head  = 1 << 20  // bytes that must cross before the rest exists
	total = 32 << 20 // a body too large to be worth buffering
)

// gatedReader yields head bytes, then blocks until gate closes before
// yielding the rest. A client that buffered the whole body before sending
// would never see the gate open.
type gatedReader struct {
	n    int64
	gate <-chan struct{}
}

func (g *gatedReader) Read(p []byte) (int, error) {
	if g.n >= total {
		return 0, io.EOF
	}
	if g.n == head {
		select {
		case <-g.gate:
		case <-time.After(10 * time.Second):
			return 0, errors.New("body was not streamed: the server never saw its first bytes")
		}
	}
	limit := int64(total)
	if g.n < head {
		limit = head
	}
	p = p[:min(int64(len(p)), limit-g.n)]
	for i := range p {
		p[i] = byte(g.n + int64(i))
	}
	g.n += int64(len(p))
	return len(p), nil
}

// receiveGated reads an upload: once the first head bytes arrive it opens the
// gate, then counts the rest.
func receiveGated(t *testing.T, r io.Reader, gate chan struct{}) int64 {
	t.Helper()
	if _, err := io.ReadFull(r, make([]byte, head)); err != nil {
		t.Errorf("first bytes: %v", err)
		return 0
	}
	close(gate)
	n, err := io.Copy(io.Discard, r)
	if err != nil {
		t.Errorf("rest of the body: %v", err)
	}
	return head + n
}

// sendGated writes a download: head bytes, then the rest once the client
// shows it has read them.
func sendGated(t *testing.T, w http.ResponseWriter, gate <-chan struct{}) {
	g := &gatedReader{gate: gate}
	if _, err := io.CopyN(w, g, head); err != nil {
		t.Error(err)
		return
	}
	w.(http.Flusher).Flush()
	if _, err := io.Copy(w, g); err != nil {
		t.Error(err)
	}
}

// readGated reads a download the same way the server side of an upload does.
func readGated(t *testing.T, r io.Reader, gate chan struct{}) int64 {
	return receiveGated(t, r, gate)
}

func TestUploadsStream(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		route Route
		path  string
		query url.Values
		send  func(c *Client, body io.Reader) error
	}{
		{"PutArtifact", RouteArtifactPut, "/v1/artifacts/abc", nil,
			func(c *Client, body io.Reader) error { return c.PutArtifact(ctx, "abc", body) }},
		{"PutBundle", RouteBundlePut, "/v1/git/bundle", nil,
			func(c *Client, body io.Reader) error { return c.PutBundle(ctx, body) }},
		{"PutLog", RouteLogPut, "/v1/attempts/r-1-1/logs/stream", url.Values{"offset": {"4096"}},
			func(c *Client, body io.Reader) error {
				size, err := c.PutLog(ctx, "r-1-1", LogStream, 4096, body)
				if err == nil && size != 4096+total {
					err = fmt.Errorf("log size %d", size)
				}
				return err
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := make(chan struct{})
			received := make(chan int64, 1)
			c, hits := stub(t, func(w http.ResponseWriter, r *http.Request) {
				n := receiveGated(t, r.Body, gate)
				received <- n
				w.Header().Set(HeaderLogSize, strconv.FormatInt(4096+n, 10))
			})
			if err := tc.send(c, &gatedReader{gate: gate}); err != nil {
				t.Fatal(err)
			}
			h := <-hits
			if h.pattern != tc.route.Pattern() || h.path != tc.path || !reflect.DeepEqual(h.query, tc.query) && len(h.query)+len(tc.query) > 0 {
				t.Errorf("request %s %s %v", h.pattern, h.path, h.query)
			}
			if h.header.Get("Authorization") != "Bearer "+token || h.header.Get("Content-Type") != octetStream {
				t.Errorf("headers %v", h.header)
			}
			if got := <-received; got != total {
				t.Errorf("server received %d bytes, want %d", got, total)
			}
		})
	}
}

func TestDownloadsStream(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		route Route
		path  string
		query url.Values
		get   func(c *Client, gate chan struct{}) (int64, error)
	}{
		{"GetArtifact", RouteArtifactGet, "/v1/artifacts/abc", nil, func(c *Client, gate chan struct{}) (int64, error) {
			r, err := c.GetArtifact(ctx, "abc")
			if err != nil {
				return 0, err
			}
			defer r.Close()
			return readGated(t, r, gate), nil
		}},
		{"GetBundle", RouteBundleGet, "/v1/git/bundle", url.Values{"want": {"w1"}, "have": {"h1", "h2"}},
			func(c *Client, gate chan struct{}) (int64, error) {
				r, err := c.GetBundle(ctx, "w1", []model.GitHash{"h1", "h2"})
				if err != nil {
					return 0, err
				}
				defer r.Close()
				return readGated(t, r, gate), nil
			}},
		{"GetLog", RouteLogGet, "/v1/attempts/r-1-1/logs/stderr", url.Values{"offset": {"10"}, "wait": {"3"}},
			func(c *Client, gate chan struct{}) (int64, error) {
				pr, pw := io.Pipe()
				done := make(chan int64)
				go func() { done <- readGated(t, pr, gate) }()
				n, size, err := c.GetLog(ctx, "r-1-1", LogStderr, 10, 3*time.Second, pw)
				pw.CloseWithError(err)
				if err == nil && (size != 10+total || n != total) {
					err = fmt.Errorf("n %d, size %d", n, size)
				}
				return <-done, err
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := make(chan struct{})
			c, hits := stub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(HeaderLogSize, strconv.Itoa(10+total))
				sendGated(t, w, gate)
			})
			n, err := tc.get(c, gate)
			if err != nil {
				t.Fatal(err)
			}
			if n != total {
				t.Errorf("read %d bytes, want %d", n, total)
			}
			h := <-hits
			if h.pattern != tc.route.Pattern() || h.path != tc.path || !reflect.DeepEqual(h.query, tc.query) && len(h.query)+len(tc.query) > 0 {
				t.Errorf("request %s %s %v", h.pattern, h.path, h.query)
			}
		})
	}
}

func TestDownloadCancel(t *testing.T) {
	// A download has no deadline once headers arrive; ctx still ends it.
	c, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("x"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	rc, err := c.GetArtifact(ctx, "abc")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := io.ReadAll(rc); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancel: %v", err)
	}
}

func digest(b []byte) model.Digest {
	sum := sha256.Sum256(b)
	return model.Digest(hex.EncodeToString(sum[:]))
}

// artifactStub is a tiny artifact store: HEAD, GET and PUT by digest.
type artifactStub struct {
	mu    sync.Mutex
	held  map[model.Digest][]byte
	calls []string
}

func (a *artifactStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	sha := model.Digest(r.PathValue(WildSHA))
	a.calls = append(a.calls, r.Method)
	switch r.Method {
	case "HEAD":
		if a.held[sha] == nil {
			w.WriteHeader(http.StatusNotFound)
		}
	case "PUT":
		data, _ := io.ReadAll(r.Body)
		if digest(data) != sha {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"code":"invalid","message":"digest mismatch"}`)
			return
		}
		a.held[sha] = data
	}
}

// took returns the methods served since the last call, and the bytes held
// under sha.
func (a *artifactStub) took(sha model.Digest) (string, []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	calls := strings.Join(a.calls, " ")
	a.calls = nil
	return calls, a.held[sha]
}

func TestUpload(t *testing.T) {
	ctx := context.Background()
	a := &artifactStub{held: map[model.Digest][]byte{}}
	c, _ := stub(t, a.ServeHTTP)
	data := []byte(strings.Repeat("artifact ", 1000))
	check := func(what string, sha model.Digest, err error, want []byte, wantCalls string) {
		t.Helper()
		calls, held := a.took(sha)
		if err != nil || sha != digest(want) || !bytes.Equal(held, want) || calls != wantCalls {
			t.Errorf("%s: sha %s, err %v, held %d bytes, calls %q (want %q)", what, sha, err, len(held), calls, wantCalls)
		}
	}

	// A seekable reader is hashed in place, from where it stands.
	r := bytes.NewReader(append([]byte("skip"), data...))
	r.Seek(4, io.SeekStart)
	sha, err := c.Upload(ctx, r)
	check("seekable", sha, err, data, "HEAD PUT")

	sha, err = c.Upload(ctx, bytes.NewReader(data))
	check("already held", sha, err, data, "HEAD")

	other := []byte("another artifact")
	sha, err = c.Upload(ctx, io.MultiReader(bytes.NewReader(other)))
	check("spooled", sha, err, other, "HEAD PUT")

	if has, err := c.HasArtifact(ctx, digest([]byte("nope"))); has || err != nil {
		t.Errorf("HasArtifact of a missing artifact: %v, %v", has, err)
	}
	// PutArtifact trusts the caller's digest; the server is the judge.
	var apiErr *Error
	if err := c.PutArtifact(ctx, digest([]byte("x")), strings.NewReader("y")); !errors.As(err, &apiErr) || apiErr.Code != CodeInvalid {
		t.Errorf("mismatch: %v", err)
	}
}
