package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

func TestOptionalInputSalvageAndBrief(t *testing.T) {
	t.Run("salvage_skips_unsafe_corrupt_and_missing_files_without_failing", func(t *testing.T) {
		goodBody := []byte("# Plan\nstep 1\n")
		goodSum := sha256.Sum256(goodBody)
		goodDig := model.Digest(hex.EncodeToString(goodSum[:]))
		badDig := model.Digest(strings.Repeat("cd", 32))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, string(goodDig)) {
				w.Write(goodBody)
				return
			}
			w.Header().Set(api.HeaderError, "1")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(api.Error{Code: api.CodeNotFound, Message: "missing"})
		}))
		defer srv.Close()

		root := t.TempDir()
		asg := api.Assignment{
			Attempt: "w1-1",
			Task:    model.TaskSpec{ID: "w1"},
			OptionalInputs: []api.OptionalRef{
				{
					Task:        "plan-ok",
					Attempt:     "p1-1",
					Disposition: model.OptPartial,
					Files: []model.File{
						{Path: "../escape.md", Digest: goodDig},
						{Path: "missing.md", Digest: badDig},
						{Path: "plan.md", Digest: goodDig},
					},
				},
				{
					Task:        "plan-gone",
					Attempt:     "p2-1",
					Disposition: model.OptPartial,
					Files:       []model.File{{Path: "lost.md", Digest: badDig}},
				},
				{
					Task:        "plan-cancel",
					Disposition: model.OptCancelled,
				},
			},
		}
		a := newSalvageAttempt(t, srv.URL, asg)
		a.dir = spool.Dir(root)

		mounted := a.salvageOptionalInputs(context.Background())
		if len(mounted) != 3 {
			t.Fatalf("mounted len = %d, want 3", len(mounted))
		}
		if len(mounted[0].Files) != 1 || mounted[0].Files[0].Path != "plan.md" {
			t.Fatalf("mounted[0].Files = %+v, want only [plan.md]", mounted[0].Files)
		}
		if len(mounted[1].Files) != 0 {
			t.Fatalf("mounted[1].Files = %+v, want empty when download fails", mounted[1].Files)
		}
		if mounted[2].Disposition != model.OptCancelled || len(mounted[2].Files) != 0 {
			t.Fatalf("mounted[2] = %+v, want cancelled", mounted[2])
		}

		// Verify file on disk and no escaped file.
		dst := filepath.Join(root, "inputs", "plan-ok", "plan.md")
		if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, goodBody) {
			t.Fatalf("plan.md not mounted properly: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "inputs", "escape.md")); !os.IsNotExist(err) {
			t.Fatalf("unsafe path escaped into inputs/: %v", err)
		}

		// Brief advertises ONLY mounted files and marks failed-download partial as (no output).
		asg.OptionalInputs = mounted
		out := brief(asg)
		if !strings.Contains(out, `"plan-ok" (/inputs/plan-ok/: plan.md, partial)`) {
			t.Fatalf("brief missing mounted partial file:\n%s", out)
		}
		if strings.Contains(out, "missing.md") || strings.Contains(out, "lost.md") || strings.Contains(out, "escape.md") {
			t.Fatalf("brief advertised unmounted/unsafe optional files:\n%s", out)
		}
		if !strings.Contains(out, `"plan-gone" (no output)`) {
			t.Fatalf("brief did not downgrade unmounted partial to (no output):\n%s", out)
		}
		if !strings.Contains(out, `"plan-cancel" (cancelled)`) {
			t.Fatalf("brief missing cancelled optional input:\n%s", out)
		}
		if words := len(strings.Fields(out)); words > 150 {
			t.Fatalf("brief with optional inputs exceeded 150-word cap: %d words\n%s", words, out)
		}
	})

	t.Run("shared_timeout_bounds_slow_optional_downloads", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		old := optionalInputSalvageTimeout
		optionalInputSalvageTimeout = 150 * time.Millisecond
		defer func() { optionalInputSalvageTimeout = old }()

		dig := model.Digest(strings.Repeat("ef", 32))
		a := newSalvageAttempt(t, srv.URL, api.Assignment{
			Attempt: "w2-1",
			OptionalInputs: []api.OptionalRef{
				{
					Task:        "slow",
					Attempt:     "s1",
					Disposition: model.OptUsable,
					Files: []model.File{
						{Path: "a.md", Digest: dig},
						{Path: "b.md", Digest: dig},
						{Path: "c.md", Digest: dig},
					},
				},
			},
		})
		start := time.Now()
		got := a.salvageOptionalInputs(context.Background())
		elapsed := time.Since(start)
		if len(got) != 1 || len(got[0].Files) != 0 {
			t.Fatalf("expected 0 mounted files on timeout, got %+v", got)
		}
		if elapsed > 1*time.Second {
			t.Fatalf("optional input salvage exceeded shared budget: %s", elapsed)
		}
	})
}
