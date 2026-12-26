package api

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// Typed calls, one per JSON route, in the order of routes.go. Transfers of
// raw bytes are in transfer.go.

// fetch makes a JSON call and returns its decoded answer, or nil on error.
func fetch[T any](ctx context.Context, c *Client, route Route, path string, q url.Values, wait time.Duration, in any) (*T, error) {
	var out T
	if err := c.call(ctx, route, path, q, wait, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Health(ctx context.Context) (*Health, error) {
	return fetch[Health](ctx, c, RouteHealth, RouteHealth.Expand(), nil, 0, nil)
}

// Shutdown asks the server to exit, as SIGTERM would. It answers before it
// goes; Health.PID says which process to watch for.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.call(ctx, RouteShutdown, RouteShutdown.Expand(), nil, 0, nil, nil)
}

// ---- Nodes ----

func (c *Client) Register(ctx context.Context, node model.NodeID, info NodeInfo) (*RegisterResponse, error) {
	return fetch[RegisterResponse](ctx, c, RouteNodeRegister, RouteNodeRegister.Expand(string(node)), nil, 0, info)
}

// Poll long-polls for up to req.WaitSeconds.
func (c *Client) Poll(ctx context.Context, node model.NodeID, req PollRequest) (*PollResponse, error) {
	wait := time.Duration(req.WaitSeconds) * time.Second
	return fetch[PollResponse](ctx, c, RouteNodePoll, RouteNodePoll.Expand(string(node)), nil, wait, req)
}

func (c *Client) Nodes(ctx context.Context) ([]NodeView, error) {
	var out []NodeView
	if err := c.call(ctx, RouteNodes, RouteNodes.Expand(), nil, 0, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) Drain(ctx context.Context, node model.NodeID, req DrainRequest) error {
	return c.call(ctx, RouteNodeDrain, RouteNodeDrain.Expand(string(node)), nil, 0, req, nil)
}

// Leave makes the server forget the node.
func (c *Client) Leave(ctx context.Context, node model.NodeID) error {
	return c.call(ctx, RouteNodeLeave, RouteNodeLeave.Expand(string(node)), nil, 0, nil, nil)
}

// LeaveIdle detaches node only if it holds zero active attempts on the server
// (atomically verified under the engine lock).
func (c *Client) LeaveIdle(ctx context.Context, node model.NodeID) error {
	return c.call(ctx, RouteNodeLeave, RouteNodeLeave.Expand(string(node)), url.Values{"idle": {"1"}}, 0, nil, nil)
}

// CreateJoinTicket mints a short-lived enrollment ticket for adding remote nodes.
func (c *Client) CreateJoinTicket(ctx context.Context, req JoinTicketRequest) (*JoinTicketResponse, error) {
	return fetch[JoinTicketResponse](ctx, c, RouteJoinTicketCreate, RouteJoinTicketCreate.Expand(), nil, 0, req)
}

// CreateUITicket mints a short-lived, single-use dashboard sign-in ticket.
func (c *Client) CreateUITicket(ctx context.Context) (*UITicketResponse, error) {
	return fetch[UITicketResponse](ctx, c, RouteUITicketCreate, RouteUITicketCreate.Expand(), nil, 0, nil)
}

// Join exchanges the client's bearer join ticket for a scoped per-node token.
func (c *Client) Join(ctx context.Context, req JoinRequest) (*JoinResponse, error) {
	return fetch[JoinResponse](ctx, c, RouteJoin, RouteJoin.Expand(), nil, 0, req)
}

// RevokeNode invalidates a node's scoped bearer token and removes its record.
func (c *Client) RevokeNode(ctx context.Context, node model.NodeID) error {
	return c.call(ctx, RouteNodeRevoke, RouteNodeRevoke.Expand(string(node)), nil, 0, nil, nil)
}

// ---- Attempts ----

func (c *Client) Records(ctx context.Context, attempt model.AttemptID, req RecordsRequest) (*RecordsResponse, error) {
	return fetch[RecordsResponse](ctx, c, RouteRecords, RouteRecords.Expand(string(attempt)), nil, 0, req)
}

func (c *Client) SubmitLiveDiff(ctx context.Context, attempt model.AttemptID, req LiveDiffSubmission) error {
	return c.call(ctx, RouteAttemptLiveDiff, RouteAttemptLiveDiff.Expand(string(attempt)), nil, 0, req, nil)
}

// ---- Git objects ----

func (c *Client) GitHave(ctx context.Context, commits []model.GitHash) ([]model.GitHash, error) {
	out, err := fetch[HaveResponse](ctx, c, RouteGitHave, RouteGitHave.Expand(), nil, 0, HaveRequest{Commits: commits})
	if err != nil {
		return nil, err
	}
	return out.Have, nil
}

// GitAncestry lists a commit the server holds and its nearest ancestors,
// newest first, so a fetcher can say which of them it already has.
func (c *Client) GitAncestry(ctx context.Context, commit model.GitHash) ([]model.GitHash, error) {
	out, err := fetch[HaveResponse](ctx, c, RouteGitAncestry, RouteGitAncestry.Expand(), url.Values{ParamCommit: {string(commit)}}, 0, nil)
	if err != nil {
		return nil, err
	}
	return out.Have, nil
}

// ---- Runs ----

func (c *Client) ResolveWorker(ctx context.Context, req WorkerRequest) (*WorkerChoice, error) {
	return fetch[WorkerChoice](ctx, c, RouteResolveWorker, RouteResolveWorker.Expand(), nil, 0, req)
}

func (c *Client) CreateRun(ctx context.Context, req CreateRunRequest) (*CreateRunResponse, error) {
	return fetch[CreateRunResponse](ctx, c, RouteRunCreate, RouteRunCreate.Expand(), nil, 0, req)
}

// RunsFilter restricts GET /v1/runs. Empty fields match any value.
type RunsFilter struct {
	Session string
	Status  model.RunStatus
	RepoKey string
}

// Runs lists runs; an empty session lists every run.
func (c *Client) Runs(ctx context.Context, session string) ([]RunSummary, error) {
	return c.RunsFiltered(ctx, RunsFilter{Session: session})
}

// RunsFiltered lists runs matching all non-empty fields in f.
func (c *Client) RunsFiltered(ctx context.Context, f RunsFilter) ([]RunSummary, error) {
	q := url.Values{}
	if f.Session != "" {
		q.Set(ParamSession, f.Session)
	}
	if f.Status != "" {
		q.Set(ParamStatus, string(f.Status))
	}
	if f.RepoKey != "" {
		q.Set(ParamRepoKey, f.RepoKey)
	}
	var out []RunSummary
	if err := c.call(ctx, RouteRuns, RouteRuns.Expand(), q, 0, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Run returns the run's view once its version is above after, waiting up to
// wait for that; the server may answer earlier with the current view.
func (c *Client) Run(ctx context.Context, run model.RunID, after uint64, wait time.Duration) (*RunView, error) {
	q := url.Values{ParamAfter: {strconv.FormatUint(after, 10)}}
	waitParam(q, wait)
	return fetch[RunView](ctx, c, RouteRun, RouteRun.Expand(string(run)), q, wait, nil)
}

// Events returns the run's events with seq above after, waiting up to wait
// for the first one.
func (c *Client) Events(ctx context.Context, run model.RunID, after uint64, wait time.Duration) (*EventsResponse, error) {
	q := url.Values{ParamAfter: {strconv.FormatUint(after, 10)}}
	waitParam(q, wait)
	return fetch[EventsResponse](ctx, c, RouteRunEvents, RouteRunEvents.Expand(string(run)), q, wait, nil)
}

// RequestSummary asks for an observation if spare inference is available.
// The normal run watch delivers any result. The request never waits for it.
func (c *Client) RequestSummary(ctx context.Context, run model.RunID) error {
	return c.call(ctx, RouteRunSummary, RouteRunSummary.Expand(string(run)), nil, 0, nil, nil)
}

// RequestTitle asks for a short run label if spare inference is available.
func (c *Client) RequestTitle(ctx context.Context, run model.RunID) error {
	return c.call(ctx, RouteRunTitle, RouteRunTitle.Expand(string(run)), nil, 0, nil, nil)
}

func (c *Client) CloseRun(ctx context.Context, run model.RunID, req CloseRunRequest) (uint64, error) {
	var out SeqResponse
	err := c.call(ctx, RouteRunClose, RouteRunClose.Expand(string(run)), nil, 0, req, &out)
	return out.Seq, err
}

func (c *Client) JoinMember(ctx context.Context, run model.RunID, req JoinMemberRequest) (*MemberResponse, error) {
	return fetch[MemberResponse](ctx, c, RouteMemberJoin, RouteMemberJoin.Expand(string(run)), nil, 0, req)
}

func (c *Client) LeaveMember(ctx context.Context, run model.RunID, member string, req LeaveMemberRequest) (uint64, error) {
	var out SeqResponse
	err := c.call(ctx, RouteMemberLeave, RouteMemberLeave.Expand(string(run), member), nil, 0, req, &out)
	return out.Seq, err
}

func (c *Client) Stats(ctx context.Context, repo string, since time.Time) (*StatsResponse, error) {
	return c.StatsFiltered(ctx, repo, "", since)
}

func (c *Client) StatsFiltered(ctx context.Context, repo, run string, since time.Time) (*StatsResponse, error) {
	q := url.Values{}
	if repo != "" {
		q.Set(ParamRepo, repo)
	}
	if run != "" {
		q.Set(ParamRun, run)
	}
	if !since.IsZero() {
		q.Set(ParamSince, since.UTC().Format(time.RFC3339))
	}
	return fetch[StatsResponse](ctx, c, RouteStats, RouteStats.Expand(), q, 0, nil)
}

func (c *Client) Economics(ctx context.Context, run model.RunID, repoKey string) (*EconomicsResponse, error) {
	q := url.Values{}
	if run != "" {
		q.Set(ParamRun, string(run))
	}
	if repoKey != "" {
		q.Set(ParamRepoKey, repoKey)
	}
	return fetch[EconomicsResponse](ctx, c, RouteEconomics, RouteEconomics.Expand(), q, 0, nil)
}

func (c *Client) ReloadConfig(ctx context.Context) (*ConfigReloadResponse, error) {
	return fetch[ConfigReloadResponse](ctx, c, RouteConfigReload, RouteConfigReload.Expand(), nil, 0, nil)
}

func (c *Client) Insights(ctx context.Context, days int) (*InsightsResponse, error) {
	q := url.Values{}
	if days > 0 {
		q.Set(ParamDays, strconv.Itoa(days))
	}
	return fetch[InsightsResponse](ctx, c, RouteInsights, RouteInsights.Expand(), q, 0, nil)
}

func (c *Client) AckAlerts(ctx context.Context, req AckAlertsRequest) (*AckAlertsResponse, error) {
	return fetch[AckAlertsResponse](ctx, c, RouteInsightsAck, RouteInsightsAck.Expand(), nil, 0, req)
}

// ---- Tasks ----

func (c *Client) Declare(ctx context.Context, run model.RunID, req DeclareRequest) (*DeclareResponse, error) {
	return fetch[DeclareResponse](ctx, c, RouteTasks, RouteTasks.Expand(string(run)), nil, 0, req)
}

func (c *Client) UpdateTask(ctx context.Context, run model.RunID, task model.TaskID, req UpdateTaskRequest) (uint64, error) {
	var out SeqResponse
	err := c.call(ctx, RouteTaskUpdate, RouteTaskUpdate.Expand(string(run), string(task)), nil, 0, req, &out)
	return out.Seq, err
}

func (c *Client) AcceptTask(ctx context.Context, run model.RunID, task model.TaskID, req AcceptTaskRequest) (uint64, error) {
	var out SeqResponse
	err := c.call(ctx, RouteTaskAccept, RouteTaskAccept.Expand(string(run), string(task)), nil, 0, req, &out)
	return out.Seq, err
}

func (c *Client) CancelTask(ctx context.Context, run model.RunID, task model.TaskID, req CancelRequest) (uint64, error) {
	var out SeqResponse
	err := c.call(ctx, RouteTaskCancel, RouteTaskCancel.Expand(string(run), string(task)), nil, 0, req, &out)
	return out.Seq, err
}

func (c *Client) InterruptTask(ctx context.Context, run model.RunID, task model.TaskID) (*InterruptResponse, error) {
	return fetch[InterruptResponse](ctx, c, RouteTaskInterrupt, RouteTaskInterrupt.Expand(string(run), string(task)), nil, 0, nil)
}

func (c *Client) LiveDiff(ctx context.Context, run model.RunID, task model.TaskID, attempt int) (*LiveDiffResponse, error) {
	var q url.Values
	if attempt > 0 {
		q = url.Values{ParamAttempt: {strconv.Itoa(attempt)}}
	}
	return fetch[LiveDiffResponse](ctx, c, RouteTaskLiveDiff, RouteTaskLiveDiff.Expand(string(run), string(task)), q, 25*time.Second, nil)
}

func (c *Client) RetryTask(ctx context.Context, run model.RunID, task model.TaskID, req RetryRequest) (uint64, error) {
	var out SeqResponse
	err := c.call(ctx, RouteTaskRetry, RouteTaskRetry.Expand(string(run), string(task)), nil, 0, req, &out)
	return out.Seq, err
}

// ---- Actions ----

func (c *Client) PostMessage(ctx context.Context, run model.RunID, req MessageRequest) (*MessageResponse, error) {
	return fetch[MessageResponse](ctx, c, RouteMessages, RouteMessages.Expand(string(run)), nil, 0, req)
}

func (c *Client) Applied(ctx context.Context, run model.RunID, req AppliedRequest) (uint64, error) {
	var out SeqResponse
	err := c.call(ctx, RouteApplied, RouteApplied.Expand(string(run)), nil, 0, req, &out)
	return out.Seq, err
}

// Monitor decodes the operator dashboard into a ui.Page. The destination
// belongs to the interface layer, which already imports api.
func (c *Client) Monitor(ctx context.Context, run model.RunID, after uint64, wait time.Duration, page any) error {
	route := Route{Method: "GET", Path: "/ui/runs/{run}"}
	q := url.Values{ParamAfter: {strconv.FormatUint(after, 10)}}
	waitParam(q, wait)
	return c.call(ctx, route, route.Expand(string(run)), q, wait, nil, page)
}
