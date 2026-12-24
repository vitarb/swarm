package client

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// summaryLen bounds Agent.Summary, in characters.
const summaryLen = 2500

// answerSummary is the cached summary of one result artifact.
type answerSummary struct {
	text       string
	truncated  bool
	totalBytes int64
}

// Project is a run's agents as the Lead sees them, in declaration order, for
// anything that shows a run without being a session: the dashboard uses it,
// so a browser and a Lead read the same states and reasons. Summaries are
// left empty; they need the answers fetched.
func Project(v *api.RunView, now time.Time) []Agent {
	return project(v, nil, model.AddrLead, "", now, HintsCLI)
}

// project turns a run view into the run's agents, in declaration order. It
// is pure: answers holds the start of each fetched answer by digest, me is
// whose questions count (the Lead member, "lead", or the calling attempt's
// task), checkoutID identifies the caller's checkout for applied_here, now
// dates agents still running, h writes the next steps. Check tasks appear
// only as Checks of the agent they check.
func project(v *api.RunView, answers map[model.Digest]answerSummary, me, checkoutID string, now time.Time, h Hints) []Agent {
	run := v.Run
	n := run.AgentTasks()
	if n == 0 {
		return nil
	}
	out := make([]Agent, 0, n)
	for _, id := range run.Order {
		t := run.Tasks[id]
		if t.Spec.Kind != model.KindAgent {
			continue
		}
		out = append(out, projectAgent(v, t, answers, me, checkoutID, now, h))
	}
	return out
}

