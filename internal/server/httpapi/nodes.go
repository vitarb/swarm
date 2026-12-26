package httpapi

import (
	"net/http"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

// nodeRoute refuses attempt-scoped callers: only a node agent speaks for a
// node, and it never forwards these calls from a sandbox.
func (s *Server) nodeRoute(w http.ResponseWriter, r *http.Request) bool {
	if err := s.eng.Authorize("", caller(r), server.ActNode); err != nil {
		s.fail(w, r, err)
		return false
	}
	return true
}

// ownNode enforces that a scoped per-node token may act only on its own node id.
func (s *Server) ownNode(w http.ResponseWriter, r *http.Request, id model.NodeID) bool {
	if p := principalOf(r); p.kind == principalNode && p.node != id {
		s.fail(w, r, apiErr(api.CodeForbidden, "token for node %s cannot act on node %s", p.node, id))
		return false
	}
	return true
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var info api.NodeInfo
	id := nodeParam(r)
	if !s.nodeRoute(w, r) || !s.ownNode(w, r, id) {
		return
	}
	if err := decode(w, r, &info); err != nil {
		s.fail(w, r, err)
		return
	}
	s.nodeLifecycleMu.Lock()
	defer s.nodeLifecycleMu.Unlock()
	p := principalOf(r)
	if p.kind == principalNode {
		if s.auth == nil || !s.auth.tokenStillValid(p.node, p.tokenHash) {
			s.fail(w, r, apiErr(api.CodeUnauthorized, "token for node %s has been revoked", p.node))
			return
		}
	} else if p.kind == principalAdmin && s.auth != nil && s.auth.hasTokenForNode(id) {
		s.fail(w, r, apiErr(api.CodeConflict, "node %s is enrolled with a scoped per-node token; revoke it first with `swarm nodes revoke %s`", id, id))
		return
	}
	resp, err := s.eng.Register(id, info)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) poll(w http.ResponseWriter, r *http.Request) {
	var req api.PollRequest
	id := nodeParam(r)
	if !s.nodeRoute(w, r) || !s.ownNode(w, r, id) {
		return
	}
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	req.WaitSeconds = min(max(req.WaitSeconds, 0), int(maxWait.Seconds()))
	resp, err := s.eng.Poll(r.Context(), id, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) nodes(w http.ResponseWriter, r *http.Request) {
	if !s.nodeRoute(w, r) {
		return
	}
	all := s.eng.Nodes()
	if p := principalOf(r); p.kind == principalNode {
		var own []api.NodeView
		for _, n := range all {
			if n.ID == p.node {
				own = append(own, n)
			}
		}
		reply(w, own)
		return
	}
	reply(w, all)
}

func (s *Server) drain(w http.ResponseWriter, r *http.Request) {
	var req api.DrainRequest
	id := nodeParam(r)
	if !s.nodeRoute(w, r) || !s.ownNode(w, r, id) {
		return
	}
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.eng.Drain(id, req.Drain); err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, struct{}{})
}

func (s *Server) leave(w http.ResponseWriter, r *http.Request) {
	id := nodeParam(r)
	if !s.nodeRoute(w, r) || !s.ownNode(w, r, id) {
		return
	}
	s.nodeLifecycleMu.Lock()
	defer s.nodeLifecycleMu.Unlock()
	p := principalOf(r)
	if p.kind == principalNode {
		// Revalidate under nodeLifecycleMu so a stale leave delayed across
		// --replace cannot revoke the newly issued replacement credential.
		if s.auth == nil || !s.auth.tokenStillValid(p.node, p.tokenHash) {
			s.fail(w, r, apiErr(api.CodeUnauthorized, "token for node %s has been revoked or replaced", p.node))
			return
		}
	} else if p.kind == principalAdmin && s.auth != nil && s.auth.hasTokenForNode(id) {
		// Prevent a legacy shared-token worker from accidentally revoking a
		// scoped-token replacement; operators revoke scoped nodes via RevokeNode.
		s.fail(w, r, apiErr(api.CodeConflict, "node %s uses a scoped per-node token; revoke it with `swarm nodes revoke %s`", id, id))
		return
	}
	hadToken := s.auth != nil && s.auth.hasTokenForNode(id)
	var forgetErr error
	if r.URL.Query().Get("idle") == "1" {
		forgetErr = s.eng.ForgetIdle(id)
	} else {
		forgetErr = s.eng.Forget(id)
	}
	if forgetErr != nil && (!hasAPICode(forgetErr, api.CodeNotFound) || !hadToken) {
		s.fail(w, r, forgetErr)
		return
	}
	if hadToken {
		if _, err := s.auth.revokeNodeToken(id); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	reply(w, struct{}{})
}

func (s *Server) records(w http.ResponseWriter, r *http.Request) {
	var req api.RecordsRequest
	if !s.nodeRoute(w, r) {
		return
	}
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	aid := attemptParam(r)
	if p := principalOf(r); p.kind == principalNode {
		if req.Node != p.node {
			s.fail(w, r, apiErr(api.CodeForbidden, "node %s cannot record for node %s", p.node, req.Node))
			return
		}
		if err := s.eng.CheckAttemptNode(aid, p.node, false); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	var patchCommits []model.GitHash
	for _, rec := range req.Records {
		if f := rec.Finished; f != nil {
			if f.Result != "" {
				defer s.pinArtifact(f.Result)()
			}
			if f.Patch != nil {
				defer s.pinArtifact(f.Patch.Digest)()
				defer s.pinCommit(f.Patch.Commit)()
				patchCommits = append(patchCommits, f.Patch.Commit)
			}
			if f.Check != nil && f.Check.Log != "" {
				defer s.pinArtifact(f.Check.Log)()
			}
			for _, pf := range f.Published {
				defer s.pinArtifact(pf.Digest)()
			}
		}
	}
	if err := s.keepCommits(r.Context(), patchCommits...); err != nil {
		s.fail(w, r, err)
		return
	}
	resp, err := s.eng.Records(aid, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) submitLiveDiff(w http.ResponseWriter, r *http.Request) {
	var req api.LiveDiffSubmission
	if !s.nodeRoute(w, r) {
		return
	}
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	aid := attemptParam(r)
	if p := principalOf(r); p.kind == principalNode {
		if req.Node != p.node {
			s.fail(w, r, apiErr(api.CodeForbidden, "node %s cannot submit live diff for node %s", p.node, req.Node))
			return
		}
		if err := s.eng.CheckAttemptNode(aid, p.node, false); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if err := s.eng.SubmitLiveDiff(aid, req); err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, struct{}{})
}
