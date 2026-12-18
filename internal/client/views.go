package client

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// refreshAllowEmpty brings the session's run views up to date without refusing
// an empty directory session outside a git checkout. It refreshes the union of
// this checkout session's runs and any explicitly joined run, without fetching
// full views for unrelated repo runs.
func (s *Session) refreshAllowEmpty(ctx context.Context) ([]*api.RunView, error) {
	if s.attempt != nil {
		v, err := s.api.Run(ctx, s.attempt.run, 0, 0)
		if err != nil {
			return nil, err
		}
		s.setView(v)
		return []*api.RunView{v}, nil
	}
	runs, err := s.api.Runs(ctx, s.id)
	if err != nil {
		return nil, err
	}
	cur := s.loadSessionCursors()
	seen := make(map[model.RunID]bool, len(runs)+2)
	for _, r := range runs {
		seen[r.ID] = true
	}
	var extra []model.RunID
	if cur.JoinedRun != "" && !seen[cur.JoinedRun] {
		seen[cur.JoinedRun] = true
		extra = append(extra, cur.JoinedRun)
	}
	if cur.ActiveRun != "" && !seen[cur.ActiveRun] {
		if _, hasMember := cur.RunMembers[cur.ActiveRun]; hasMember {
			seen[cur.ActiveRun] = true
			extra = append(extra, cur.ActiveRun)
		}
	}

	slices.SortFunc(runs, func(a, b api.RunSummary) int {
		return cmp.Or(a.Created.Compare(b.Created), cmp.Compare(a.ID, b.ID))
	})
	fetchRun := func(id model.RunID) (*api.RunView, error) {
		cli := s.api
		if b, ok := cur.RunMembers[id]; ok && b.ID != "" {
			cli = s.api.WithMember(b.ID, b.ClientID)
		}
		return cli.Run(ctx, id, 0, 0)
	}

	out := make([]*api.RunView, 0, len(runs)+len(extra))
	for _, r := range runs {
		if v := s.view(r.ID); v != nil && v.Run.Seq == r.Seq && v.Run.Status == model.StatusClosed {
			out = append(out, v)
			continue
		}
		v, err := fetchRun(r.ID)
		var ae *api.Error
		if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
			continue // pruned since it was listed
		}
		if err != nil {
			return nil, err
		}
		s.setView(v)
		out = append(out, v)
	}
	for _, id := range extra {
		v, err := fetchRun(id)
		var ae *api.Error
		if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
			continue // pruned or gone; mutating calls surface a clear error
		}
		if err != nil {
			return nil, err
		}
		s.setView(v)
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b *api.RunView) int {
		return cmp.Or(a.Run.Created.Compare(b.Run.Created), cmp.Compare(a.Run.ID, b.Run.ID))
	})
	return out, nil
}

// refresh brings the session's run views up to date and returns them, oldest
// run first. Outside a git checkout, it succeeds whenever the directory session
// already has scratch runs, and otherwise returns noRepo().
func (s *Session) refresh(ctx context.Context) ([]*api.RunView, error) {
	views, err := s.refreshAllowEmpty(ctx)
	if err != nil {
		return nil, err
	}
	if s.attempt == nil && s.root == "" && s.byDir && len(views) == 0 {
		return nil, s.hints.noRepo()
	}
	return views, nil
}

func (s *Session) view(id model.RunID) *api.RunView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.views[id]
}

func (s *Session) setView(v *api.RunView) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.views[v.Run.ID]; old == nil || old.Version <= v.Version || old.Run.Seq < v.Run.Seq {
		s.views[v.Run.ID] = v
	}
}

// visible reports whether the session shows a task: every agent to the Lead,
// only its own descendants to an attempt.
func (s *Session) visible(v *api.RunView, id model.TaskID) bool {
	if s.attempt == nil {
		return true
	}
	return slices.Contains(v.Run.Descendants(s.attempt.task), id)
}

