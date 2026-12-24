package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
)

// Page is the payload of GET /ui/runs/{run}: one run as the dashboard draws
// it. Agent states, reasons and activity come from client.Project, so the
// browser and the Lead read the same words; this adds only what drawing a
// timeline and opening an agent's views need.
type Page struct {
	PlacementNodes []model.NodeID   `json:"placement_nodes,omitempty"`
	Groups         []Group          `json:"groups,omitempty"`
	SummaryPending uint64           `json:"summary_pending,omitempty"`
	History        []api.Milestone  `json:"history,omitempty"`
	Waits          []api.Milestone  `json:"waits,omitempty"`
	Run            Head             `json:"run"`
	Agents         []Row            `json:"agents"`                  // org-tree order: each agent followed by its children
	DefaultAgent   string           `json:"default_agent,omitempty"` // selected until the operator picks an agent
	Messages       []Message        `json:"messages,omitempty"`
	Board          []api.BoardEntry `json:"board,omitempty"`           // full Run Blackboard projection with derived validity
	BoardActive    int              `json:"board_active,omitempty"`    // count of active (current/provisional/partial) board entries
	BoardHeadlines []string         `json:"board_headlines,omitempty"` // active board IDs ranked: decisions/warnings newest-first, then findings newest-first
	Attention      []Attention      `json:"attention,omitempty"`
	Version        uint64           `json:"version"` // pass as `after` to wait for the next change
	Now            time.Time        `json:"now"`     // the server's clock, so live bars line up with its times
}

// Member summarizes one active participant on a run for the dashboard and TUI.
type Member struct {
	ID       string   `json:"id"`
	Status   string   `json:"status,omitempty"`
	Primary  bool     `json:"primary,omitempty"`
	Focus    string   `json:"focus,omitempty"`
	Scope    []string `json:"scope,omitempty"`
	Checkout string   `json:"checkout,omitempty"`
	Stale    bool     `json:"stale,omitempty"`
}

// Head describes the run itself.
type Head struct {
	ID        string        `json:"id"`
	Repo      string        `json:"repo,omitempty"`
	RepoKey   string        `json:"repo_key,omitempty"`
	RepoLabel string        `json:"repo_label,omitempty"`
	Session   string        `json:"session,omitempty"`
	Title     string        `json:"title,omitempty"`           // the goal, or the first agent's title
	Generated *api.RunTitle `json:"generated_title,omitempty"` // optional short display title
	Status    string        `json:"status"`
	Primary   string        `json:"primary,omitempty"`
	Members   []Member      `json:"members,omitempty"`
	Created   time.Time     `json:"created"`
	Closed    time.Time     `json:"closed,omitzero"`
	Head      string        `json:"head,omitempty"`  // HEAD of the Lead's checkout when the base was taken
	Dirty     bool          `json:"dirty,omitempty"` // the base had changes beyond HEAD
	Scratch   bool          `json:"scratch,omitempty"`
	Stages    []string      `json:"stages,omitempty"`
	Fault     string        `json:"fault,omitempty"`
	Totals    Totals        `json:"totals"`
}

// Totals add up the run. CPU and memory include check tasks: they are load
// the run put on the nodes.
type Totals struct {
	Agents        map[string]int  `json:"agents"` // by state
	Tokens        int64           `json:"tokens,omitempty"`
	Usage         *api.TokenUsage `json:"usage,omitempty"`
	TokenPartial  bool            `json:"token_partial,omitempty"`
	TokenReported bool            `json:"token_reported,omitempty"`
	CPUSeconds    float64         `json:"cpu_seconds,omitempty"`
	PeakMemoryMiB int             `json:"peak_memory_mib,omitempty"`
}