func projectAgent(v *api.RunView, t *model.Task, answers map[model.Digest]answerSummary, me, checkoutID string, now time.Time, h Hints) Agent {
	run := v.Run
	applied := t.Applied || len(t.AppliedIn) > 0
	appliedHere := false
	if checkoutID != "" {
		appliedHere = t.AppliedInCheckout(checkoutID)
	} else {
		appliedHere = applied
	}
	readyGate := run.ReadyGate(t)
	var proposedBy string
	if readyGate && t.By != "" && run.Primary != "" && t.By != run.PrimaryAddr() {
		proposedBy = t.By
	}
	ag := Agent{
		ID:          string(t.Spec.ID),
		Run:         string(run.ID),
		Title:       t.Spec.Title,
		Role:        t.Spec.Role,
		Stage:       t.Spec.Stage,
		Track:       t.Spec.Track,
		By:          t.By,
		ProposedBy:  proposedBy,
		Hold:        t.Spec.Hold,
		ReadyGate:   readyGate,
		Accepted:    t.Accepted != nil,
		SpecRev:     t.SpecRev,
		Harness:     t.Spec.Harness,
		Model:       t.Spec.Model,
		Models:      slices.Clone(t.Spec.Models),
		Effort:      t.Spec.Effort,
		ReadOnly:    t.Spec.ReadOnly,
		Parent:      string(t.Spec.Parent),
		State:       string(t.State),
		Applied:     applied,
		AppliedHere: appliedHere,
	}
	if ag.Hold {
		ag.LastAuthor = t.LastAuthor()
	}
	if len(t.AppliedIn) > 0 {
		ag.AppliedIn = make([]ApplyReceiptInfo, len(t.AppliedIn))
		for i, rc := range t.AppliedIn {
			ag.AppliedIn[i] = ApplyReceiptInfo{
				Checkout: rc.Checkout,
				By:       rc.By,
				Attempt:  string(rc.Attempt),
				Time:     rc.Time,
			}
		}
	}
	if t.Accepted != nil {
		ag.AcceptedReason = t.Accepted.Reason
	}
	if !run.Spec.Workspace.Scratch && t.Spec.Base != nil && t.Spec.Base.Commit != "" {
		ag.EffectiveBase = shortCommit(t.Spec.Base.Commit)
	}
	for _, f := range t.Spec.From {
		ag.From = append(ag.From, string(f))
	}
	for _, r := range t.Spec.Ref {
		ag.Ref = append(ag.Ref, string(r))
	}
	for _, r := range t.Spec.OptionalRef {
		ag.OptionalRef = append(ag.OptionalRef, string(r))
	}
	if n := len(t.Attempts); n > 1 {
		ag.Attempts = n
	}
	a := run.Deciding(t)
	if t.State == model.StateDone {
		ag.Checks = checksOf(v, t)
	}
	ag.Settled = settledTask(run, t, ag.Checks)
	for _, att := range t.Attempts {
		if att.Active() && att.Lost == nil {
			ag.HasActiveAttempts = true
			break
		}
	}
	ag.Why = why(v, t, a, ag.Checks, h)
	if t.State.Terminal() && t.State != model.StateDone && t.Cancelled == nil && t.Accepted == nil {
		_, ag.RetryBlocked = run.CanRetry(t)
	}

	if a != nil {
		ag.Node = string(a.Node)
		if reason := v.Placements[a.ID]; reason != "" {
			ag.PlacementReason = reason
		}
		if a.Model != "" && a.Model != t.Spec.Model {
			ag.ResolvedModel = a.Model
		}
		for _, d := range a.Demoted {
			ag.Demoted = append(ag.Demoted, string(d))
		}
		if a.Result != nil {
			ag.Seconds = int(a.Result.Metrics.DurationMS / 1000)
			if a.HasPatch() {
				p := a.Result.Patch
				ag.Patch = &Patch{
					SHA:        string(p.Digest),
					Files:      p.Files,
					Insertions: p.Insertions,
					Deletions:  p.Deletions,
					Paths:      slices.Clone(p.Paths),
				}
				if t.State.Terminal() && !appliedHere && len(a.From) > 0 {
					ag.Includes = builtOn(run, t, checkoutID)
				}
			}
			if len(a.Result.Published) > 0 {
				ag.Published = make([]string, len(a.Result.Published))
				for i, f := range a.Result.Published {
					ag.Published[i] = f.Path
				}
			}
			if a.Result.Result != "" {
				if ans, ok := answers[a.Result.Result]; ok {
					ag.Summary = formatSummary(ans, ag.ID, h)
				}
			}
		} else if !a.Started.IsZero() {
			ag.Seconds = int(now.Sub(a.Started) / time.Second)
		}
		if a.Active() && (t.State == model.StatePlaced || t.State == model.StateRunning) {
			ag.Activity = activity(v, t, a)
			if ag.Activity != nil && ag.Activity.Node != "" {
				ag.Node = ag.Activity.Node
			}
		}
		// Turn, tool and normalized token metrics ride along with whatever the
		// harness reported, independent of the task's state: the result once
		// it is in, live progress while the attempt is active (retaining
		// last-known cumulative metrics even when live presence is stale).
		if a.Result != nil {
			ag.Turns = a.Result.Metrics.Turns
			ag.ToolCalls = a.Result.Metrics.ToolCalls
			ag.ToolErrors = a.Result.Metrics.ToolErrors
		} else if a.Active() {
			p := v.Live[a.ID].Progress
			ag.Turns = p.Turns
			ag.ToolCalls = p.ToolCalls
			ag.ToolErrors = p.ToolErrors
		}
		u, partial, reported := api.AttemptUsage(t.SpecAt(a.SpecRev).Harness, a, v.Live[a.ID])
		ag.Tokens, ag.TokenPartial, ag.TokenReported = u.Total(), partial, reported
		if u.NonZero() {
			ag.Usage = &u
		}
	}
	ag.Children = children(run, t)
	ag.Questions = openQuestions(run, t.Spec.ID, me)
	return ag
}

// checksOf lists the checks of a done agent: every check runs after each
// agent that ends done, and only a required one's failure blocks its apply.
// Scratch runs and read-only agents have no checks.
func checksOf(v *api.RunView, t *model.Task) []Check {
	if t.Spec.ReadOnly || t.Spec.SkipChecks || v.Run.Spec.Workspace.Scratch {
		return nil
	}
	run := v.Run
	var out []Check
	for _, c := range run.Spec.Checks {
		ck := Check{Name: c.Name, State: string(model.StatePending)}
		if run.Status == model.StatusClosed {
			ck.State = string(model.StateCancelled)
		}
		if ct := run.CheckTask(c.Name, t.Spec.ID); ct != nil {
			ck = projectCheck(v, ct)
		}
		ck.Advisory = !c.Required
		out = append(out, ck)
	}
	return out
}

// projectCheck keeps the scheduler's reason even when there is no log. A
// negative check exit is the node's sentinel for a command that never exited.
func projectCheck(v *api.RunView, t *model.Task) Check {
	c := Check{Name: t.Spec.Check, State: string(t.State)}
	a := v.Run.Deciding(t)
	if t.State == model.StatePending {
		c.Reason = v.Pending[t.Spec.ID]
	}
	if a == nil || a.Result == nil {
		return c
	}
	r := a.Result
	if r.Check != nil && r.Check.Exit >= 0 {
		c.Exit = new(r.Check.Exit)
	} else if r.Exit != nil && *r.Exit >= 0 {
		c.Exit = new(*r.Exit)
	}
	if t.State != model.StateDone && (c.Exit == nil || (r.Error != nil && r.Error.Code != model.FailExit)) {
		c.Reason = failure(t.State, a, t.SpecAt(a.SpecRev).Resources)
	}
	return c
}