// isPeer reports whether id is a symmetric peer of the calling attempt (active
// or finished) so read-only sibling inspection works even after a peer settles.
func (s *Session) isPeer(v *api.RunView, id model.TaskID) bool {
	if s.attempt == nil || id == s.attempt.task {
		return false
	}
	for _, p := range v.Run.EligiblePeers(s.attempt.task, false) {
		if p.Spec.ID == id {
			return true
		}
	}
	return false
}

// inspectable reports whether Inspect may read id: any visible agent plus
// symmetric sibling peers in attempt mode (kept separate from visible so
// mutations, history, and status stay strictly descendant-scoped).
func (s *Session) inspectable(v *api.RunView, id model.TaskID) bool {
	return s.visible(v, id) || s.isPeer(v, id)
}

// own reports whether an agent is one the session started itself.
func (s *Session) own(t *model.Task) bool {
	if s.attempt == nil {
		return t.Spec.Parent == ""
	}
	return t.Spec.Parent == s.attempt.task
}

// agents projects every visible agent of views, oldest run first.
func (s *Session) agents(ctx context.Context, views []*api.RunView) []Agent {
	s.fetchAnswers(ctx, views)
	answers := s.answerTexts()
	var out []Agent
	now := s.now()
	for _, v := range views {
		op := s.readOpContext(v, nil)
		for _, ag := range project(v, answers, op.actor, s.checkoutID, now, s.hints) {
			if s.visible(v, model.TaskID(ag.ID)) {
				out = append(out, ag)
			}
		}
	}
	return out
}

// Agents lists every agent of the session, oldest first.
func (s *Session) Agents(ctx context.Context) ([]Agent, error) {
	views, err := s.refresh(ctx)
	if err != nil {
		return nil, s.serverErr(err)
	}
	return s.agents(ctx, views), nil
}

// AgentsInRun lists every agent of one run explicitly, read-only: the run
// resolves across sessions like every other explicit --run read (any run the
// operator's token can read), works outside a git checkout, and its view is
// never cached in the session. It fetches the named run DIRECTLY, without
// refreshing the session's other run views first, so `status --watch --run A`
// polling run A is never blocked by a failing unrelated run.
func (s *Session) AgentsInRun(ctx context.Context, runID model.RunID) ([]Agent, error) {
	v, err := s.findRunReadOnly(ctx, nil, runID)
	if err != nil {
		return nil, err
	}
	return s.agents(ctx, []*api.RunView{v}), nil
}

// ownsRun reports whether the session owns or participates in v's run: the
// same session, explicitly joined, or holding a member binding. An unjoined
// run in the same repository or an already-cached view is NOT proof of
// ownership: a formerly-joined or unjoined run stays read-local to whoever
// follows it now, so callers must never refresh its cache.
func (s *Session) ownsRun(v *model.Run) bool {
	cur := s.loadSessionCursors()
	_, hasMember := cur.RunMembers[v.ID]
	return v.Spec.Session == s.id || cur.JoinedRun == v.ID || hasMember
}

// found is an agent located in the session's runs.
type found struct {
	view *api.RunView
	task *model.Task
}

// lookup finds a visible agent by bare id or qualified "<run>/<task>" id in
// fresh views.
func (s *Session) lookup(ctx context.Context, id string) (found, []*api.RunView, error) {
	return s.lookupWith(ctx, id, s.visible)
}

// lookupReadOnly is lookup for read-only calls (inspect, follow). It resolves
// bare and qualified ids in the session's runs like lookup, but a qualified
// "<run>/<task>" id whose run is not one of the session's runs is resolved
// read-only via findRunReadOnly, so a Lead can read an agent of any run its
// token can read. Mutating commands must keep using lookup: a cross-session
// run stays refused there unless joined.
func (s *Session) lookupReadOnly(ctx context.Context, id string, filter func(*api.RunView, model.TaskID) bool) (found, []*api.RunView, error) {
	refresh := s.refresh
	if strings.Contains(id, "/") {
		// An explicit <run>/<task> id reads even outside a git checkout.
		refresh = s.refreshAllowEmpty
	}
	views, err := refresh(ctx)
	if err != nil {
		return found{}, nil, s.serverErr(err)
	}
	if runPart, _, ok := strings.Cut(id, "/"); ok {
		rid := model.RunID(runPart)
		if !slices.ContainsFunc(views, func(v *api.RunView) bool { return v.Run.ID == rid }) {
			v, err := s.findRunReadOnly(ctx, views, rid)
			if err != nil {
				if s.attempt != nil {
					return found{}, views, err // an attempt may not read another run, plainly
				}
				if !errors.Is(err, errNoSuchRun) {
					return found{}, views, err // keep auth/transport refusals, not "unknown agent"
				}
				// A Lead asking for a run that does not exist: let locateErr
				// report the agent as unknown to the session.
			} else {
				views = append(views, v)
			}
		}
	}
	f, err := s.locateErr(views, id, filter)
	if err != nil {
		return found{}, views, err
	}
	return f, views, nil
}

