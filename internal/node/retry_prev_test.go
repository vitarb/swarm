package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

func TestPrevInputPath(t *testing.T) {
	d := spool.Dir(t.TempDir())
	for p, ok := range map[string]bool{
		"notes.md":       true,
		"sub/x.txt":      true,
		"../evil":        false,
		"sub/../../x":    false,
		"/abs/path":      false,
		"./x":            false,
		"a/../b":         false,
		"":               false,
		`back\slash`:     false,
		"nested/.hidden": true,
	} {
		_, valid := prevInputPath(d, p)
		if valid != ok {
			t.Errorf("prevInputPath(%q): valid = %v, want %v", p, valid, ok)
		}
	}
	dst, _ := prevInputPath(d, "sub/x.txt")
	if want := filepath.Join(d.Inputs(), "_prev", "sub", "x.txt"); dst != want {
		t.Errorf("prevInputPath placed %s, want %s", dst, want)
	}
	// A published path that is itself inside a directory named like a captured
	// output stays disjoint: salvage mounts it under the published subtree.
	dst, _ = prevInputPath(d, path.Join(prevPublishedDir, "diff.patch", "notes.md"))
	if want := filepath.Join(d.Inputs(), "_prev", "published", "diff.patch", "notes.md"); dst != want {
		t.Errorf("prevInputPath placed %s, want %s", dst, want)
	}
}

// TestRetryMaterializesPrevOutputs: a manual retry of a failed agent lands
// the prior attempt's partial patch under /inputs/_prev/ and its published
// files under /inputs/_prev/published/, and the brief points at them.
func TestRetryMaterializesPrevOutputs(t *testing.T) {
	e := newEnv(t, false)
	n := e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_WRITE:partial.txt:x\nFAKE_PUBLISH:notes.md:partial work\nFAKE_EXIT:3\n"))
	v := e.waitState(run, "t1", model.StateFailed, model.StateDone)

	release := filepath.Join(t.TempDir(), "release")
	if _, err := e.lead.RetryTask(e.ctx, run, "t1", api.RetryRequest{
		ExpectedRev: v.Run.Task("t1").SpecRev, PromptAppend: "TEST_HOLD:" + release + "\n",
	}); err != nil {
		t.Fatal(err)
	}
	id := e.newestAttempt(run, "t1", api.StageRunning)
	if id == "r1-1" {
		t.Fatal("the retry reused the first attempt's id")
	}
	d := n.attemptDir(id)
	// The worker is held: materialization is complete, nothing is deleted yet.
	for _, p := range []string{"diff.patch", filepath.Join("published", "notes.md")} {
		f := filepath.Join(d.Inputs(), "_prev", filepath.FromSlash(p))
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("/inputs/_prev/%s missing on retry: %v", p, err)
		}
	}
	prompt, err := os.ReadFile(d.Prompt())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompt), "Previous attempt (#1) left partial outputs under /inputs/_prev/") ||
		!strings.Contains(string(prompt), "git apply /inputs/_prev/diff.patch") ||
		!strings.Contains(string(prompt), "/inputs/_prev/published/notes.md") {
		t.Fatalf("retry brief misses the prev-outputs line:\n%s", prompt)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	v = e.waitState(run, "t1", model.StateFailed, model.StateDone)
	if tk := v.Run.Task("t1"); len(tk.Attempts) != 2 {
		t.Fatalf("t1 has %d attempts, want 2", len(tk.Attempts))
	}
}

// TestRetryPrevPublishedPathCollision: a failed attempt with BOTH a captured
// patch AND published files named diff.patch/notes.md and result.md/notes.md
// must not block the retry: the captured patch mounts at
// /inputs/_prev/diff.patch while the published files mount under
// /inputs/_prev/published/, so both exist side by side and the retry starts.
func TestRetryPrevPublishedPathCollision(t *testing.T) {
	e := newEnv(t, false)
	n := e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1",
		"FAKE_WRITE:partial.txt:x\n"+
			"FAKE_PUBLISH:diff.patch/notes.md:trap\n"+
			"FAKE_PUBLISH:result.md/notes.md:trap2\n"+
			"FAKE_EXIT:3\n"))
	v := e.waitState(run, "t1", model.StateFailed, model.StateDone)

	release := filepath.Join(t.TempDir(), "release")
	if _, err := e.lead.RetryTask(e.ctx, run, "t1", api.RetryRequest{
		ExpectedRev: v.Run.Task("t1").SpecRev, PromptAppend: "TEST_HOLD:" + release + "\n",
	}); err != nil {
		t.Fatal(err)
	}
	id := e.newestAttempt(run, "t1", api.StageRunning)
	d := n.attemptDir(id)
	// The captured patch and both trap paths mount without colliding.
	for _, p := range []string{
		"diff.patch",
		filepath.Join("published", "diff.patch", "notes.md"),
		filepath.Join("published", "result.md", "notes.md"),
	} {
		f := filepath.Join(d.Inputs(), "_prev", filepath.FromSlash(p))
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("/inputs/_prev/%s missing on retry: %v", p, err)
		}
	}
	prompt, err := os.ReadFile(d.Prompt())
	if err != nil {
		t.Fatal(err)
	}
	// The captured patch is the one recommended for git apply.
	if !strings.Contains(string(prompt), "git apply /inputs/_prev/diff.patch") {
		t.Fatalf("retry brief misses the apply recommendation:\n%s", prompt)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if v = e.waitState(run, "t1", model.StateFailed, model.StateDone); v.Run.Task("t1") == nil {
		t.Fatal("t1 vanished")
	}
}

