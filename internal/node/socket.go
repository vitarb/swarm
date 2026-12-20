package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/scrub"
)

// maxScrubMessageBytes bounds how much of a proxied POST .../messages body
// the node buffers to scrub secrets before forwarding.
const (
	maxScrubMessageBytes = 1 << 20
	maxDeclareBodyBytes  = 16 << 20 // matches server/httpapi maxJSONBody
)

// socketServer is the attempt's API socket (sock/agent.sock, /run/swarm in
// the sandbox): the server's API as the attempt, with the node's token and
// the attempt's identity added on the way through.
type socketServer struct {
	srv *http.Server
}

// localPrefix is reserved for operations the node itself will answer.
const localPrefix = "/local/"

// serveSocket starts serving the socket unless it already is. A socket that
// cannot be created costs the worker its API, not the attempt.
func (a *attempt) serveSocket() {
	if a.asg.Task.Kind != model.KindAgent {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sock != nil {
		return
	}
	path := a.dir.SocketFile()
	os.Remove(path) // left by an agent that did not stop cleanly
	l, err := api.ListenUnix(path)
	if err != nil {
		a.log.Warn("the attempt's API socket is not available", "path", path, "err", err)
		return
	}
	srv := &http.Server{Handler: a.proxy(), ReadHeaderTimeout: 30 * time.Second}
	go srv.Serve(l)
	a.sock = &socketServer{srv: srv}
}

func (a *attempt) closeSocket() {
	a.mu.Lock()
	s := a.sock
	a.sock = nil
	a.mu.Unlock()
	if s != nil {
		s.srv.Close()
	}
}

// messageScrubber builds a Scrubber loaded with the attempt's projected
// credential secrets so outbound messages never leak them into the event log.
func (a *attempt) messageScrubber() *scrub.Scrubber {
	sc := &scrub.Scrubber{}
	var job spool.Job
	if spool.ReadJSON(a.dir.Job(), &job) == nil {
		for _, v := range job.Secrets {
			sc.Register(v, "credential")
		}
	}
	return sc
}

func (a *attempt) proxy() http.Handler {
	n := a.n
	sc := a.messageScrubber()
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(n.upstream)
			pr.Out.Header.Set("Authorization", "Bearer "+n.o.Token)
			pr.Out.Header.Set(api.HeaderAttempt, string(a.id))
			pr.Out.Header.Del(api.HeaderMember)
			pr.Out.Header.Del(api.HeaderClient)
		},
		Transport:     n.transport,
		FlushInterval: -1, // event streams and long-polls pass through unbuffered
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			apiError(w, http.StatusBadGateway, api.CodeInternal, "node "+string(n.id)+": the server is unreachable: "+err.Error())
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, localPrefix) {
			if r.URL.Path == PullPath && r.Method == http.MethodPost {
				a.servePull(w, r)
				return
			}
			apiError(w, http.StatusNotFound, api.CodeNotFound, "no node operation "+r.Method+" "+r.URL.Path)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages") {
			if err := scrubMessageRequest(r, sc); err != nil {
				apiError(w, http.StatusBadRequest, api.CodeInvalid, err.Error())
				return
			}
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tasks") {
			if status, code, msg := a.attachChildBase(r); status != 0 {
				apiError(w, status, code, msg)
				return
			}
		}
		if wait, _ := strconv.Atoi(r.URL.Query().Get(api.ParamWait)); wait > 0 {
			a.setWaiting(1)
			defer a.setWaiting(-1)
		}
		rp.ServeHTTP(w, r)
	})
}

// scrubMessageRequest redacts secrets from an outbound POST .../messages body
// in place before the reverse proxy forwards it to the server.
func scrubMessageRequest(r *http.Request, sc *scrub.Scrubber) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxScrubMessageBytes+1))
	r.Body.Close()
	if err != nil {
		return err
	}
	if len(raw) > maxScrubMessageBytes {
		return fmt.Errorf("a message can be at most %d KiB; put longer text in a file under /publish", maxScrubMessageBytes>>10)
	}
	rewritten := raw
	var payload map[string]any
	if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &payload) == nil {
		if body, ok := payload["body"].(string); ok && body != "" {
			if clean := sc.Scrub(body); clean != body {
				payload["body"] = clean
				if b, err := json.Marshal(payload); err == nil {
					rewritten = b
				}
			}
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(rewritten))
	r.ContentLength = int64(len(rewritten))
	r.TransferEncoding = nil
	r.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
	return nil
}

