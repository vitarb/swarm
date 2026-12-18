package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
)

// PullPath is the node operation behind `swarm pull <id>`: the node holds
// the object store and the workspace, so it does the merge.
const PullPath = localPrefix + "pull"

type PullRequest struct {
	Task model.TaskID `json:"task"`
}

type PullReply struct {
	Task  model.TaskID `json:"task"`
	SHA   model.Digest `json:"sha"`             // the pulled patch
	Paths []string     `json:"paths"`           // written into the workspace
	Again bool         `json:"again,omitempty"` // pulled before: nothing was written this time
}

// pullError is a refused pull on the wire; a conflict lists its paths.
type pullError struct {
	api.Error
	Paths []string `json:"paths,omitempty"`
}

// PullConflictError is a pull refused because the result conflicts with the
// workspace. Nothing was written.
type PullConflictError struct {
	Task  model.TaskID
	Paths []string
}

func (e *PullConflictError) Error() string {
	return fmt.Sprintf("the changes of %s conflict with your workspace in %s; nothing was changed. "+
		"Read them with `swarm inspect %s diff` and merge by hand", e.Task, strings.Join(e.Paths, ", "), e.Task)
}

// pulled is one result merged into the workspace, as state.json keeps it.
type pulled struct {
	model.Pull
	Commit model.GitHash `json:"commit"` // its paths count as tracked when the workspace is captured
	Patch  model.Digest  `json:"patch"`
}

// Pull asks the node behind an attempt's socket to merge task's result into
// the attempt's workspace. A conflict is a *PullConflictError; any other
// refusal an *api.Error that says why.
func Pull(ctx context.Context, socket string, task model.TaskID) (*PullReply, error) {
	_, tr, err := upstream("unix://" + socket)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(PullRequest{Task: task})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://swarm"+PullPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("reaching the node through %s: %w", socket, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var pe pullError
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&pe) != nil || pe.Code == "" {
			return nil, fmt.Errorf("the node answered %s", resp.Status)
		}
		if pe.Code == api.CodeConflict && len(pe.Paths) > 0 {
			return nil, &PullConflictError{Task: task, Paths: pe.Paths}
		}
		return nil, &pe.Error
	}
	var reply PullReply
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return nil, fmt.Errorf("reading the node's answer: %w", err)
	}
	return &reply, nil
}

func (a *attempt) servePull(w http.ResponseWriter, r *http.Request) {
	var req PullRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || !model.ValidName(string(req.Task)) {
		apiError(w, http.StatusBadRequest, api.CodeInvalid, `want {"task": "<agent id>"}`)
		return
	}
	reply, err := a.pull(r.Context(), req.Task)
	var ce *repo.ConflictError
	var ae *api.Error
	switch {
	case errors.As(err, &ce):
		writeJSON(w, http.StatusConflict, pullError{Paths: ce.Paths, Error: api.Error{Code: api.CodeConflict,
			Message: (&PullConflictError{Task: req.Task, Paths: ce.Paths}).Error()}})
	case errors.As(err, &ae):
		apiError(w, api.StatusForCode(ae.Code), ae.Code, ae.Message)
	case err != nil:
		apiError(w, http.StatusInternalServerError, api.CodeInternal, "pulling "+string(req.Task)+": "+err.Error())
	default:
		writeJSON(w, http.StatusOK, reply)
	}
}

// pull merges the result of task, a done descendant, into the workspace:
// 3-way against the run's base, as an apply into the Lead's checkout is, so
// whatever `from` chain the child started from comes along and edits made
// here are kept. It is recorded for the finished record.
func (a *attempt) pull(ctx context.Context, task model.TaskID) (PullReply, error) {
	if a.asg.Task.ReadOnly {
		return PullReply{}, refuse(api.CodeConflict, "this agent's workspace is read-only; cannot pull changes into it")
	}
	// One merge at a time, and none once capture has begun (see capture).
	a.pullMu.Lock()
	defer a.pullMu.Unlock()
	a.mu.Lock()
	stage := a.st.Stage
	ws := repo.Workspace{Dir: a.dir.Work(), Start: a.st.Start, Excludes: a.st.Excludes, Pulled: a.st.pulledCommits()}
	var before *pulled
	for i := range a.st.Pulled {
		if a.st.Pulled[i].Task == task {
			before = &a.st.Pulled[i]
		}
	}
	a.mu.Unlock()
	if stage != api.StageRunning {
		return PullReply{}, refuse(api.CodeConflict, "this agent is %s; a pull is for a running agent", stage)
	}

	// Read through the attempt's own identity, so the server scopes it.
	v, err := a.n.client.WithAttempt(a.id).Run(ctx, a.asg.Run, 0, 0)
	if err != nil {
		return PullReply{}, err
	}
	t := v.Run.Task(task)
	if t == nil || !slices.Contains(v.Run.Descendants(a.asg.Task.ID), task) {
		return PullReply{}, refuse(api.CodeNotFound, "%s is not one of the agents you started", task)
	}
	win := v.Run.Attempt(t.Winner)
	switch {
	case !t.State.Terminal():
		return PullReply{}, refuse(api.CodeConflict, "%s is still %s; `swarm wait %s` waits for it to finish", task, t.State, task)
	case t.State != model.StateDone || win == nil || win.Result == nil:
		return PullReply{}, refuse(api.CodeConflict, "%s is %s, not done; only a done agent's changes can be pulled", task, t.State)
	case win.Result.Patch == nil || win.Result.Patch.Bytes == 0:
		return PullReply{}, refuse(api.CodeConflict, "%s changed nothing, so there is nothing to pull; its answer is in `swarm inspect %s result`", task, task)
	}
	p := win.Result.Patch
	if before != nil && before.Attempt == win.ID {
		return PullReply{Task: task, SHA: before.Patch, Paths: []string{}, Again: true}, nil
	}

	mergeBase := v.Run.EffectiveBase(t).Commit
	for _, c := range []model.GitHash{mergeBase, p.Commit} {
		if err := api.Retry(ctx, func(ctx context.Context) error { return a.n.objects.Fetch(ctx, a.n.client, c) }); err != nil {
			return PullReply{}, fmt.Errorf("fetching the result of %s: %w", task, err)
		}
	}
	if err := a.n.objects.VerifyPatch(ctx, mergeBase, p.Commit, p.Digest); err != nil {
		return PullReply{}, fmt.Errorf("the result of %s does not match its recorded patch, so it was not pulled: %w", task, err)
	}
	// Once the merge starts it finishes, whatever happens to the caller: a
	// workspace half written, or written but not recorded, helps no one.
	ctx = context.WithoutCancel(ctx)
	applied, err := a.n.objects.Pull(ctx, ws, mergeBase, p.Commit)
	if err != nil {
		return PullReply{}, err // a *repo.ConflictError wrote nothing
	}
	a.mu.Lock()
	a.st.Pulled = append(a.st.Pulled, pulled{Pull: model.Pull{Task: task, Attempt: win.ID, Tree: p.Tree}, Commit: p.Commit, Patch: p.Digest})
	a.save()
	a.mu.Unlock()
	a.log.Info("pulled", "task", task, "patch", p.Digest, "paths", len(applied.Paths))
	return PullReply{Task: task, SHA: p.Digest, Paths: append([]string{}, applied.Paths...)}, nil
}

func refuse(code, format string, args ...any) error {
	return &api.Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