// lookupWith finds an agent satisfying filter by bare id or qualified
// "<run>/<task>" id in fresh views.
func (s *Session) lookupWith(ctx context.Context, id string, filter func(*api.RunView, model.TaskID) bool) (found, []*api.RunView, error) {
	views, err := s.refresh(ctx)
	if err != nil {
		return found{}, nil, s.serverErr(err)
	}
	f, err := s.locateErr(views, id, filter)
	if err != nil {
		return found{}, views, err
	}
	return f, views, nil
}

// locateErr finds an agent by bare task id or qualified "<run>/<task>" id.
// For bare ids: an explicitly joined run takes precedence over other open runs,
// and open runs take precedence over closed runs; multiple matches within the
// winning tier return an explicit ambiguity error.
func (s *Session) locateErr(views []*api.RunView, id string, visible func(*api.RunView, model.TaskID) bool) (found, error) {
	if runPart, taskPart, ok := strings.Cut(id, "/"); ok {
		rid := model.RunID(runPart)
		tid := model.TaskID(taskPart)
		for _, v := range views {
			if v.Run.ID == rid {
				if t := v.Run.Tasks[tid]; t != nil && t.Spec.Kind == model.KindAgent && visible(v, tid) {
					return found{view: v, task: t}, nil
				}
				break
			}
		}
		return found{}, s.unknown(id, views)
	}
	tid := model.TaskID(id)
	var joinedRun model.RunID
	if s.attempt == nil {
		joinedRun = s.loadSessionCursors().JoinedRun
	}
	if joinedRun != "" {
		for _, v := range views {
			if v.Run.ID == joinedRun {
				if t := v.Run.Tasks[tid]; t != nil && t.Spec.Kind == model.KindAgent && visible(v, tid) {
					return found{view: v, task: t}, nil
				}
				break
			}
		}
	}
	var openMatches, closedMatches []found
	for _, v := range views {
		if t := v.Run.Tasks[tid]; t != nil && t.Spec.Kind == model.KindAgent && visible(v, tid) {
			f := found{view: v, task: t}
			if v.Run.Status == model.StatusOpen {
				openMatches = append(openMatches, f)
			} else {
				closedMatches = append(closedMatches, f)
			}
		}
	}
	switch {
	case len(openMatches) == 1:
		return openMatches[0], nil
	case len(openMatches) > 1:
		return found{}, ambiguousErr(id, openMatches)
	case len(closedMatches) == 1:
		return closedMatches[0], nil
	case len(closedMatches) > 1:
		return found{}, ambiguousErr(id, closedMatches)
	default:
		return found{}, s.unknown(id, views)
	}
}

func ambiguousErr(id string, matches []found) error {
	qualified := make([]string, len(matches))
	for i, m := range matches {
		qualified[i] = string(m.view.Run.ID) + "/" + string(m.task.Spec.ID)
	}
	return fmt.Errorf("agent id %q is ambiguous across runs; address it as one of %s", id, strings.Join(qualified, ", "))
}

// ErrUnknownAgent is wrapped by every error saying that an id names no agent
// of the session, so callers can tell a wrong id from an unreachable server.
var ErrUnknownAgent = errors.New("unknown agent")

