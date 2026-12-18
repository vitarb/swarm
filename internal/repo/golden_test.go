package repo

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// numstat is what `git apply --numstat` reads from a patch, summed: it does
// not depend on how object names in index lines are abbreviated.
type numstat struct {
	Files      int `json:"files"`
	Insertions int `json:"insertions"`
	Deletions  int `json:"deletions"`
}

// golden is testdata/golden.json: frozen reference data recorded from the
// tool's first implementation over testdata/corpus.json.
type golden struct {
	Base struct {
		Tree    model.GitHash `json:"tree"`
		Skipped int           `json:"skipped"`
	} `json:"base"`
	Edits map[string]struct {
		Tree    model.GitHash `json:"tree"`
		Files   int           `json:"files"`
		Numstat numstat       `json:"numstat"`
	} `json:"edits"`
}

// TestGoldenMatchesReference checks tree hashes against the recorded
// reference over the corpus. Patch bytes differ by design (this
// implementation uses --full-index), so for patches it checks that the patch
// turns the start tree into the reference result tree and reads as the same
// line counts.
func TestGoldenMatchesReference(t *testing.T) {
	var want golden
	readJSON(t, "testdata/golden.json", &want)
	corpus := loadCorpus(t)
	s := openStore(t)
	base := snapshotCheckout(t, s, buildCorpus(t))
	if base.Tree != want.Base.Tree {
		t.Fatalf("base tree %s, reference %s", base.Tree, want.Base.Tree)
	}
	if len(base.Skipped) != want.Base.Skipped {
		t.Errorf("skipped %v, reference skipped %d", base.Skipped, want.Base.Skipped)
	}
	if len(corpus.Edits) != len(want.Edits) {
		t.Fatalf("corpus has %d edit sets, golden %d: the corpus and the frozen golden must match", len(corpus.Edits), len(want.Edits))
	}
	for name, ops := range corpus.Edits {
		t.Run(name, func(t *testing.T) {
			ws := checkout(t, s, base.Commit, true)
			applyOps(t, ws, ops)
			p, patch := result(t, s, Workspace{Dir: ws, Start: base.Commit})
			g := want.Edits[name]
			if p.Tree != g.Tree {
				t.Errorf("tree %s, reference %s", p.Tree, g.Tree)
			}
			if p.Files != g.Files {
				t.Errorf("files %d, reference %d", p.Files, g.Files)
			}
			if got := applyNumstat(t, patch); got != g.Numstat {
				t.Errorf("numstat %+v, reference %+v", got, g.Numstat)
			}
			if int64(len(patch)) != p.Bytes {
				t.Errorf("streamed %d bytes, reported %d", len(patch), p.Bytes)
			}
			target := checkout(t, s, base.Commit, false)
			gitApply(t, target, patch)
			if got, _ := result(t, s, Workspace{Dir: target, Start: base.Commit}); got.Tree != g.Tree {
				t.Errorf("patch applied to the start tree gives %s, reference result %s", got.Tree, g.Tree)
			}
		})
	}
}

// gitApply applies a patch with plain `git apply --binary`, outside any
// repository.
func gitApply(t *testing.T, dir string, patch []byte) {
	t.Helper()
	if len(patch) == 0 {
		return
	}
	cmd := exec.Command("git", "apply", "--binary", "-")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	cmd.Stdin = bytes.NewReader(patch)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply: %v\n%s", err, out)
	}
}

func applyNumstat(t *testing.T, patch []byte) numstat {
	t.Helper()
	var n numstat
	if len(patch) == 0 {
		return n
	}
	cmd := exec.Command("git", "apply", "--numstat", "-")
	cmd.Dir = t.TempDir()
	cmd.Stdin = bytes.NewReader(patch)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.SplitN(line, "\t", 3)
		ins, _ := strconv.Atoi(f[0])
		del, _ := strconv.Atoi(f[1])
		n.Files++
		n.Insertions += ins
		n.Deletions += del
	}
	return n
}
