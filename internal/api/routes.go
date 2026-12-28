package api

import (
	"fmt"
	"net/url"
	"strings"
)

// Route is one endpoint. Path uses net/http.ServeMux wildcards; the server
// registers Pattern() and reads the wildcards by the names below, the client
// fills them with Expand.
type Route struct {
	Method string
	Path   string
}

// Pattern is the route as a ServeMux pattern, e.g. "POST /v1/nodes/{node}/poll".
func (r Route) Pattern() string { return r.Method + " " + r.Path }

// Expand fills the path's wildcards in order, escaping each value. It panics
// on a wrong number of values: that is a bug at the call site, not input.
func (r Route) Expand(values ...string) string {
	var b strings.Builder
	rest := r.Path
	for _, v := range values {
		i := strings.IndexByte(rest, '{')
		j := strings.IndexByte(rest, '}')
		if i < 0 || j < i {
			panic(fmt.Sprintf("api: %s takes fewer than %d values", r.Path, len(values)))
		}
		b.WriteString(rest[:i])
		b.WriteString(url.PathEscape(v))
		rest = rest[j+1:]
	}
	if strings.IndexByte(rest, '{') >= 0 {
		panic(fmt.Sprintf("api: %s takes more than %d values", r.Path, len(values)))
	}
	b.WriteString(rest)
	return b.String()
}

// Path wildcard names, as in r.PathValue(...).
const (
	WildNode    = "node"
	WildAttempt = "attempt"
	WildLog     = "name"
	WildSHA     = "sha"
	WildRun     = "run"
	WildTask    = "task"
	WildMember  = "member"
	WildLease   = "lease"
)

// Query parameters. Long-polls take `wait` in whole seconds; the server may
// answer earlier.
const (
	ParamWait    = "wait"
	ParamAfter   = "after"
	ParamOffset  = "offset"
	ParamSession = "session"
	ParamStatus  = "status"
	ParamRepoKey = "repo_key"
	ParamWant    = "want"
	ParamCommit  = "commit"
	ParamHave    = "have" // repeated
	ParamRepo    = "repo"
	ParamSince   = "since"
	ParamRun     = "run"
	ParamDays    = "days"
	ParamOS      = "os"
	ParamArch    = "arch"
	ParamAttempt = "attempt"
)

