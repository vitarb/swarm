package node

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

// attemptState is the agent's notes on one attempt (state.json), enough for
// a restarted agent to resume it where it was.
type attemptState struct {
	Stage     string               `json:"stage"`
	Start     model.GitHash        `json:"start,omitempty"` // start commit, once materialized
	StartTree model.GitHash        `json:"start_tree,omitempty"`
	Demoted   []model.TaskID       `json:"demoted,omitempty"`  // from inputs demoted by from_conflict=ref
	Board     *model.BoardExposure `json:"board,omitempty"`    // materialized /inputs/_board.md receipt
	Excludes  []string             `json:"excludes,omitempty"` // top-level names bound from the origin checkout
	Launched  time.Time            `json:"launched,omitzero"`  // set once the unit exists
	Pulled    []pulled             `json:"pulled,omitempty"`   // results merged in by `swarm pull`, in order
	// Records are every record made, Seq = index+1; Acked of them are
	// applied by the server.
	Records []api.Record `json:"records,omitempty"`
	Acked   uint64       `json:"acked,omitempty"`
}

// finished is the attempt's finished record, once made.
func (s *attemptState) finished() *model.AttemptFinished {
	for _, r := range s.Records {
		if r.Finished != nil {
			return r.Finished
		}
	}
	return nil
}

func (s *attemptState) pulledCommits() []model.GitHash {
	var out []model.GitHash
	for _, p := range s.Pulled {
		out = append(out, p.Commit)
	}
	return out
}

func (s *attemptState) add(r api.Record) {
	r.Seq = uint64(len(s.Records)) + 1
	s.Records = append(s.Records, r)
}

// bumpEpoch reads, increments and stores the node's epoch. It never goes
// below the current Unix time, so a node whose state directory was wiped is
// still newer than what the server remembers of it.
func bumpEpoch(dir string) (uint64, error) {
	p := filepath.Join(dir, "epoch")
	var e uint64
	b, err := os.ReadFile(p)
	switch {
	case err == nil:
		e, _ = strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	case !errors.Is(err, fs.ErrNotExist):
		return 0, err
	}
	e = max(e+1, uint64(time.Now().Unix()))
	return e, spool.WriteFile(p, []byte(strconv.FormatUint(e, 10)+"\n"))
}

// dirTag is a short stable name for a node state directory. Unit names carry
// it, so a node lists and stops only its own units.
func dirTag(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:])[:8]
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// removeAll removes a tree even when a worker left directories without
// permissions in it.
func removeAll(p string) error {
	if err := os.RemoveAll(p); err == nil {
		return nil
	}
	filepath.WalkDir(p, func(path string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(p)
}
