package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

func digestString(s string) model.Digest {
	sum := sha256.Sum256([]byte(s))
	return model.Digest(hex.EncodeToString(sum[:]))
}

func (s *Server) resolveWorker(w http.ResponseWriter, r *http.Request) {
	var req api.WorkerRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	result, err := s.eng.ResolveWorker(req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, result)
}

func (s *Server) createRun(w http.ResponseWriter, r *http.Request) {
	var req api.CreateRunRequest
	if err := s.eng.Authorize("", caller(r), server.ActCreateRun); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	defer s.pinCommit(req.Base.Commit)()
	if err := s.keepCommits(r.Context(), req.Base.Commit); err != nil {
		s.fail(w, r, err)
		return
	}
	id, err := s.eng.CreateRun(req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, api.CreateRunResponse{Run: id})
}

func (s *Server) runs(w http.ResponseWriter, r *http.Request) {
	c := caller(r)
	if c.Attempt != "" {
		s.fail(w, r, apiErr(api.CodeForbidden, "an agent cannot list cluster runs"))
		return
	}
	if err := s.eng.Authorize("", c, server.ActRead); err != nil {
		s.fail(w, r, err)
		return
	}
	q := r.URL.Query()
	status := model.RunStatus(q.Get(api.ParamStatus))
	if status != "" && status != model.StatusOpen && status != model.StatusClosed {
		s.fail(w, r, invalid("status %q must be open or closed", status))
		return
	}
	reply(w, s.eng.RunsFiltered(api.RunsFilter{
		Session: q.Get(api.ParamSession),
		Status:  status,
		RepoKey: q.Get(api.ParamRepoKey),
	}))
}

func (s *Server) runSummary(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.RequestSummary(runParam(r), caller(r), s.artifacts.resultExcerpt); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) runTitle(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.RequestTitle(runParam(r), caller(r)); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) closeRun(w http.ResponseWriter, r *http.Request) {
	var req api.CloseRunRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	seq, err := s.eng.CloseRun(runParam(r), caller(r), req)
	s.seq(w, r, seq, err)
}

func (s *Server) joinMember(w http.ResponseWriter, r *http.Request) {
	var req api.JoinMemberRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	resp, err := s.eng.JoinMember(runParam(r), caller(r), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) leaveMember(w http.ResponseWriter, r *http.Request) {
	var req api.LeaveMemberRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	seq, err := s.eng.LeaveMember(runParam(r), caller(r), memberParam(r), req)
	s.seq(w, r, seq, err)
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	if caller(r).Attempt != "" {
		s.fail(w, r, apiErr(api.CodeForbidden, "an agent cannot read cross-run stats"))
		return
	}
	q := r.URL.Query()
	var since time.Time
	if raw := strings.TrimSpace(q.Get(api.ParamSince)); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			s.fail(w, r, invalid("since %q must be RFC3339", raw))
			return
		}
		since = parsed
	}
	reply(w, s.eng.StatsFiltered(q.Get(api.ParamRepo), q.Get(api.ParamRun), since))
}

// longPoll reads the after and wait parameters of a run read and checks
// that the caller may read the run.
func (s *Server) longPoll(r *http.Request) (after uint64, wait time.Duration, err error) {
	if err = s.eng.Authorize(runParam(r), caller(r), server.ActRead); err != nil {
		return
	}
	if after, err = uintParam(r, api.ParamAfter); err != nil {
		return
	}
	wait, err = waitParam(r)
	return
}

func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	after, wait, err := s.longPoll(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	c := caller(r)
	s.eng.TouchMember(runParam(r), c)
	view, _, err := s.eng.ViewFor(r.Context(), runParam(r), c, after, wait)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(view) // published once by the engine; sent as is
}