var (
	RouteHealth           = Route{"GET", "/v1/health"}        // no auth
	RouteShutdown         = Route{"POST", "/v1/shutdown"}     // the server exits; only for calls from its own machine
	RouteBinary           = Route{"GET", "/v1/binary"}        // the server's own executable (or cached ?os=&arch=), for joining/updating
	RouteJoinTicketCreate = Route{"POST", "/v1/join-tickets"} // admin/local: mint short-lived enrollment ticket
	RouteJoin             = Route{"POST", "/v1/join"}         // join-ticket auth: exchange ticket for scoped node token
	RouteUITicketCreate   = Route{"POST", "/v1/ui-tickets"}   // admin/local: mint short-lived single-use dashboard ticket

	// Nodes.
	RouteNodeRegister = Route{"POST", "/v1/nodes/{node}/register"} // NodeInfo → RegisterResponse
	RouteNodePoll     = Route{"POST", "/v1/nodes/{node}/poll"}     // PollRequest → PollResponse; long-polls for PollRequest.WaitSeconds
	RouteNodes        = Route{"GET", "/v1/nodes"}                  // → []NodeView
	RouteNodeDrain    = Route{"POST", "/v1/nodes/{node}/drain"}    // DrainRequest
	RouteNodeLeave    = Route{"POST", "/v1/nodes/{node}/leave"}    // the server forgets the node and revokes its node token
	RouteNodeRevoke   = Route{"POST", "/v1/nodes/{node}/revoke"}   // admin/local: revoke a node's scoped token and forget it

	// Attempts. Logs are raw bytes addressed by offset; both directions
	// answer with HeaderLogSize.
	RouteRecords         = Route{"POST", "/v1/attempts/{attempt}/records"}   // RecordsRequest → RecordsResponse
	RouteAttemptLiveDiff = Route{"POST", "/v1/attempts/{attempt}/live-diff"} // LiveDiffSubmission → empty
	RouteLogPut          = Route{"PUT", "/v1/attempts/{attempt}/logs/{name}"}
	RouteLogGet          = Route{"GET", "/v1/attempts/{attempt}/logs/{name}"} // ?offset&wait

	// Artifacts: raw bytes named by their SHA-256, which the server verifies.
	RouteArtifactPut  = Route{"PUT", "/v1/artifacts/{sha}"}
	RouteArtifactGet  = Route{"GET", "/v1/artifacts/{sha}"}
	RouteArtifactHead = Route{"HEAD", "/v1/artifacts/{sha}"}

	// Git objects.
	RouteGitHave     = Route{"POST", "/v1/git/have"}    // HaveRequest → HaveResponse: which of these the server holds
	RouteGitAncestry = Route{"GET", "/v1/git/ancestry"} // ?commit → HaveResponse: the commit and its nearest ancestors
	RouteBundlePut   = Route{"POST", "/v1/git/bundle"}  // raw bundle
	RouteBundleGet   = Route{"GET", "/v1/git/bundle"}   // ?want&have... → raw bundle

	// Runs.
	RouteResolveWorker = Route{"POST", "/v1/worker/resolve"}     // WorkerRequest → WorkerChoice
	RouteRunCreate     = Route{"POST", "/v1/runs"}               // CreateRunRequest → CreateRunResponse
	RouteRuns          = Route{"GET", "/v1/runs"}                // ?session → []RunSummary
	RouteRun           = Route{"GET", "/v1/runs/{run}"}          // ?after&wait → RunView with Version > after
	RouteRunEvents     = Route{"GET", "/v1/runs/{run}/events"}   // ?after&wait → EventsResponse
	RouteRunTitle      = Route{"POST", "/v1/runs/{run}/title"}   // opportunistic display label, no body
	RouteRunSummary    = Route{"POST", "/v1/runs/{run}/summary"} // sourced observation, no body
	RouteRunClose      = Route{"POST", "/v1/runs/{run}/close"}   // CloseRunRequest → SeqResponse
	RouteMemberJoin    = Route{"POST", "/v1/runs/{run}/members"}
	RouteMemberLeave   = Route{"POST", "/v1/runs/{run}/members/{member}/leave"}
	RouteStats         = Route{"GET", "/v1/stats"}          // ?repo&since → StatsResponse
	RouteEconomics     = Route{"GET", "/v1/economics"}      // ?run&repo_key → EconomicsResponse
	RouteInsights      = Route{"GET", "/v1/insights"}       // ?days → InsightsResponse
	RouteInsightsAck   = Route{"POST", "/v1/insights/ack"}  // AckAlertsRequest → AckAlertsResponse
	RouteConfigReload  = Route{"POST", "/v1/config/reload"} // → ConfigReloadResponse

	// Tasks.
	RouteTasks         = Route{"POST", "/v1/runs/{run}/tasks"}                  // DeclareRequest → DeclareResponse
	RouteTaskUpdate    = Route{"POST", "/v1/runs/{run}/tasks/{task}/update"}    // UpdateTaskRequest → SeqResponse
	RouteTaskAccept    = Route{"POST", "/v1/runs/{run}/tasks/{task}/accept"}    // AcceptTaskRequest → SeqResponse
	RouteTaskCancel    = Route{"POST", "/v1/runs/{run}/tasks/{task}/cancel"}    // CancelRequest → SeqResponse
	RouteTaskInterrupt = Route{"POST", "/v1/runs/{run}/tasks/{task}/interrupt"} // → InterruptResponse
	RouteTaskLiveDiff  = Route{"GET", "/v1/runs/{run}/tasks/{task}/live-diff"}  // ?attempt → LiveDiffResponse
	RouteTaskRetry     = Route{"POST", "/v1/runs/{run}/tasks/{task}/retry"}     // RetryRequest → SeqResponse

	// Actions.
	RouteMessages = Route{"POST", "/v1/runs/{run}/messages"} // MessageRequest → MessageResponse
	RouteApplied  = Route{"POST", "/v1/runs/{run}/applied"}  // AppliedRequest → SeqResponse

	// Fleet reservations (leases).
	RouteLeaseAcquire = Route{"POST", "/v1/leases"}               // AcquireLeaseRequest → Lease
	RouteLeases       = Route{"GET", "/v1/leases"}                // → []Lease
	RouteLeaseRenew   = Route{"POST", "/v1/leases/{lease}/renew"} // RenewLeaseRequest → Lease
	RouteLeaseBind    = Route{"POST", "/v1/leases/{lease}/bind"}  // BindLeaseRequest → Lease
	RouteLeaseRelease = Route{"DELETE", "/v1/leases/{lease}"}     // → 204/empty
)

// Routes lists every route, so the server can check it serves them all.
var Routes = []Route{
	RouteHealth, RouteShutdown, RouteBinary, RouteJoinTicketCreate, RouteJoin, RouteUITicketCreate,
	RouteNodeRegister, RouteNodePoll, RouteNodes, RouteNodeDrain, RouteNodeLeave, RouteNodeRevoke,
	RouteRecords, RouteAttemptLiveDiff, RouteLogPut, RouteLogGet,
	RouteArtifactPut, RouteArtifactGet, RouteArtifactHead,
	RouteGitHave, RouteGitAncestry, RouteBundlePut, RouteBundleGet,
	RouteResolveWorker, RouteRunCreate, RouteRuns, RouteRun, RouteRunEvents, RouteRunTitle, RouteRunSummary, RouteRunClose,
	RouteMemberJoin, RouteMemberLeave, RouteStats, RouteEconomics, RouteInsights, RouteInsightsAck, RouteConfigReload,
	RouteTasks, RouteTaskUpdate, RouteTaskAccept, RouteTaskCancel, RouteTaskInterrupt, RouteTaskLiveDiff, RouteTaskRetry,
	RouteMessages, RouteApplied,
	RouteLeaseAcquire, RouteLeases, RouteLeaseRenew, RouteLeaseBind, RouteLeaseRelease,
}
