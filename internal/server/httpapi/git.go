package httpapi

import (
	"errors"
	"io"
	"net/http"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/server"
)

// gitError maps the object store's errors: a missing commit is not_found;
// any other failure is internal.
func gitError(err error) error {
	if errors.Is(err, repo.ErrMissing) {
		return apiErr(api.CodeNotFound, "%v", err)
	}
	return err
}

func validHashes(hs ...model.GitHash) error {
	for _, h := range hs {
		if !h.Valid() {
			return invalid("%q is not a git object name", h)
		}
	}
	return nil
}

func (s *Server) gitHave(w http.ResponseWriter, r *http.Request) {
	var req api.HaveRequest
	if err := s.eng.Authorize("", caller(r), server.ActRead); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := validHashes(req.Commits...); err != nil {
		s.fail(w, r, err)
		return
	}
	have, err := repo.Serve{Store: s.objects}.GitHave(r.Context(), req.Commits)
	if err != nil {
		s.fail(w, r, gitError(err))
		return
	}
	reply(w, api.HaveResponse{Have: have})
}

func (s *Server) gitAncestry(w http.ResponseWriter, r *http.Request) {
	commit := model.GitHash(r.URL.Query().Get(api.ParamCommit))
	err := s.eng.Authorize("", caller(r), server.ActRead)
	if err == nil {
		err = validHashes(commit)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	chain, err := repo.Serve{Store: s.objects}.GitAncestry(r.Context(), commit)
	if err != nil {
		s.fail(w, r, gitError(err))
		return
	}
	reply(w, api.HaveResponse{Have: chain})
}

// putBundle streams the upload into the store, which verifies it in
// quarantine: a corrupt or truncated bundle changes nothing.
func (s *Server) putBundle(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.Authorize("", caller(r), server.ActUpload); err != nil {
		s.fail(w, r, err)
		return
	}
	defer s.pinBundleUpload()()
	s.commitRefMu.RLock()
	defer s.commitRefMu.RUnlock()
	r.Body = http.MaxBytesReader(w, r.Body, maxBundle)
	if err := (repo.Serve{Store: s.objects}).PutBundle(r.Context(), r.Body); err != nil {
		// What arrived is at fault far more often than the store.
		s.fail(w, r, invalid("%v", err))
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) getBundle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	want := model.GitHash(q.Get(api.ParamWant))
	var have []model.GitHash
	for _, h := range q[api.ParamHave] {
		have = append(have, model.GitHash(h))
	}
	err := s.eng.Authorize("", caller(r), server.ActRead)
	if err == nil {
		err = validHashes(append(have, want)...)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	body, err := repo.Serve{Store: s.objects}.GetBundle(r.Context(), want, have)
	if err != nil {
		s.fail(w, r, gitError(err))
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	if _, err := io.Copy(w, body); err != nil {
		// Break the connection so the reader sees a failed transfer, not a
		// short bundle that ends cleanly.
		panic(http.ErrAbortHandler)
	}
}
