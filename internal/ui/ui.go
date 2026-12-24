// Package ui is the dashboard: one self-contained page and two JSON routes
// that project runs for it. It is an interface like the CLI: everything it
// shows comes through the API client, and agent states come from
// client.Project so a browser and a Lead read the same words. Optional
// display requests never change a run or its agents.
package ui

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// maxWait caps a long-poll of /ui/runs/{run}, below the API client's own
// timeout and the usual proxy idle limits.
const maxWait = 25 * time.Second

type Options struct {
	Version string           // shown in the page footer
	Now     func() time.Time // nil = time.Now
}

// Card is one run in the rail.
type Card struct {
	Generated     *api.RunTitle           `json:"generated_title,omitempty"`
	ID            string                  `json:"id"`
	Repo          string                  `json:"repo,omitempty"`
	RepoKey       string                  `json:"repo_key,omitempty"`
	RepoLabel     string                  `json:"repo_label,omitempty"`
	Session       string                  `json:"session,omitempty"`
	Title         string                  `json:"title,omitempty"`
	Status        string                  `json:"status"`
	Created       time.Time               `json:"created"`
	Updated       time.Time               `json:"updated"`
	Agents        map[model.TaskState]int `json:"agents"`
	AgentCount    int                     `json:"agent_count"`
	Executing     int                     `json:"executing"`
	Activity      string                  `json:"activity"`
	Tokens        int64                   `json:"tokens,omitempty"`
	Usage         *api.TokenUsage         `json:"usage,omitempty"`
	TokenPartial  bool                    `json:"token_partial,omitempty"`
	TokenReported bool                    `json:"token_reported,omitempty"`
	Active        bool                    `json:"active"`                   // open, and some agent has not settled
	Attention     int                     `json:"attention"`                // items in the run's attention strip
	AttentionKind string                  `json:"attention_kind,omitempty"` // highest priority
}

// CardOf converts a RunSummary into a dashboard rail Card.
func CardOf(s api.RunSummary) Card {
	activity := [...]string{api.RunActive: "running", api.RunChecking: "checking", api.RunWaiting: "waiting", api.RunQueued: "queued", api.RunIdle: "idle", api.RunClosed: "closed"}
	priority := s.Priority()
	c := Card{
		ID: string(s.ID), Repo: s.Repo, RepoKey: s.RepoKey, RepoLabel: api.RepoDisplayLabel(s.Repo, s.RepoKey),
		Session: s.Session, Title: firstLine(s.Goal), Generated: s.Title,
		Created: s.Created, Updated: s.Updated, Status: string(s.Status), Activity: activity[priority], Active: priority >= api.RunQueued,
		Agents: s.AgentStates, AgentCount: s.Agents, Executing: s.ExecutingAgents(),
		Tokens: s.Tokens, Usage: s.Usage, TokenPartial: s.TokenPartial, TokenReported: s.TokenReported,
		Attention: s.Attention, AttentionKind: s.AttentionKind,
	}
	if priority == api.RunWaiting && s.Lost > 0 {
		c.Activity = "lost"
	}
	return c
}

type handler struct {
	mu      sync.Mutex
	watches map[model.RunID]*watch
	c       *api.Client
	o       Options
	page    []byte
	csp     string
}

// Handler serves the dashboard. The server puts it behind its own access
// check; c is a client for that same server.
func Handler(c *api.Client, o Options) http.Handler {
	if o.Now == nil {
		o.Now = time.Now
	}
	page, csp := assemble(o.Version)
	h := &handler{watches: make(map[model.RunID]*watch), c: c, o: o, page: page, csp: csp}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.index)
	mux.HandleFunc("GET /ui/runs", h.runs)
	mux.HandleFunc("GET /ui/runs/{run}", h.run)
	return mux
}

func (h *handler) index(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Content-Type", "text/html; charset=utf-8")
	hd.Set("Content-Security-Policy", h.csp)
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Referrer-Policy", "no-referrer")
	w.Write(h.page)
}

func (h *handler) runs(w http.ResponseWriter, r *http.Request) {
	sums, err := h.c.Runs(r.Context(), "")
	if err != nil {
		fail(w, err)
		return
	}
	cards := make([]Card, 0, len(sums))
	slices.SortFunc(sums, api.CompareActivity)
	var ids []api.RepoIdentity
	for _, s := range sums {
		if s.Agents > 0 && (s.Repo != "" || s.RepoKey != "" || s.Scratch) {
			ids = append(ids, api.RepoIdentityOf(s.Repo, s.RepoKey, s.Scratch))
		}
	}
	labels := api.DisambiguateRepoLabels(ids)
	for _, s := range sums {
		// A refused initial spawn can leave an empty run until cleanup.
		if s.Agents > 0 {
			c := CardOf(s)
			if s.Repo != "" || s.RepoKey != "" || s.Scratch {
				if lbl := labels[api.RepoIdentityOf(s.Repo, s.RepoKey, s.Scratch)]; lbl != "" {
					c.RepoLabel = lbl
				}
			}
			cards = append(cards, c)
		}
	}
	reply(w, cards)
}

func (h *handler) run(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("run")
	if !model.ValidName(id) {
		fail(w, &api.Error{Code: api.CodeInvalid, Message: "run id " + strconv.Quote(id) + " is not a valid name"})
		return
	}
	q := r.URL.Query()
	after, err1 := uintQuery(q.Get(api.ParamAfter))
	wait, err2 := uintQuery(q.Get(api.ParamWait))
	if err := errors.Join(err1, err2); err != nil {
		fail(w, &api.Error{Code: api.CodeInvalid, Message: err.Error()})
		return
	}
	v, err := h.nextFrame(r.Context(), model.RunID(id), after, time.Duration(min(wait, uint64(maxWait/time.Second)))*time.Second)
	if err != nil {
		if r.Context().Err() != nil {
			return // the browser went away
		}
		fail(w, err)
		return
	}
	v.write(w, r)
}

func uintQuery(s string) (uint64, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, errors.New("want a whole number, got " + strconv.Quote(s))
	}
	return n, nil
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

// fail answers with the API's error shape, so the page reads one format.
func fail(w http.ResponseWriter, err error) {
	var ae *api.Error
	if !errors.As(err, &ae) {
		ae = &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(api.StatusForCode(ae.Code))
	json.NewEncoder(w).Encode(ae)
}
