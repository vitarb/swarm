package repo

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// countingRemote is a Serve that records what crossed the wire.
type countingRemote struct {
	Serve
	calls []string
	bytes int64
}

func (r *countingRemote) GitHave(ctx context.Context, commits []model.GitHash) ([]model.GitHash, error) {
	r.calls = append(r.calls, "have")
	return r.Serve.GitHave(ctx, commits)
}

func (r *countingRemote) GitAncestry(ctx context.Context, commit model.GitHash) ([]model.GitHash, error) {
	r.calls = append(r.calls, "ancestry")
	return r.Serve.GitAncestry(ctx, commit)
}

func (r *countingRemote) PutBundle(ctx context.Context, bundle io.Reader) error {
	r.calls = append(r.calls, "put")
	return r.Serve.PutBundle(ctx, &countReader{bundle, &r.bytes})
}

func (r *countingRemote) GetBundle(ctx context.Context, want model.GitHash, have []model.GitHash) (io.ReadCloser, error) {
	r.calls = append(r.calls, "get")
	body, err := r.Serve.GetBundle(ctx, want, have)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{&countReader{body, &r.bytes}, body}, nil
}

type countReader struct {
	r io.Reader
	n *int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += int64(n)
	return n, err
}

func (r *countingRemote) reset() { r.calls, r.bytes = nil, 0 }

func TestPushAndFetch(t *testing.T) {
	ctx := context.Background()
	lead, server, node := openStore(t), openStore(t), openStore(t)
	remote := &countingRemote{Serve: Serve{server}}

	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	// Use incompressible data so full vs. incremental bundle sizes do not
	// depend on zlib vs. zlib-ng compression ratios across runners.
	noise := make([]byte, 64<<10)
	rand.NewChaCha8([32]byte{}).Read(noise)
	writeFiles(t, dir, map[string]string{"big.txt": hex.EncodeToString(noise), "a.go": "package a\n"})
	first := snapshotCheckout(t, lead, dir)

	// A first push sends everything; a second has nothing to do.
	if err := lead.Push(ctx, remote, first.Commit); err != nil {
		t.Fatal(err)
	}
	full := remote.bytes
	if got := strings.Join(remote.calls, " "); got != "have put" {
		t.Fatalf("first push made calls %q", got)
	}
	remote.reset()
	if err := lead.Push(ctx, remote, first.Commit); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(remote.calls, " "); got != "have" || remote.bytes != 0 {
		t.Fatalf("repeated push made calls %q and sent %d bytes", got, remote.bytes)
	}

	// The node fetches the base in full.
	remote.reset()
	if err := node.Fetch(ctx, remote, first.Commit); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(remote.calls, " "); got != "ancestry get" {
		t.Fatalf("first fetch made calls %q", got)
	}
	if tree, err := node.TreeOf(ctx, first.Commit); err != nil || tree != first.Tree {
		t.Fatalf("node tree = %s, %v; want %s", tree, err, first.Tree)
	}

	// A small edit travels as a small bundle in both directions.
	writeFiles(t, dir, map[string]string{"a.go": "package a\n\nvar X = 1\n"})
	second := snapshotCheckout(t, lead, dir, first.Commit)
	remote.reset()
	if err := lead.Push(ctx, remote, second.Commit); err != nil {
		t.Fatal(err)
	}
	if remote.bytes == 0 || remote.bytes > full/4 {
		t.Fatalf("incremental push sent %d bytes; the full bundle was %d", remote.bytes, full)
	}
	remote.reset()
	if err := node.Fetch(ctx, remote, second.Commit); err != nil {
		t.Fatal(err)
	}
	if remote.bytes == 0 || remote.bytes > full/4 {
		t.Fatalf("incremental fetch received %d bytes; the full bundle was %d", remote.bytes, full)
	}

	// Holding the commit already costs no call at all.
	remote.reset()
	if err := node.Fetch(ctx, remote, second.Commit); err != nil {
		t.Fatal(err)
	}
	if len(remote.calls) != 0 {
		t.Fatalf("fetch of a held commit made calls %v", remote.calls)
	}
}

func TestFetchMissing(t *testing.T) {
	ctx := context.Background()
	server, node := openStore(t), openStore(t)
	err := node.Fetch(ctx, Serve{server}, model.GitHash(strings.Repeat("ab", 20)))
	if !errors.Is(err, ErrMissing) {
		t.Fatalf("err = %v, want ErrMissing", err)
	}
}

// A remote that stops reading must not leave the bundling goroutine behind.
type failingRemote struct{ Serve }

func (failingRemote) PutBundle(context.Context, io.Reader) error { return errors.New("upload refused") }

func TestPushUploadFails(t *testing.T) {
	ctx := context.Background()
	lead, server := openStore(t), openStore(t)
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeFiles(t, dir, map[string]string{"big.txt": strings.Repeat("payload\n", 200000)})
	snap := snapshotCheckout(t, lead, dir)
	err := lead.Push(ctx, failingRemote{Serve{server}}, snap.Commit)
	if err == nil || !strings.Contains(err.Error(), "upload refused") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := server.Has(ctx, snap.Commit); len(got) != 0 {
		t.Fatal("the server holds a commit whose upload failed")
	}
}
