package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// Raw byte transfers. Bodies stream in both directions: nothing here holds a
// whole artifact, bundle or log in memory.

const octetStream = "application/octet-stream"

// upload sends body with no deadline beyond ctx: a large body may take as
// long as the link needs.
func (c *Client) upload(ctx context.Context, route Route, path string, q url.Values, body io.Reader) (*http.Response, error) {
	if _, isCloser := body.(io.Closer); isCloser {
		// Prevent http.Transport from closing caller-owned *os.File bodies so
		// callers can safely seek and retry after transient proxy/HTTP errors.
		body = io.NopCloser(body)
	}
	resp, err := c.do(ctx, request{route: route, path: path, query: q, body: body, ctype: octetStream})
	if err != nil {
		return nil, err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp, nil
}

// download waits for the response headers within the client timeout plus
// wait, then hands the body to the caller.
func (c *Client) download(ctx context.Context, route Route, path string, q url.Values, wait time.Duration) (*http.Response, error) {
	return c.do(ctx, request{route: route, path: path, query: q, limit: c.timeout + wait})
}

func logSize(resp *http.Response) (int64, error) {
	size, err := strconv.ParseInt(resp.Header.Get(HeaderLogSize), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("api: bad %s header: %w", HeaderLogSize, err)
	}
	return size, nil
}

// PutLog sends body, which starts at offset in the attempt's log. The server
// keeps only the bytes beyond what it holds: a body starting before its end
// is a retry, one starting after it is kept not at all. The reply is always
// the log's size; send from there next.
func (c *Client) PutLog(ctx context.Context, attempt model.AttemptID, name string, offset int64, body io.Reader) (int64, error) {
	q := url.Values{ParamOffset: {strconv.FormatInt(offset, 10)}}
	resp, err := c.upload(ctx, RouteLogPut, RouteLogPut.Expand(string(attempt), name), q, body)
	if err != nil {
		return 0, err
	}
	return logSize(resp)
}

// GetLog copies the log from offset into w, waiting up to wait for bytes
// beyond offset. It returns how many bytes it copied and the log's size.
func (c *Client) GetLog(ctx context.Context, attempt model.AttemptID, name string, offset int64, wait time.Duration, w io.Writer) (n, size int64, err error) {
	q := url.Values{ParamOffset: {strconv.FormatInt(offset, 10)}}
	waitParam(q, wait)
	resp, err := c.download(ctx, RouteLogGet, RouteLogGet.Expand(string(attempt), name), q, wait)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if size, err = logSize(resp); err != nil {
		return 0, 0, err
	}
	n, err = io.Copy(w, resp.Body)
	return n, size, err
}

// PutArtifact uploads body as the artifact named sha. The server hashes what
// arrives and refuses a mismatch; see Upload for a call that hashes first.
func (c *Client) PutArtifact(ctx context.Context, sha model.Digest, body io.Reader) error {
	_, err := c.upload(ctx, RouteArtifactPut, RouteArtifactPut.Expand(string(sha)), nil, body)
	return err
}

// GetArtifact opens an artifact for reading. The caller closes it.
func (c *Client) GetArtifact(ctx context.Context, sha model.Digest) (io.ReadCloser, error) {
	body, _, err := c.GetArtifactSized(ctx, sha)
	return body, err
}

// GetArtifactSized opens an artifact for reading and returns its byte size
// from Content-Length (-1 when unknown). The caller closes it.
func (c *Client) GetArtifactSized(ctx context.Context, sha model.Digest) (io.ReadCloser, int64, error) {
	resp, err := c.download(ctx, RouteArtifactGet, RouteArtifactGet.Expand(string(sha)), nil, 0)
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

// GetArtifactTail reads up to the final limit bytes of an artifact using an
// HTTP suffix range request (falling back cleanly to bounded tail buffering
// when the server answers 200 OK). It returns the tail bytes, total size
// (-1 if unknown), and whether earlier bytes were omitted.
func (c *Client) GetArtifactTail(ctx context.Context, sha model.Digest, limit int64) (data []byte, total int64, truncated bool, err error) {
	if limit <= 0 {
		return nil, 0, false, nil
	}
	resp, err := c.do(ctx, request{
		route: RouteArtifactGet, path: RouteArtifactGet.Expand(string(sha)),
		rangeHdr: fmt.Sprintf("bytes=-%d", limit), allow416: true, limit: c.timeout,
	})
	if err != nil {
		return nil, 0, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return nil, 0, false, nil
	}
	if resp.StatusCode == http.StatusPartialContent {
		b, rerr := io.ReadAll(io.LimitReader(resp.Body, limit))
		if rerr != nil {
			return nil, 0, false, rerr
		}
		start, tot := parseContentRange(resp.Header.Get("Content-Range"))
		return b, tot, start > 0, nil
	}
	// Server ignored Range and sent 200 OK: keep only the final limit bytes.
	var tail []byte
	var readTotal int64
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			readTotal += int64(n)
			tail = append(tail, buf[:n]...)
			if int64(len(tail)) > limit {
				copy(tail, tail[int64(len(tail))-limit:])
				tail = tail[:limit]
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, 0, false, rerr
		}
	}
	return tail, readTotal, readTotal > limit, nil
}

func parseContentRange(h string) (start, total int64) {
	h = strings.TrimSpace(strings.TrimPrefix(h, "bytes "))
	rng, totStr, ok := strings.Cut(h, "/")
	if !ok {
		return 0, -1
	}
	total, err := strconv.ParseInt(totStr, 10, 64)
	if err != nil {
		total = -1
	}
	sStr, _, ok := strings.Cut(rng, "-")
	if !ok {
		return 0, total
	}
	start, err = strconv.ParseInt(sStr, 10, 64)
	if err != nil {
		start = 0
	}
	return start, total
}

// GetBinary downloads the server's own executable and returns its body along
// with the Swarm-Binary-SHA256 header if the server sent one. The caller closes
// the body.
func (c *Client) GetBinary(ctx context.Context) (io.ReadCloser, string, error) {
	return c.GetBinaryForPlatform(ctx, "", "")
}

// GetBinaryForPlatform downloads the server's executable for goos/goarch (or
// the server's own platform when empty) along with Swarm-Binary-SHA256.
func (c *Client) GetBinaryForPlatform(ctx context.Context, goos, goarch string) (io.ReadCloser, string, error) {
	var q url.Values
	if goos != "" || goarch != "" {
		q = url.Values{}
		if goos != "" {
			q.Set(ParamOS, goos)
		}
		if goarch != "" {
			q.Set(ParamArch, goarch)
		}
	}
	resp, err := c.download(ctx, RouteBinary, RouteBinary.Path, q, 0)
	if err != nil {
		return nil, "", err
	}
	return resp.Body, strings.TrimSpace(resp.Header.Get(HeaderBinarySHA)), nil
}

// HasArtifact reports whether the server holds the artifact.
func (c *Client) HasArtifact(ctx context.Context, sha model.Digest) (bool, error) {
	resp, err := c.download(ctx, RouteArtifactHead, RouteArtifactHead.Expand(string(sha)), nil, 0)
	var apiErr *Error
	if errors.As(err, &apiErr) && apiErr.Code == CodeNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	return true, nil
}

// Upload hashes r and uploads it unless the server already holds an artifact
// with that digest. A seekable r is read twice; anything else is spooled to
// a temporary file so that the hash comes before the upload.
func (c *Client) Upload(ctx context.Context, r io.Reader) (model.Digest, error) {
	var start int64
	rs, ok := r.(io.ReadSeeker)
	if ok {
		var err error
		if start, err = rs.Seek(0, io.SeekCurrent); err != nil {
			return "", err
		}
	} else {
		tmp, err := os.CreateTemp("", "swarm-upload-*")
		if err != nil {
			return "", err
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		if _, err := io.Copy(tmp, r); err != nil {
			return "", err
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		rs = tmp
	}
	h := sha256.New()
	if _, err := io.Copy(h, rs); err != nil {
		return "", err
	}
	sha := model.Digest(hex.EncodeToString(h.Sum(nil)))
	if has, err := c.HasArtifact(ctx, sha); err != nil {
		return "", err
	} else if has {
		return sha, nil
	}
	if _, err := rs.Seek(start, io.SeekStart); err != nil {
		return "", err
	}
	if err := c.PutArtifact(ctx, sha, rs); err != nil {
		return "", err
	}
	return sha, nil
}

// PutBundle uploads a git bundle into the server's object store.
func (c *Client) PutBundle(ctx context.Context, bundle io.Reader) error {
	_, err := c.upload(ctx, RouteBundlePut, RouteBundlePut.Expand(), nil, bundle)
	return err
}

// GetBundle opens a bundle that brings a repository holding have up to want.
// The caller closes it.
func (c *Client) GetBundle(ctx context.Context, want model.GitHash, have []model.GitHash) (io.ReadCloser, error) {
	q := url.Values{ParamWant: {string(want)}}
	for _, h := range have {
		q.Add(ParamHave, string(h))
	}
	resp, err := c.download(ctx, RouteBundleGet, RouteBundleGet.Expand(), q, 0)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}
