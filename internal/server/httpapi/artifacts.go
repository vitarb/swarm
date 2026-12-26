package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

// artifacts is a directory of immutable files named by their SHA-256:
// artifacts/<first two hex digits>/<sha>.
type artifacts struct{ dir, tmp string }

func (a artifacts) path(d model.Digest) string {
	return filepath.Join(a.dir, string(d[:2]), string(d))
}

func (a artifacts) has(d model.Digest) bool {
	_, err := os.Stat(a.path(d))
	return err == nil
}

// put streams r into a temporary file, hashing as it goes, and renames it
// into place once the digest is known. want, if set, must match. An artifact
// already present is never rewritten.
func (a artifacts) put(r io.Reader, want model.Digest) (model.Digest, error) {
	if want != "" && a.has(want) {
		return want, nil
	}
	f, err := os.CreateTemp(a.tmp, "artifact-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name()) // a no-op once renamed
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, maxArtifact+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", invalid("artifact upload: %v", err)
	}
	if n > maxArtifact {
		return "", invalid("artifact exceeds %d bytes", maxArtifact)
	}
	got := model.Digest(hex.EncodeToString(h.Sum(nil)))
	if want != "" && got != want {
		return "", invalid("artifact bytes hash to %s, not %s", got, want)
	}
	if a.has(got) {
		return got, nil
	}
	if err := os.MkdirAll(filepath.Dir(a.path(got)), 0o755); err != nil {
		return "", err
	}
	return got, os.Rename(f.Name(), a.path(got))
}

func (a artifacts) remove(d model.Digest) error {
	err := os.Remove(a.path(d))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func shaParam(r *http.Request) (model.Digest, error) {
	d := model.Digest(r.PathValue(api.WildSHA))
	if !d.Valid() {
		return "", invalid("%q is not a lowercase hex SHA-256", d)
	}
	return d, nil
}

// putArtifact is open to attempts: they attach artifacts to messages.
func (s *Server) putArtifact(w http.ResponseWriter, r *http.Request) {
	d, err := shaParam(r)
	if err == nil {
		err = s.eng.Authorize("", caller(r), server.ActRead)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer s.pinArtifact(d)()
	if s.artifacts.has(d) {
		// Read what the client is sending anyway, so it gets the answer
		// rather than a reset connection.
		io.Copy(io.Discard, io.LimitReader(r.Body, maxArtifact))
	} else if _, err := s.artifacts.put(r.Body, d); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// getArtifact answers GET and HEAD.
func (s *Server) getArtifact(w http.ResponseWriter, r *http.Request) {
	d, err := shaParam(r)
	if err == nil {
		err = s.eng.Authorize("", caller(r), server.ActRead)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f, err := os.Open(s.artifacts.path(d))
	if errors.Is(err, fs.ErrNotExist) {
		s.fail(w, r, apiErr(api.CodeNotFound, "no artifact %s", d))
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// resultExcerpt reads a bounded UTF-8-clean prefix of a server-selected
// result. Reading from byte 0 preserves Markdown code-fence context so tail
// excerpting never leaks fenced code. A missing or pruned artifact simply
// contributes no prose.
func (a artifacts) resultExcerpt(d model.Digest) string {
	if !d.Valid() {
		return ""
	}
	f, err := os.Open(a.path(d))
	if err != nil {
		return ""
	}
	defer f.Close()
	const limit = 8 << 10
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return ""
	}
	end := min(len(b), limit)
	if len(b) > limit {
		for end > limit-utf8.UTFMax && !utf8.RuneStart(b[end]) {
			end--
		}
	}
	return string(b[:end])
}