// unknownAgent is an error wrapping ErrUnknownAgent with a message for people.
type unknownAgent struct{ msg string }

func (e *unknownAgent) Error() string { return e.msg }
func (e *unknownAgent) Unwrap() error { return ErrUnknownAgent }

func unknownf(format string, args ...any) error {
	return &unknownAgent{msg: fmt.Sprintf(format, args...)}
}

// unknown says that id names no agent, and which ids exist.
func (s *Session) unknown(id string, views []*api.RunView) error {
	var ids []string
	for _, v := range views {
		for _, tid := range v.Run.Order {
			if t := v.Run.Tasks[tid]; t.Spec.Kind == model.KindAgent && s.visible(v, tid) {
				ids = append(ids, string(tid))
			}
		}
	}
	if len(ids) == 0 {
		return unknownf("no agent %q: this session has no agents yet; start one with %s", id, s.hints.spawn())
	}
	if len(ids) > 12 {
		ids = append([]string{"…"}, ids[len(ids)-12:]...)
	}
	return unknownf("no agent %q in this session; %s: %s", id, s.hints.list(), strings.Join(ids, ", "))
}

// agentOf projects one found agent.
func (s *Session) agentOf(ctx context.Context, f found) Agent {
	s.fetchAnswers(ctx, []*api.RunView{f.view})
	answers := s.answerTexts()
	op := s.readOpContext(f.view, nil)
	return projectAgent(f.view, f.task, answers, op.actor, s.checkoutID, s.now(), s.hints)
}

// answerTexts copies the answer cache, so projection reads it unlocked.
func (s *Session) answerTexts() map[model.Digest]answerSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.answers)
}

// fetchAnswers reads the start of every answer the views name and the
// session has not read yet. A failed read leaves Summary empty; the result
// view shows the error.
func (s *Session) fetchAnswers(ctx context.Context, views []*api.RunView) {
	var want []model.Digest
	s.mu.Lock()
	for _, v := range views {
		for _, t := range v.Run.Tasks {
			if t.Spec.Kind != model.KindAgent {
				continue
			}
			if a := v.Run.Deciding(t); a != nil && a.Result != nil && a.Result.Result != "" {
				if _, ok := s.answers[a.Result.Result]; !ok {
					want = append(want, a.Result.Result)
				}
			}
		}
	}
	s.mu.Unlock()
	for _, d := range want {
		text, more, total, err := s.artifactSized(ctx, d, 64<<10)
		if err != nil {
			continue
		}
		s.mu.Lock()
		s.answers[d] = summarize(text, more, total)
		s.mu.Unlock()
	}
}

// artifact reads up to limit bytes of an artifact (limit 0: all of it) and
// whether there was more.
func (s *Session) artifact(ctx context.Context, d model.Digest, limit int) (string, bool, error) {
	text, more, _, err := s.artifactSized(ctx, d, limit)
	return text, more, err
}

// artifactSized reads up to limit bytes of an artifact, returning whether more
// bytes existed and the artifact's total byte size (-1 if unknown).
func (s *Session) artifactSized(ctx context.Context, d model.Digest, limit int) (string, bool, int64, error) {
	body, total, err := s.api.GetArtifactSized(ctx, d)
	if err != nil {
		return "", false, 0, err
	}
	defer body.Close()
	var r io.Reader = body
	if limit > 0 {
		r = io.LimitReader(body, int64(limit)+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return "", false, 0, err
	}
	if limit > 0 && len(data) > limit {
		return string(data[:limit]), true, total, nil
	}
	if total < 0 {
		total = int64(len(data))
	}
	return string(data), false, total, nil
}

// serverErr adds what to do to an error talking to the server.
func (s *Session) serverErr(err error) error {
	if errors.Is(err, errNoRepo) {
		return err
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		if ae.Code == api.CodeUnauthorized {
			return fmt.Errorf("%w: the token does not match the server's; check [client] token_file", err)
		}
		return err
	}
	if s.attempt != nil {
		return fmt.Errorf("the swarm socket does not answer: %w", err)
	}
	return fmt.Errorf("talking to the swarm server: %w", err)
}