// Row is one agent. It embeds the Lead's view of it; Attempts and Checks
// shadow the embedded fields of the same JSON name (a count and a shorter
// form), because encoding/json prefers the shallower field.
type Row struct {
	client.Agent
	Depth         int          `json:"depth"` // 0 for the Lead's own agents
	DisplayTrack  string       `json:"display_track,omitempty"`
	Created       time.Time    `json:"created"`
	Cancelled     time.Time    `json:"cancelled,omitzero"`    // ends a bar whose attempt never reported back
	Attempt       string       `json:"attempt,omitempty"`     // the deciding attempt: its logs
	Result        string       `json:"result,omitempty"`      // digest of the final answer
	GatePrompt    string       `json:"gate_prompt,omitempty"` // prompt digest for the proposed revision
	Files         []model.File `json:"files,omitempty"`       // what it published
	CPUSeconds    float64      `json:"cpu_seconds,omitempty"`
	PeakMemoryMiB int          `json:"peak_memory_mib,omitempty"`
	Attempts      []Bar        `json:"attempts"`
	Checks        []CheckRow   `json:"checks,omitempty"`
	Attention     string       `json:"attention,omitempty"` // the most pressing Attention kind, if any
	DisplayState  string       `json:"display_state"`
	Failed        bool         `json:"failed,omitempty"`
	Executing     bool         `json:"executing"`
	Unblocks      int          `json:"unblocks"` // direct agents waiting on only this input
}

// Bar is one attempt on the time axis.
type Bar struct {
	ID           string    `json:"id"`
	N            int       `json:"n"`
	Cause        string    `json:"cause,omitempty"`
	Node         string    `json:"node,omitempty"`
	Created      time.Time `json:"created"`
	Placed       time.Time `json:"placed,omitzero"`
	Started      time.Time `json:"started,omitzero"`
	Finished     time.Time `json:"finished,omitzero"`
	Outcome      string    `json:"outcome,omitempty"`
	Error        string    `json:"error,omitempty"` // failure code
	Lost         bool      `json:"lost,omitempty"`
	LostAt       time.Time `json:"lost_at,omitzero"` // when it was marked lost: a lost attempt may never finish
	Reconnecting bool      `json:"reconnecting,omitempty"`
	Waiting      bool      `json:"waiting,omitempty"` // live: blocked on its children or an answer

	// The deciding attempt already carries these fields on the agent row.
	Harness      string          `json:"harness,omitempty"`
	Tokens       int64           `json:"tokens,omitempty"`
	Model        string          `json:"model,omitempty"`
	Effort       string          `json:"effort,omitempty"`
	Seconds      int             `json:"seconds,omitempty"`
	Turns        int             `json:"turns,omitempty"`
	ToolCalls    int             `json:"tool_calls,omitempty"`
	ToolErrors   int             `json:"tool_errors,omitempty"`
	Usage        *api.TokenUsage `json:"usage,omitempty"`
	TokenPartial bool            `json:"token_partial,omitempty"`
	Phases       []api.PhaseSpan `json:"phases,omitempty"`
}

// CheckRow is a check with where its output is and its timing.
type CheckRow struct {
	client.Check
	Node         string    `json:"node,omitempty"`    // only while executing, independent of the agent's node
	Attempt      string    `json:"attempt,omitempty"` // its `output` log
	Log          string    `json:"log,omitempty"`     // digest of its bounded output, once finished
	Lost         bool      `json:"lost,omitempty"`
	Reconnecting bool      `json:"reconnecting,omitempty"`
	Started      time.Time `json:"started,omitzero"`
	Finished     time.Time `json:"finished,omitzero"`
	LostAt       time.Time `json:"lost_at,omitzero"`
}

// Message is a note, question, answer, or Run Blackboard publication.
type Message struct {
	ID         string    `json:"id"`
	Time       time.Time `json:"time"`
	From       string    `json:"from"`
	To         string    `json:"to"`
	Recipients []string  `json:"recipients,omitempty"`
	Kind       string    `json:"kind"`
	ReplyTo    string    `json:"reply_to,omitempty"`
	Attempt    string    `json:"attempt,omitempty"`
	Track      string    `json:"track,omitempty"`
	Supersedes string    `json:"supersedes,omitempty"`
	Validity   string    `json:"validity,omitempty"`
	Body       string    `json:"body,omitempty"`
}