// settledTask: nothing more will happen on its own. The task is terminal and,
// if done, so are its checks; or it is blocked (directly or transitively) on
// an input that ended without a usable result. Held gates whose inputs are
// ready are NOT settled — they await release or cancellation.
func settledTask(run *model.Run, t *model.Task, checks []Check) bool {
	switch {
	case t.State == model.StateDone:
		return !slices.ContainsFunc(checks, func(c Check) bool { return !model.TaskState(c.State).Terminal() })
	case t.State.Terminal():
		return true
	case t.State == model.StateBlocked:
		return run.DeadInput(t) != ""
	}
	return false
}

// why says in one line why the agent is not running yet, or why it did not
// end as done, or what is still owed (a failed or running check).
func why(v *api.RunView, t *model.Task, a *model.Attempt, checks []Check, h Hints) string {
	run := v.Run
	switch t.State {
	case model.StateBlocked:
		if dep, ok := run.DeadDependency(t); ok {
			return h.unblock(run, t, dep)
		}
		if run.ReadyGate(t) {
			id := string(run.ID) + "/" + string(t.Spec.ID)
			return fmt.Sprintf("Gate ready · rev %d by %s · %s", t.SpecRev, t.LastAuthor(), h.release(id, t.SpecRev))
		}
		if t.Spec.Hold {
			return "held; waiting for " + joinIDs(t.BlockedOn)
		}
		return "waiting for " + joinIDs(t.BlockedOn)
	case model.StatePending:
		if r := v.Pending[t.Spec.ID]; r != "" {
			return r
		}
		return "waiting for a node"
	case model.StatePlaced, model.StateRunning:
		if a != nil && a.Lost == nil && v.Live[a.ID].Stale {
			if a.Node != "" {
				return "reconnecting to " + string(a.Node)
			}
			return "reconnecting"
		}
		if t.State == model.StatePlaced {
			if a != nil && a.Node != "" {
				return "starting on " + string(a.Node)
			}
			return "starting"
		}
		if toLead, peer := api.OpenQuestionTargets(run, t.Spec.ID); !toLead && peer != "" {
			return "waiting for reply from " + peer
		}
		return ""
	case model.StateCancelled:
		if m := t.Cancelled; m != nil {
			if r := firstLine(m.Reason); strings.HasPrefix(r, "cancelled") {
				return r // "cancelled by lead" reads better said once
			} else if r != "" {
				return "cancelled: " + r
			}
			if m.By != "" {
				return "cancelled by " + m.By
			}
		}
		return "cancelled"
	case model.StateDone:
		for _, c := range checks {
			switch st := model.TaskState(c.State); {
			case st == model.StateDone || c.Advisory:
			case st.Terminal() && c.Reason != "":
				return fmt.Sprintf("check %s %s: %s", c.Name, c.State, c.Reason)
			case st.Terminal() && c.Exit != nil:
				return fmt.Sprintf("check %s failed (exit %d)", c.Name, *c.Exit)
			case st.Terminal():
				return fmt.Sprintf("check %s ended %s", c.Name, c.State)
			}
		}
		var open []string
		for _, c := range checks {
			if !model.TaskState(c.State).Terminal() {
				name := c.Name
				if c.Reason != "" {
					name += " (" + c.Reason + ")"
				}
				open = append(open, name)
			}
		}
		if len(open) > 0 {
			return "waiting for its checks: " + strings.Join(open, ", ")
		}
		return ""
	}
	res := t.Spec.Resources
	if a != nil {
		res = t.SpecAt(a.SpecRev).Resources
	}
	msg := failure(t.State, a, res)
	if t.Accepted != nil {
		if r := firstLine(t.Accepted.Reason); r != "" {
			msg += " (accepted: " + r + ")"
		} else {
			msg += " (accepted)"
		}
		return msg
	}
	if t.State.Terminal() && t.State != model.StateDone && t.Cancelled == nil && a != nil && a.Result != nil {
		if suffix := capturedOutputSuffix(run, t, a, h); suffix != "" {
			msg += "; " + suffix
		}
	}
	return msg
}

