package repo

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// machine is what one run of the snapshot pipeline produced.
type machine struct {
	base, result model.GitHash
	patch        model.Digest
}

// TestDeterminism snapshots the same content on two "machines" with
// different HOME, git config, environment and umask: the commits must be
// identical.
func TestDeterminism(t *testing.T) {
	src := buildCorpus(t)
	edits := loadCorpus(t).Edits["mixed"]

	run := func(t *testing.T, hostile bool) machine {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		old := syscall.Umask(0o022)
		defer syscall.Umask(old)
		if hostile {
			writeFiles(t, home, map[string]string{
				".gitconfig":             "[core]\n\tautocrlf = true\n[user]\n\tname = someone\n",
				".config/git/config":     "[core]\n\tautocrlf = true\n\teol = crlf\n",
				".config/git/attributes": "* text eol=crlf -diff\n",
			})
			t.Setenv("GIT_CONFIG_PARAMETERS", "'core.autocrlf'='true' 'diff.noprefix'='true'")
			t.Setenv("GIT_AUTHOR_NAME", "someone else")
			t.Setenv("GIT_COMMITTER_DATE", "@1700000000 +0900")
			t.Setenv("TZ", "Asia/Tokyo")
			t.Setenv("LANG", "de_DE.UTF-8")
			syscall.Umask(0o077)
		}
		s := openStore(t)
		base := snapshotCheckout(t, s, src)
		ws := checkout(t, s, base.Commit, true)
		applyOps(t, ws, edits)
		if hostile {
			// A per-user ignore file must not change what a workspace holds.
			writeFiles(t, home, map[string]string{".config/git/ignore": "*.txt\n*.c\n"})
		}
		p, _ := result(t, s, Workspace{Dir: ws, Start: base.Commit})
		return machine{base: base.Commit, result: p.Commit, patch: p.Digest}
	}

	var plain, hostile machine
	t.Run("plain", func(t *testing.T) { plain = run(t, false) })
	t.Run("hostile", func(t *testing.T) { hostile = run(t, true) })
	if plain != hostile {
		t.Fatalf("machines disagree:\n%+v\n%+v", plain, hostile)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal(err)
	}
}