// Attention kinds, most pressing first.
const (
	AttnFault     = "fault"             // the reconciler stopped on this run
	AttnQuestion  = model.AttnQuestion  // an agent waits for the Lead's answer
	AttnGate      = model.AttnGate      // a held gate has all inputs ready and awaits release
	AttnFailed    = model.AttnFailed    // a Lead's agent ended without a result, or can never start
	AttnCheck     = model.AttnCheck     // a Lead's agent has a patch nobody applied, and a required check failed
	AttnUnapplied = model.AttnUnapplied // a Lead's agent has a checked patch nobody applied yet
)

// Attention is one thing that needs a human or the Lead.
type Attention struct {
	Kind      string `json:"kind"`
	Agent     string `json:"agent,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Check     string `json:"check,omitempty"`
	Text      string `json:"text"` // one line
}

// Project turns a run view into the dashboard's payload. It is pure.
func Project(v *api.RunView, now time.Time) Page {
	run := v.Run
	agents := client.Project(v, now)
	rows := make([]Row, 0, len(agents))
	for _, ag := range treeOrder(agents) {
		r := row(v, *ag)
		r.Seconds = int(r.Elapsed(now) / time.Second)
		rows = append(rows, r)
	}
	p := Page{SummaryPending: v.SummaryPending, History: v.History, Waits: v.Waits, Agents: rows, Version: v.Version, Now: now}
	assignDisplayTracks(run, p.Agents)
	p.Run = Head{
		ID: string(run.ID), Repo: run.Spec.Repo, RepoKey: run.Spec.RepoKey, RepoLabel: api.RepoDisplayLabel(run.Spec.Repo, run.Spec.RepoKey),
		Session: run.Spec.Session, Status: string(run.Status),
		Primary: run.Primary, Members: runMembers(v, now),
		Created: run.Created, Head: string(run.Base.Head), Dirty: run.Base.Dirty,
		Scratch: run.Spec.Workspace.Scratch, Stages: runStages(run),
		Fault: v.Fault, Title: firstLine(run.Spec.Goal), Generated: v.Title,
	}
	if run.Closed != nil {
		p.Run.Closed = run.Closed.Time
	}
	if p.Run.Title == "" && len(agents) > 0 {
		p.Run.Title = agents[0].Title
	}
	p.Run.Totals = totals(v, rows)
	boardEntries := run.BoardEntries()
	validityByID := make(map[string]model.BoardValidity, len(boardEntries))
	for _, be := range boardEntries {
		validityByID[be.ID] = be.Validity
		p.Board = append(p.Board, api.BoardEntry{
			Run:          run.ID,
			Seq:          be.Seq,
			ID:           be.ID,
			Time:         be.Time,
			From:         be.From,
			Attempt:      be.Attempt,
			Kind:         be.Kind,
			Track:        be.Track,
			Body:         be.Body,
			Validity:     be.Validity,
			Supersedes:   be.Supersedes,
			SupersededBy: be.SupersededBy,
			ChangeSeq:    be.ChangeSeq,
		})
	}
	p.BoardActive, p.BoardHeadlines = rankBoardHeadlines(p.Board)
	for _, m := range run.Messages {
		p.Messages = append(p.Messages, Message{
			ID: m.ID, Time: m.Time, From: m.From, To: m.To,
			Recipients: m.Recipients, Kind: string(m.Kind), ReplyTo: m.ReplyTo,
			Attempt: string(m.Attempt), Track: m.Track, Supersedes: m.Supersedes,
			Validity: string(validityByID[m.ID]), Body: m.Body,
		})
	}
	p.Attention = attention(v, p.Agents)
	projectStatus(run, p.Agents)
	p.Groups = groupRows(p.Agents)
	if i := p.DefaultIndex(); i >= 0 {
		p.DefaultAgent = p.Agents[i].ID
	}
	return p
}

// rankBoardHeadlines computes the shared Board headline ordering consumed by
// both Web UI and TUI: active decisions and warnings newest-first, followed by
// active findings newest-first.
func rankBoardHeadlines(entries []api.BoardEntry) (active int, ids []string) {
	if len(entries) == 0 {
		return 0, nil
	}
	var high, findings []string
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if !e.Active() {
			continue
		}
		active++
		if e.Kind == model.MsgDecision || e.Kind == model.MsgWarning {
			high = append(high, e.ID)
		} else {
			findings = append(findings, e.ID)
		}
	}
	ids = append(high, findings...)
	return active, ids
}

// BoardHeadlineEntries returns up to limit ranked active BoardEntry items in
// the shared headline order (decisions & warnings newest-first, then findings).
func (p *Page) BoardHeadlineEntries(limit int) []api.BoardEntry {
	if p == nil || len(p.Board) == 0 {
		return nil
	}
	byID := make(map[string]api.BoardEntry, len(p.Board))
	for _, e := range p.Board {
		byID[e.ID] = e
	}
	ids := p.BoardHeadlines
	if len(ids) == 0 {
		_, ids = rankBoardHeadlines(p.Board)
	}
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	out := make([]api.BoardEntry, 0, len(ids))
	for _, id := range ids {
		if e, ok := byID[id]; ok {
			out = append(out, e)
		}
	}
	return out
}

func row(v *api.RunView, ag client.Agent) Row {
	run := v.Run
	t := run.Tasks[model.TaskID(ag.ID)]
	ag.Published = nil // Row.Files already carries full published file metadata
	r := Row{Agent: ag, Depth: t.Depth - 1, Created: t.Declared,
		Attempts: make([]Bar, 0, len(t.Attempts))} // a list even before the first attempt
	if ag.ReadyGate {
		r.GatePrompt = string(t.Spec.Prompt)
	}
	if t.Cancelled != nil {
		r.Cancelled = t.Cancelled.Time
	}
	for _, a := range t.Attempts {
		r.Attempts = append(r.Attempts, bar(v, t, a))
	}
	if a := run.Deciding(t); a != nil {
		r.Attempt = string(a.ID)
		if res := a.Result; res != nil {
			r.Result, r.Files = string(res.Result), res.Published
			r.CPUSeconds, r.PeakMemoryMiB = res.Metrics.CPUSeconds, res.Metrics.PeakMemoryMiB
		} else if l, ok := v.Live[a.ID]; ok {
			r.CPUSeconds, r.PeakMemoryMiB = l.Progress.CPUSeconds, l.Progress.PeakMemoryMiB
		}
	}
	for _, c := range ag.Checks {
		cr := CheckRow{Check: c}
		if ct := run.CheckTask(c.Name, t.Spec.ID); ct != nil {
			if a := run.Deciding(ct); a != nil {
				cr.Started, cr.Finished = a.Started, a.Finished
				if !ct.State.Terminal() {
					if a.Lost != nil {
						cr.Lost, cr.LostAt = true, a.Lost.Time
					} else if v.Live[a.ID].Stale {
						cr.Reconnecting = true
					}
				}
				if a.Node != "" {
					cr.Attempt = string(a.ID)
					if (ct.State == model.StatePlaced || ct.State == model.StateRunning) && a.Lost == nil && !v.Live[a.ID].Waiting && !v.Live[a.ID].Stale {
						cr.Node = string(a.Node)
					}
					if a.Result != nil && a.Result.Check != nil {
						cr.Log = string(a.Result.Check.Log)
					}
				}
			}
		}
		r.Checks = append(r.Checks, cr)
	}
	return r
}

func bar(v *api.RunView, t *model.Task, a *model.Attempt) Bar {
	b := Bar{ID: string(a.ID), N: a.N, Cause: a.Cause, Node: string(a.Node), Created: a.Created,
		Placed: a.Placed, Started: a.Started, Finished: a.Finished}
	if a != v.Run.Deciding(t) {
		spec := t.SpecAt(a.SpecRev)
		b.Harness, b.Model, b.Effort = spec.Harness, a.ResolvedModel(spec), spec.Effort
		live := v.Live[a.ID]
		if u, partial, reported := api.AttemptUsage(spec.Harness, a, live); reported {
			b.Usage, b.TokenPartial, b.Tokens = &u, partial, u.Total()
		}
		if a.Result != nil {
			m := a.Result.Metrics
			b.Seconds = int(m.DurationMS / 1000)
			b.Turns, b.ToolCalls, b.ToolErrors = m.Turns, m.ToolCalls, m.ToolErrors
		} else {
			p := live.Progress
			b.Turns, b.ToolCalls, b.ToolErrors = p.Turns, p.ToolCalls, p.ToolErrors
		}
	}
	if a.Lost != nil {
		b.Lost, b.LostAt = true, a.Lost.Time
	}
	if res := a.Result; res != nil {
		b.Outcome = string(res.Outcome)
		if res.Error != nil {
			b.Error = res.Error.Code
		}
	}
	if a.Active() {
		if l, ok := v.Live[a.ID]; ok {
			if a.Lost == nil && l.Stale {
				b.Reconnecting = true
			} else if a.Lost == nil {
				b.Waiting = l.Waiting
			}
			if b.Node == "" {
				b.Node = string(l.Node)
			}
		}
		if a == t.Current() && a.Lost == nil && !b.Reconnecting && api.ClassifyActive(v.Run, t, v.Live) == api.ActivityWaiting {
			b.Waiting = true
		}
	}
	if spans := clipPhaseSpans(v.Phases[a.ID], a); len(spans) > 0 {
		b.Phases = spans
	}
	return b
}

func clipPhaseSpans(raw []api.PhaseSpan, a *model.Attempt) []api.PhaseSpan {
	if len(raw) == 0 || a.Started.IsZero() {
		return nil
	}
	end := a.Finished
	if end.IsZero() && a.Lost != nil {
		end = a.Lost.Time
	}
	out := make([]api.PhaseSpan, 0, len(raw))
	for _, s := range raw {
		start, stop := s.Start, s.End
		if start.Before(a.Started) {
			start = a.Started
		}
		if !end.IsZero() {
			if !start.Before(end) {
				continue
			}
			if stop.IsZero() || stop.After(end) {
				stop = end
			}
		}
		if !stop.IsZero() && !stop.After(start) {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Phase == s.Phase {
			out[n-1].End = stop
			continue
		}
		out = append(out, api.PhaseSpan{Phase: s.Phase, Start: start, End: stop})
	}
	return out
}

// treeOrder puts each agent right after its parent (and the parent's earlier
// children), keeping declaration order among siblings. An agent whose parent
// is not an agent row starts a tree of its own.
// Order pointers before materializing the rows so even a large run needs
// just one array of rows.
func treeOrder(agents []client.Agent) []*client.Agent {
	known := make(map[string]bool, len(agents))
	for i := range agents {
		known[agents[i].ID] = true
	}
	byParent := map[string][]*client.Agent{}
	for i := range agents {
		a := &agents[i]
		if a.Parent != "" && known[a.Parent] {
			byParent[a.Parent] = append(byParent[a.Parent], a)
		}
	}
	out := make([]*client.Agent, 0, len(agents))
	var walk func(*client.Agent)
	walk = func(a *client.Agent) {
		out = append(out, a)
		for _, c := range byParent[a.ID] {
			walk(c)
		}
	}
	for i := range agents {
		a := &agents[i]
		if a.Parent == "" || !known[a.Parent] {
			walk(a)
		}
	}
	return out
}

// assignDisplayTracks sets each row's DisplayTrack from its top-level
// organizational ancestor's Track (falling back to the row's own Track), so
// depth-2/3 descendants stay visually grouped with their parent's track
// without mutating stored TaskSpec.Track or Hydra peer eligibility.
func assignDisplayTracks(run *model.Run, rows []Row) {
	if run == nil {
		return
	}
	for i := range rows {
		t := run.Tasks[model.TaskID(rows[i].ID)]
		if t == nil {
			rows[i].DisplayTrack = rows[i].Track
			continue
		}
		anc := t
		for steps := 0; anc.Spec.Parent != "" && steps < len(run.Tasks); steps++ {
			p := run.Tasks[anc.Spec.Parent]
			if p == nil {
				break
			}
			anc = p
		}
		if anc.Spec.Track != "" {
			rows[i].DisplayTrack = anc.Spec.Track
		} else {
			rows[i].DisplayTrack = rows[i].Track
		}
	}
}

func totals(v *api.RunView, rows []Row) Totals {
	tt := Totals{Agents: map[string]int{}}
	u, partial, reported := api.RunUsage(v.Run, v.Live)
	tt.Tokens, tt.TokenPartial, tt.TokenReported = u.Total(), partial, reported
	if u.NonZero() {
		tt.Usage = &u
	}
	for _, r := range rows {
		tt.Agents[r.State]++
	}
	for _, id := range v.Run.Order {
		for _, a := range v.Run.Tasks[id].Attempts {
			var cpu float64
			var peak int
			if a.Result != nil {
				cpu, peak = a.Result.Metrics.CPUSeconds, a.Result.Metrics.PeakMemoryMiB
			} else if l, ok := v.Live[a.ID]; ok {
				cpu, peak = l.Progress.CPUSeconds, l.Progress.PeakMemoryMiB
			}
			tt.CPUSeconds += cpu
			tt.PeakMemoryMiB = max(tt.PeakMemoryMiB, peak)
		}
	}
	return tt
}

// Add the same explanation as the agent row and mark its first action.
func attention(v *api.RunView, rows []Row) []Attention {
	var out []Attention
	if v.Fault != "" {
		out = append(out, Attention{Kind: AttnFault, Text: firstLine(v.Fault)})
	}
	items := v.Run.LeadAttention()
	if len(items) == 0 {
		return out
	}
	agents := make(map[model.TaskID]*Row, len(rows))
	for i := range rows {
		agents[model.TaskID(rows[i].ID)] = &rows[i]
	}
	for _, item := range items {
		r := agents[item.Agent]
		if r.Attention == "" {
			r.Attention = item.Kind
		}
		a := Attention{Kind: item.Kind, Agent: r.ID, Check: item.Check, Text: r.Why}
		switch item.Kind {
		case AttnQuestion:
			a.MessageID, a.Text = item.Question.ID, firstLine(item.Question.Body)
		case AttnGate:
			action := "proposed"
			if r.LastAuthor != r.By {
				action = "edited"
			}
			a.Text = fmt.Sprintf("Gate · %s by %s · rev %d", action, r.LastAuthor, r.SpecRev)
		case AttnUnapplied:
			a.Text = "patch not applied"
		}
		out = append(out, a)
	}
	return out
}

func runMembers(v *api.RunView, now time.Time) []Member {
	active := v.Run.ActiveMembers()
	if len(active) == 0 {
		return nil
	}
	const staleAfter = 15 * time.Minute
	out := make([]Member, 0, len(active))
	for _, m := range active {
		seen := v.MemberSeen[m.ID]
		if seen.IsZero() {
			seen = m.Updated
		}
		stale := !seen.IsZero() && now.Sub(seen) > staleAfter
		out = append(out, Member{
			ID:       m.ID,
			Status:   string(m.Status),
			Primary:  v.Run.Primary == m.ID,
			Focus:    m.Focus,
			Scope:    append([]string(nil), m.Scope...),
			Checkout: m.Checkout,
			Stale:    stale,
		})
	}
	return out
}

func runStages(run *model.Run) []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range run.Order {
		t := run.Tasks[id]
		if t.Spec.Kind != model.KindAgent || t.Spec.Stage == "" || seen[t.Spec.Stage] {
			continue
		}
		seen[t.Spec.Stage] = true
		out = append(out, t.Spec.Stage)
	}
	return out
}
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}