// capturedOutputSuffix summarizes captured partial outputs on a terminal
// non-done, unaccepted, non-cancelled attempt. Comparing Patch.Tree against
// StartTree avoids misreporting inherited upstream diffs as newly authored work.
func capturedOutputSuffix(run *model.Run, t *model.Task, a *model.Attempt, h Hints) string {
	if a == nil || a.Result == nil {
		return ""
	}
	var parts []string
	if a.HasPatch() {
		p := a.Result.Patch
		if p.Tree.Valid() && a.StartTree.Valid() && p.Tree == a.StartTree {
			parts = append(parts, "inherited diff only, no new edits")
		} else {
			unit := "files"
			if p.Files == 1 {
				unit = "file"
			}
			parts = append(parts, fmt.Sprintf("partial patch +%d −%d (%d %s)", p.Insertions, p.Deletions, p.Files, unit))
		}
	}
	if n := len(a.Result.Published); n > 0 {
		parts = append(parts, fmt.Sprintf("%d published", n))
	}
	if a.Result.Result != "" {
		parts = append(parts, "result captured")
	}
	if len(parts) == 0 {
		return ""
	}
	out := "captured: " + strings.Join(parts, " · ")
	if run.CheckAcceptance(t) == nil {
		out += fmt.Sprintf(" (%s to promote)", h.accept(string(t.Spec.ID)))
	}
	return out
}

// failure explains an attempt that ended other than done.
func failure(state model.TaskState, a *model.Attempt, res model.Resources) string {
	if a == nil || a.Result == nil {
		return string(state)
	}
	r := a.Result
	if e := r.Error; e != nil {
		if msg := firstLine(e.Message); msg != "" {
			return msg
		}
		if e.Code != "" {
			return e.Code
		}
	}
	switch state {
	case model.StateTimedOut:
		return fmt.Sprintf("timed out after %ds", res.TimeoutSeconds)
	case model.StateOOM:
		return fmt.Sprintf("out of memory (limit %d MiB)", res.MemoryMiB)
	case model.StateStopped:
		return "stopped"
	case model.StateInputConflict:
		return "its inputs conflict when merged"
	}
	if r.Exit != nil {
		return fmt.Sprintf("exit %d", *r.Exit)
	}
	return string(state)
}

func activity(v *api.RunView, t *model.Task, a *model.Attempt) *Activity {
	l, ok := v.Live[a.ID]
	if a.Lost != nil {
		if a.Node == "" {
			return nil
		}
		return &Activity{Node: string(a.Node)}
	}
	if ok && l.Stale {
		return &Activity{Node: string(a.Node), Phase: "reconnecting"}
	}
	var act *Activity
	if ok {
		act = &Activity{
			Node: string(l.Node), Phase: l.Progress.Phase, Doing: firstLine(l.Progress.LastAction),
			Quiet: l.Progress.IdleSeconds, Waiting: l.Waiting,
			ActiveTool: l.Progress.ActiveTool, ActiveToolSeconds: l.Progress.ActiveToolSeconds,
			ActiveToolCount: l.Progress.ActiveToolCount,
			EditedFiles:     slices.Clone(l.Progress.EditedFiles),
			EditCount:       l.Progress.EditCount,
		}
		if l.Stage != api.StageRunning && l.Stage != "" {
			act.Phase = l.Stage // materializing, capturing: the node's step says more than the harness's
		}
		if l.Waiting {
			act.Phase = "waiting"
		}
	} else if a.Node != "" {
		act = &Activity{Node: string(a.Node)}
	}
	if toLead, peer := api.OpenQuestionTargets(v.Run, t.Spec.ID); !toLead && peer != "" {
		if act == nil {
			act = &Activity{}
		}
		act.Waiting = true
		act.Phase = "waiting"
		if act.Doing == "" {
			act.Doing = "waiting for reply from " + peer
		}
	}
	return act
}

// children counts the agents below t, at every level, by state.
func children(run *model.Run, t *model.Task) map[string]int {
	var out map[string]int
	var count func(*model.Task)
	count = func(parent *model.Task) {
		for _, id := range parent.Children {
			c := run.Tasks[id]
			if c.Spec.Kind == model.KindAgent {
				if out == nil {
					out = map[string]int{}
				}
				out[string(c.State)]++
			}
			count(c)
		}
	}
	count(t)
	return out
}

// A dashboard or lead observer sees all open lead questions. A named lead or
// worker sees the ones they can answer, including any inherited from a peer.
func questionFor(run *model.Run, m *model.Message, me string) bool {
	if t := run.Tasks[model.TaskID(m.From)]; t != nil && t.State.Terminal() {
		return false
	}
	if me == model.AddrLead {
		return run.OpenLeadQuestion(m)
	}
	return run.OpenQuestion(m, me)
}