// newSalvageAttempt builds a minimal attempt whose only live dependency is
// the artifact client, so salvagePrev can be unit-tested without a node.
func newSalvageAttempt(t *testing.T, srvURL string, asg api.Assignment) *attempt {
	t.Helper()
	cl, err := api.New(srvURL, "")
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &attempt{
		n:   &Node{client: cl, log: log},
		log: log,
		dir: spool.Dir(t.TempDir()),
		asg: asg,
	}
}

// TestSalvagePrevBoundsOptionalFetch: a persistent 503 on an optional _prev
// salvage download is bounded by prevSalvageTimeout, so retry materialization
// (and the launch it gates) proceeds instead of stalling on the flaky server.
func TestSalvagePrevBoundsOptionalFetch(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set(api.HeaderError, "1")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(api.Error{Code: api.CodeInternal, Message: "storage is unhappy"})
	}))
	defer srv.Close()

	old := prevSalvageTimeout
	prevSalvageTimeout = 200 * time.Millisecond
	defer func() { prevSalvageTimeout = old }()

	dig := model.Digest(strings.Repeat("ab", 32))
	a := newSalvageAttempt(t, srv.URL, api.Assignment{
		Attempt:     "t1-2",
		PrevAttempt: 1,
		PrevPatch:   &model.File{Digest: dig},
		PrevResult:  &model.File{Digest: dig},
		PrevPublished: []model.File{
			{Path: "notes1.md", Digest: dig},
			{Path: "notes2.md", Digest: dig},
			{Path: "notes3.md", Digest: dig},
			{Path: "notes4.md", Digest: dig},
			{Path: "notes5.md", Digest: dig},
			{Path: "notes6.md", Digest: dig},
		},
	})
	start := time.Now()
	got := a.salvagePrev(context.Background())
	elapsed := time.Since(start)
	if !got.empty() {
		t.Fatalf("salvage of a persistently failing server mounted %+v, want nothing", got)
	}
	if hits.Load() == 0 {
		t.Fatal("the optional fetches were never attempted")
	}
	// All eight failing files share ONE 200ms total deadline rather than
	// taking 8 * 200ms = 1.6s+: the launch after salvage proceeds promptly.
	if elapsed > 1*time.Second {
		t.Fatalf("optional salvage exceeded shared budget (%s for 8 failing files under 200ms budget)", elapsed)
	}
}

// TestSalvagePrevRejectsUnsafePublishedPaths: the RAW published path is
// validated BEFORE joining under _prev/published/, so "../foo" and
// "a/../b" are skipped without any fetch and without normalizing an escape
// into a path outside the reserved published subtree. A valid sibling still
// mounts.
func TestSalvagePrevRejectsUnsafePublishedPaths(t *testing.T) {
	body := []byte("salvage")
	sum := sha256.Sum256(body)
	dig := model.Digest(hex.EncodeToString(sum[:]))
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Write(body)
	}))
	defer srv.Close()

	root := t.TempDir()
	a := newSalvageAttempt(t, srv.URL, api.Assignment{
		Attempt:     "t1-2",
		PrevAttempt: 1,
		PrevPublished: []model.File{
			{Path: "../foo", Digest: dig},
			{Path: "a/../b", Digest: dig},
			{Path: "ok.txt", Digest: dig},
		},
	})
	a.dir = spool.Dir(root)
	got := a.salvagePrev(context.Background())
	if len(got.published) != 1 || got.published[0].Path != "ok.txt" {
		t.Fatalf("salvage mounted %+v, want only the valid ok.txt", got.published)
	}
	if hits.Load() != 1 {
		t.Fatalf("the server served %d fetches, want only ok.txt's", hits.Load())
	}
	dst := filepath.Join(root, "inputs", "_prev", "published", "ok.txt")
	if b, err := os.ReadFile(dst); err != nil || !bytes.Equal(b, body) {
		t.Fatalf("ok.txt did not mount under _prev/published/: %v", err)
	}
	// Neither escape nor its normalized form exists anywhere on disk.
	for _, p := range []string{"../foo", "foo", "b", "a/b"} {
		if _, err := os.Stat(filepath.Join(root, "inputs", "_prev", p)); err == nil {
			t.Errorf("unsafe published path %q mounted outside the reserved subtree", p)
		}
	}
}