// attachChildBase snapshots the parent attempt's current /workspace onto any
// newly declared child agent that omitted --from, so child helpers and
// verifiers see the parent's merged inputs and in-progress edits instead of
// the run's empty base tree.
func (a *attempt) attachChildBase(r *http.Request) (status int, code, msg string) {
	if r.Body == nil {
		return 0, "", ""
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxDeclareBodyBytes+1))
	r.Body.Close()
	if err != nil {
		return http.StatusBadRequest, api.CodeInvalid, "reading task declaration: " + err.Error()
	}
	if len(raw) > maxDeclareBodyBytes {
		return http.StatusRequestEntityTooLarge, api.CodeInvalid, fmt.Sprintf("task declaration exceeds %d MiB", maxDeclareBodyBytes>>20)
	}
	restore := func(b []byte) {
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		r.TransferEncoding = nil
		r.Header.Set("Content-Length", strconv.Itoa(len(b)))
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		restore(raw)
		return 0, "", ""
	}
	var req api.DeclareRequest
	if json.Unmarshal(raw, &req) != nil || len(req.Tasks) == 0 {
		restore(raw)
		return 0, "", ""
	}
	needsBase := false
	for _, tr := range req.Tasks {
		if tr.Base != nil {
			return http.StatusBadRequest, api.CodeInvalid, "tasks declared by an agent cannot specify base directly"
		}
		if (tr.Kind == "" || tr.Kind == model.KindAgent) && len(tr.From) == 0 {
			needsBase = true
		}
	}
	if !needsBase {
		restore(raw)
		return 0, "", ""
	}
	snap, status, code, err := a.snapshotWorkspace(r.Context())
	if err != nil {
		return status, code, "snapshotting parent workspace: " + err.Error()
	}
	if snap != nil {
		for i := range req.Tasks {
			tr := &req.Tasks[i]
			if (tr.Kind == "" || tr.Kind == model.KindAgent) && len(tr.From) == 0 {
				b := *snap
				tr.Base = &b
			}
		}
		if b, err := json.Marshal(req); err == nil {
			raw = b
		}
	}
	restore(raw)
	return 0, "", ""
}

// snapshotWorkspace captures the parent attempt's live /workspace into a git
// commit in the server's object store so child tasks can branch from it.
// Returns nil when the workspace is identical to the unmodified run base.
func (a *attempt) snapshotWorkspace(ctx context.Context) (*model.Base, int, string, error) {
	a.pullMu.Lock()
	defer a.pullMu.Unlock()
	a.mu.Lock()
	stage := a.st.Stage
	start := a.st.Start
	ws := repo.Workspace{Dir: a.dir.Work(), Start: start, Excludes: a.st.Excludes, Pulled: a.st.pulledCommits()}
	a.mu.Unlock()
	if stage != api.StageRunning || start == "" {
		return nil, http.StatusServiceUnavailable, api.CodeInternal, fmt.Errorf("parent workspace is still starting (%s); retry shortly", stage)
	}
	snap, err := a.n.objects.SnapshotWorkspace(ctx, ws)
	if err != nil {
		return nil, http.StatusInternalServerError, api.CodeInternal, err
	}
	if snap.Tree == a.asg.Base.Tree && len(a.asg.From) == 0 && a.asg.Task.Base == nil {
		// Workspace has zero changes beyond the run's original base; leave Base nil.
		return nil, 0, "", nil
	}
	if err := api.Retry(ctx, func(ctx context.Context) error {
		return a.n.objects.Push(ctx, a.n.client, snap.Commit)
	}); err != nil {
		if snap.Commit != start {
			_ = a.n.objects.Release(context.WithoutCancel(ctx), snap.Commit)
		}
		return nil, http.StatusInternalServerError, api.CodeInternal, err
	}
	return &model.Base{Tree: snap.Tree, Commit: snap.Commit, Head: a.asg.Base.Head, Dirty: true}, 0, "", nil
}

// setWaiting counts long-polls in flight; the attempt reports waiting while
// there is one, and the server hears of each change at once.
func (a *attempt) setWaiting(delta int) {
	a.mu.Lock()
	before := a.waiting > 0
	a.waiting += delta
	now := time.Now()
	if a.waiting > 0 || before {
		a.lastWait = now
	}
	changed := before != (a.waiting > 0)
	a.mu.Unlock()
	if changed {
		// The last wait ended. Give the parent its model back before it
		// sends another request, without waiting for a round trip.
		if before {
			a.n.mu.Lock()
			if slot := a.n.inference; slot != nil && a.n.attempts[a.id] == a && a.usesSummaryModelLocked() {
				slot.cancel()
			}
			a.n.mu.Unlock()
		}
		a.n.kick()
	}
}

func apiError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(api.Error{Code: code, Message: msg})
}
