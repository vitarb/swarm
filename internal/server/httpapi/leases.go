package httpapi

import (
	"net/http"

	"github.com/vitarb/swarm/internal/api"
)

func (s *Server) acquireLease(w http.ResponseWriter, r *http.Request) {
	var req api.AcquireLeaseRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	l, err := s.eng.AcquireLease(req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, l)
}

func (s *Server) listLeases(w http.ResponseWriter, r *http.Request) {
	reply(w, s.eng.Leases())
}

func (s *Server) renewLease(w http.ResponseWriter, r *http.Request) {
	var req api.RenewLeaseRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	l, err := s.eng.RenewLease(r.PathValue(api.WildLease), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, l)
}

func (s *Server) bindLease(w http.ResponseWriter, r *http.Request) {
	var req api.BindLeaseRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	l, err := s.eng.BindLease(r.PathValue(api.WildLease), req.Run)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, l)
}

func (s *Server) releaseLease(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.ReleaseLease(r.PathValue(api.WildLease)); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