func (s *Server) runEvents(w http.ResponseWriter, r *http.Request) {
	after, wait, err := s.longPoll(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	c := caller(r)
	s.eng.TouchMember(runParam(r), c)
	resp, err := s.eng.EventsFor(r.Context(), runParam(r), c, after, wait)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

// declare stores prompt text as an artifact and passes its digest on: the
// engine only hashes, and a node fetches the prompt by digest.
func (s *Server) declare(w http.ResponseWriter, r *http.Request) {
	var req api.DeclareRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	var unpins []func()
	defer func() {
		for _, fn := range unpins {
			fn()
		}
	}()
	var baseCommits []model.GitHash
	for i := range req.Tasks {
		t := &req.Tasks[i]
		if t.Base != nil {
			unpins = append(unpins, s.pinCommit(t.Base.Commit))
			baseCommits = append(baseCommits, t.Base.Commit)
		}
		for _, f := range t.DiffInputs {
			unpins = append(unpins, s.pinArtifact(f.Digest))
		}
		for _, f := range t.InputFiles {
			unpins = append(unpins, s.pinArtifact(f.Digest))
		}
		if t.Prompt != "" && t.PromptSHA == "" {
			want := digestString(t.Prompt)
			unpins = append(unpins, s.pinArtifact(want))
			sha, err := s.artifacts.put(strings.NewReader(t.Prompt), want)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			t.PromptSHA, t.Prompt = sha, ""
		} else if t.PromptSHA != "" {
			unpins = append(unpins, s.pinArtifact(t.PromptSHA))
		}
	}
	if err := s.keepCommits(r.Context(), baseCommits...); err != nil {
		s.fail(w, r, err)
		return
	}
	resp, err := s.eng.Declare(runParam(r), caller(r), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) resolvePromptOverride(run model.RunID, c server.Caller, task model.TaskID, act server.Action, expectedRev uint64, prompt *string, promptSHA *model.Digest, promptAppend *string) (func(), error) {
	setCount := 0
	if prompt != nil {
		setCount++
	}
	if *promptSHA != "" {
		setCount++
	}
	if *promptAppend != "" {
		setCount++
	}
	if setCount > 1 {
		return nil, invalid("specify at most one of prompt, prompt_sha, or prompt_append")
	}
	if setCount == 0 {
		return func() {}, nil
	}
	switch {
	case prompt != nil:
		want := digestString(*prompt)
		unpin := s.pinArtifact(want)
		sha, err := s.artifacts.put(strings.NewReader(*prompt), want)
		if err != nil {
			unpin()
			return nil, err
		}
		*promptSHA = sha
		return unpin, nil
	case *promptAppend != "":
		prevSHA, err := s.eng.TaskPrompt(run, c, task, act, expectedRev)
		if err != nil {
			return nil, err
		}
		unpinPrev := s.pinArtifact(prevSHA)
		prevBytes, err := os.ReadFile(s.artifacts.path(prevSHA))
		unpinPrev()
		if err != nil {
			return nil, err
		}
		combined := *promptAppend
		if trimmed := strings.TrimRight(string(prevBytes), "\n"); trimmed != "" {
			combined = trimmed + "\n\n" + *promptAppend
		}
		want := digestString(combined)
		unpin := s.pinArtifact(want)
		sha, err := s.artifacts.put(strings.NewReader(combined), want)
		if err != nil {
			unpin()
			return nil, err
		}
		*promptSHA = sha
		*promptAppend = ""
		return unpin, nil
	default:
		return s.pinArtifact(*promptSHA), nil
	}
}

func (s *Server) update(w http.ResponseWriter, r *http.Request) {
	var req api.UpdateTaskRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	unpinPrompt, err := s.resolvePromptOverride(runParam(r), caller(r), taskParam(r), server.ActUpdate,
		req.ExpectedRev, req.Prompt, &req.PromptSHA, &req.PromptAppend)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer unpinPrompt()
	req.Prompt = nil
	if req.Base != nil {
		defer s.pinCommit(req.Base.Commit)()
		if err := s.keepCommits(r.Context(), req.Base.Commit); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if req.DiffInputs != nil {
		for _, f := range *req.DiffInputs {
			defer s.pinArtifact(f.Digest)()
		}
	}
	seq, err := s.eng.UpdateTask(runParam(r), caller(r), taskParam(r), req)
	s.seq(w, r, seq, err)
}

func (s *Server) accept(w http.ResponseWriter, r *http.Request) {
	var req api.AcceptTaskRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	seq, err := s.eng.AcceptTask(runParam(r), caller(r), taskParam(r), req)
	s.seq(w, r, seq, err)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	var req api.CancelRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	seq, err := s.eng.Cancel(runParam(r), caller(r), taskParam(r), req.Reason)
	s.seq(w, r, seq, err)
}

func (s *Server) interrupt(w http.ResponseWriter, r *http.Request) {
	resp, err := s.eng.Interrupt(runParam(r), caller(r), taskParam(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) liveDiff(w http.ResponseWriter, r *http.Request) {
	attemptN := 0
	if raw := strings.TrimSpace(r.URL.Query().Get(api.ParamAttempt)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			s.fail(w, r, invalid("attempt %q must be a positive integer", raw))
			return
		}
		attemptN = n
	}
	resp, err := s.eng.RequestLiveDiff(r.Context(), runParam(r), caller(r), taskParam(r), attemptN)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) retry(w http.ResponseWriter, r *http.Request) {
	var req api.RetryRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	unpinPrompt, err := s.resolvePromptOverride(runParam(r), caller(r), taskParam(r), server.ActRetry,
		req.ExpectedRev, req.Prompt, &req.PromptSHA, &req.PromptAppend)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer unpinPrompt()
	req.Prompt = nil
	seq, err := s.eng.Retry(runParam(r), caller(r), taskParam(r), req)
	s.seq(w, r, seq, err)
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	var req api.MessageRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	for _, f := range req.Artifacts {
		defer s.pinArtifact(f.Digest)()
	}
	resp, err := s.eng.Post(runParam(r), caller(r), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) applied(w http.ResponseWriter, r *http.Request) {
	var req api.AppliedRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	defer s.pinArtifact(req.Patch)()
	seq, err := s.eng.Applied(runParam(r), caller(r), req)
	s.seq(w, r, seq, err)
}

func (s *Server) economics(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	runID := model.RunID(q.Get(api.ParamRun))
	repoKey := q.Get(api.ParamRepoKey)
	reply(w, s.eng.Economics(runID, repoKey))
}

func (s *Server) insights(w http.ResponseWriter, r *http.Request) {
	days := 7
	if raw := strings.TrimSpace(r.URL.Query().Get(api.ParamDays)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			s.fail(w, r, invalid("days %q must be a positive integer", raw))
			return
		}
		days = n
	}
	reply(w, s.eng.Insights(days))
}

func (s *Server) ackAlerts(w http.ResponseWriter, r *http.Request) {
	var req api.AckAlertsRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if !req.All && len(req.IDs) == 0 {
		s.fail(w, r, invalid("pass at least one alert id or all=true"))
		return
	}
	resp, err := s.eng.AckAlerts(req.IDs, req.All)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) reloadConfig(w http.ResponseWriter, r *http.Request) {
	resp, err := s.eng.ReloadPolicy()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, resp)
}

func (s *Server) seq(w http.ResponseWriter, r *http.Request, seq uint64, err error) {
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, api.SeqResponse{Seq: seq})
}