func openQuestions(run *model.Run, agent model.TaskID, me string) []Message {
	var out []Message
	for m := range run.QuestionsFrom(agent) {
		if !questionFor(run, m, me) {
			continue
		}
		out = append(out, toMessage(run, *m))
	}
	return out
}

func toMessage(run *model.Run, m model.Message) Message {
	to := m.To
	if target, _ := run.QuestionTarget(&m); target != "" {
		to = target
	} else if to == "" && len(m.Recipients) == 1 {
		to = m.Recipients[0]
	}
	return Message{
		ID:         m.ID,
		Run:        string(run.ID),
		From:       m.From,
		To:         to,
		Kind:       string(m.Kind),
		ReplyTo:    m.ReplyTo,
		Attempt:    string(m.Attempt),
		Track:      m.Track,
		Supersedes: m.Supersedes,
		Body:       m.Body,
		Time:       m.Time,
	}
}

func boardEntriesOf(run *model.Run, activeOnly bool, limit int) []api.BoardEntry {
	if run == nil {
		return nil
	}
	all := run.BoardEntries()
	if len(all) == 0 {
		return nil
	}
	out := make([]api.BoardEntry, 0, len(all))
	for _, e := range all {
		if activeOnly && !e.Active() {
			continue
		}
		out = append(out, api.BoardEntry{
			Run:          run.ID,
			Seq:          e.Seq,
			ID:           e.ID,
			Time:         e.Time,
			From:         e.From,
			Attempt:      e.Attempt,
			Kind:         e.Kind,
			Track:        e.Track,
			Body:         e.Body,
			Validity:     e.Validity,
			Supersedes:   e.Supersedes,
			SupersededBy: e.SupersededBy,
			ChangeSeq:    e.ChangeSeq,
		})
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func shortCommit(h model.GitHash) string {
	s := string(h)
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

func joinIDs(ids []model.TaskID) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = string(id)
	}
	return strings.Join(s, ", ")
}

// summarize cuts an answer to summaryLen characters. When the full answer is
// available (!more), it preserves the tail (where final reports and test
// results live after multi-turn progress chatter) alongside a short head; when
// only a prefix was read (more), it trims cleanly at a line or word end.
func summarize(text string, more bool, totalBytes int64) answerSummary {
	text = strings.TrimSpace(text)
	r := []rune(text)
	if len(r) <= summaryLen && !more {
		return answerSummary{text: text, totalBytes: totalBytes}
	}
	if totalBytes <= 0 && !more {
		totalBytes = int64(len(text))
	}
	var cut string
	if !more && len(r) > summaryLen {
		// Reserve ~20% for opening context and ~80% for the final report at the end.
		headBudget := summaryLen / 5
		sep := "\n… [omitted middle] …\n"
		sepLen := len([]rune(sep))
		tailBudget := summaryLen - headBudget - sepLen
		if tailBudget < 1 {
			tailBudget = 1
		}
		head := string(r[:headBudget])
		if i := strings.LastIndexAny(head, "\n "); i > headBudget*3/5 {
			head = head[:i]
		}
		tail := string(r[len(r)-tailBudget:])
		if i := strings.IndexAny(tail, "\n "); i >= 0 && i < tailBudget/5 {
			tail = tail[i+1:]
		}
		cut = strings.TrimRight(head, " \n") + sep + strings.TrimLeft(tail, " \n")
	} else {
		cut = text
		if len(r) > summaryLen {
			cut = string(r[:summaryLen])
			if i := strings.LastIndexAny(cut, "\n "); i > summaryLen*4/5 {
				cut = cut[:i]
			}
		}
		cut = strings.TrimRight(cut, " \n")
	}
	return answerSummary{
		text:       cut,
		truncated:  true,
		totalBytes: totalBytes,
	}
}

func formatSummary(ans answerSummary, id string, h Hints) string {
	if !ans.truncated {
		return ans.text
	}
	verb := "run"
	if h == HintsMCP {
		verb = "call"
	}
	if ans.totalBytes > int64(len(ans.text)) {
		return fmt.Sprintf("%s …\n[truncated: showing %d of %d bytes; %s %s for the full answer]",
			ans.text, len(ans.text), ans.totalBytes, verb, h.inspect(id, ViewResult))
	}
	return fmt.Sprintf("%s …\n[truncated: showing %d bytes; %s %s for the full answer]",
		ans.text, len(ans.text), verb, h.inspect(id, ViewResult))
}
