package main

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
)

// shaLen is how much of a patch sha text output shows; apply accepts any
// prefix of 8 or more.
const shaLen = 12

// Keep the same default-worker explanation across status, doctor and previews.
func printWorkerChoice(w io.Writer, choice *api.WorkerChoice) {
	if choice == nil {
		return
	}
	harness := choice.Harness
	if harness == "" {
		harness = "unresolved"
	}
	fmt.Fprintf(w, "default worker: %s", harness)
	if choice.Reason != "" {
		fmt.Fprintf(w, "  %s", choice.Reason)
	}
	// Ambiguity messages already list the eligible harnesses.
	if choice.Harness != "" && len(choice.Eligible) > 0 {
		fmt.Fprintf(w, "  eligible: %s", strings.Join(choice.Eligible, ", "))
	}
	if choice.Problem != "" {
		fmt.Fprintf(w, "  %s", choice.Problem)
	}
	fmt.Fprintln(w)
}

// agentTable prints one aligned line per agent.
func agentTable(w io.Writer, agents []client.Agent) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, ag := range agents {
		fmt.Fprintln(tw, agentRow(ag))
	}
	tw.Flush()
}

// agentRow is id, state, harness, then what the Lead needs next: role/stage,
// why or what it is doing, the patch, checks, open questions, the title.
func agentRow(ag client.Agent) string {
	state := ag.State
	if ag.ReadyGate {
		state = "gate"
	} else if ag.Accepted {
		state += "*"
	}
	cols := []string{indent(ag), state, ag.Harness}
	var detail []string
	if ag.Stage != "" {
		detail = append(detail, "["+ag.Stage+"]")
	}
	if ag.Track != "" {
		detail = append(detail, "track="+ag.Track)
	}
	if ag.Role != "" {
		detail = append(detail, "role="+ag.Role)
	}
	if ag.ProposedBy != "" {
		detail = append(detail, "proposed_by="+ag.ProposedBy)
	}
	if ag.Node != "" && ag.State != "placed" {
		detail = append(detail, "on "+ag.Node)
	}
	// A done agent's why is about its checks, which have their own column.
	if d := doing(ag); d != "" && ag.State != "done" {
		detail = append(detail, d)
	}
	if p := ag.Patch; p != nil {
		detail = append(detail, diffstat(p)+" sha "+short(p.SHA))
		if len(ag.Includes) > 0 {
			detail = append(detail, "includes "+strings.Join(ag.Includes, ", "))
		}
	} else if ag.State == "done" {
		if ag.ReadOnly {
			detail = append(detail, "read-only")
		} else {
			detail = append(detail, "no changes")
		}
	}
	if len(ag.Demoted) > 0 {
		detail = append(detail, "demoted: "+strings.Join(ag.Demoted, ", "))
	}
	if len(ag.Published) > 0 {
		detail = append(detail, "published: "+clip(strings.Join(ag.Published, ", "), 50))
	}
	if c := checksText(ag.Checks); c != "" {
		detail = append(detail, c)
	}
	if ag.Applied {
		detail = append(detail, "applied")
	}
	if n := len(ag.Questions); n > 0 {
		detail = append(detail, fmt.Sprintf("%s waiting for an answer (%s)", plural(n, "question"), ag.Questions[0].ID))
	}
	if c := childrenText(ag.Children); c != "" {
		detail = append(detail, "children: "+c)
	}
	if ag.Title != "" {
		detail = append(detail, quote(ag.Title, 50))
	}
	return strings.Join(cols, "\t") + "\t" + strings.Join(detail, "  ")
}

// indent marks agents started by other agents.
func indent(ag client.Agent) string {
	if ag.Parent != "" {
		return "  " + ag.ID
	}
	return ag.ID
}

func doing(ag client.Agent) string {
	if a := ag.Activity; a != nil && ag.Why == "" {
		var parts []string
		if a.Waiting {
			parts = append(parts, "waiting")
		} else if a.Phase != "" {
			parts = append(parts, a.Phase)
		}
		if a.Doing != "" {
			parts = append(parts, clip(a.Doing, 60))
		}
		if a.Quiet >= 60 {
			parts = append(parts, fmt.Sprintf("(quiet %dm)", a.Quiet/60))
		}
		return strings.Join(parts, ": ")
	}
	return ag.Why
}

// diffstat is a patch's size, the same everywhere it is shown.
func diffstat(p *client.Patch) string {
	return fmt.Sprintf("%s +%d -%d", plural(p.Files, "file"), p.Insertions, p.Deletions)
}

func checksText(checks []client.Check) string {
	var out []string
	for _, c := range checks {
		s := c.Name + ":"
		switch {
		case c.State == "done":
			s += "passed"
		case c.Exit != nil && c.Advisory:
			s += fmt.Sprintf("%s(%d, advisory)", c.State, *c.Exit)
		case c.Exit != nil:
			s += fmt.Sprintf("%s(%d)", c.State, *c.Exit)
		default:
			s += c.State
		}
		if c.Reason != "" {
			s += " (" + c.Reason + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func childrenText(m map[string]int) string {
	var out []string
	for _, st := range slices.Sorted(maps.Keys(m)) {
		out = append(out, fmt.Sprintf("%d %s", m[st], st))
	}
	return strings.Join(out, ", ")
}

// agentDetail is the status view: the row's facts one per line, then the
// summary and the attempts.
func agentDetail(w io.Writer, ag client.Agent, attempts []client.Attempt) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	line := func(k, v string) {
		if v != "" {
			fmt.Fprintf(tw, "%s\t%s\n", k, v)
		}
	}
	line("agent", ag.ID+"  "+quote(ag.Title, 70))
	state := ag.State
	if ag.ReadyGate {
		state += " (gate ready)"
	} else if ag.Hold {
		state += " (held)"
	}
	if ag.Accepted {
		if ag.AcceptedReason != "" {
			state += " (accepted: " + ag.AcceptedReason + ")"
		} else {
			state += " (accepted)"
		}
	}
	line("state", state)
	if ag.State != "done" { // a done agent's why is about its checks, shown below
		line("why", ag.Why)
	}
	line("role", ag.Role)
	line("stage", ag.Stage)
	line("track", ag.Track)
	line("by", ag.By)
	line("proposed_by", ag.ProposedBy)
	line("harness", ag.Harness)
	if ag.Model != "" {
		model := ag.Model
		if ag.ResolvedModel != "" && ag.ResolvedModel != ag.Model {
			model += " -> " + ag.ResolvedModel
		}
		if ag.Effort != "" {
			model += ":" + ag.Effort
		}
		line("model", model)
	}
	if ag.ReadOnly {
		line("mode", "read-only")
	}
	line("run", ag.Run)
	line("base", ag.EffectiveBase)
	line("parent", ag.Parent)
	line("from", strings.Join(ag.From, ", "))
	line("ref", strings.Join(ag.Ref, ", "))
	line("optional_ref", strings.Join(ag.OptionalRef, ", "))
	line("demoted", strings.Join(ag.Demoted, ", "))
	line("node", ag.Node)
	if a := ag.Activity; a != nil {
		line("doing", doing(client.Agent{Activity: a}))
	}
	if p := ag.Patch; p != nil {
		line("patch", diffstat(p)+"  sha "+p.SHA)
		if len(p.Paths) > 0 {
			line("paths", clip(strings.Join(p.Paths, ", "), 120))
		}
		line("includes", strings.Join(ag.Includes, ", "))
	}
	if len(ag.Published) > 0 {
		line("published", strings.Join(ag.Published, ", "))
	}
	line("checks", checksText(ag.Checks))
	if ag.Applied {
		if len(ag.AppliedIn) > 0 {
			var locs []string
			for _, rc := range ag.AppliedIn {
				s := rc.Checkout
				if s == "" {
					s = "checkout"
				}
				if rc.By != "" {
					s += " by " + rc.By
				}
				locs = append(locs, s)
			}
			line("applied", strings.Join(locs, "; "))
		} else {
			line("applied", "yes")
		}
	}
	line("children", childrenText(ag.Children))
	for _, q := range ag.Questions {
		line("question", q.ID+": "+clip(q.Body, 2000))
	}
	if ag.Seconds > 0 {
		line("time", duration(ag.Seconds))
	}
	if ag.TokenReported || ag.Tokens > 0 {
		tokens := fmt.Sprint(ag.Tokens)
		if ag.TokenPartial {
			tokens += " (partial)"
		}
		line("tokens", tokens)
	}
	if ag.Turns > 0 {
		line("turns", fmt.Sprint(ag.Turns))
	}
	if ag.ToolCalls > 0 {
		tools := fmt.Sprint(ag.ToolCalls)
		if ag.ToolErrors > 0 {
			noun := "errors"
			if ag.ToolErrors == 1 {
				noun = "error"
			}
			tools += fmt.Sprintf(" (%d %s)", ag.ToolErrors, noun)
		}
		line("tools", tools)
	}
	tw.Flush()
	if ag.Summary != "" {
		fmt.Fprintln(w, "summary:")
		fmt.Fprintln(w, indentText(ag.Summary))
	}
	for _, a := range attempts {
		s := fmt.Sprintf("attempt %d", a.N)
		if a.Node != "" {
			s += " on " + a.Node
		}
		s += ": " + a.Outcome
		if a.Exit != nil {
			s += fmt.Sprintf(", exit %d", *a.Exit)
		}
		if a.Reason != "" {
			s += ": " + a.Reason
		}
		var meta []string
		if a.Role != "" {
			meta = append(meta, "role="+a.Role)
		}
		if a.Model != "" {
			m := a.Model
			if a.RequestedModel != "" && a.RequestedModel != a.Model {
				m = a.RequestedModel + "->" + a.Model
			}
			meta = append(meta, m)
		}
		if len(a.Demoted) > 0 {
			meta = append(meta, "demoted="+strings.Join(a.Demoted, ","))
		}
		if len(meta) > 0 {
			s += " [" + strings.Join(meta, ", ") + "]"
		}
		if a.Seconds > 0 {
			s += " in " + duration(a.Seconds)
		}
		fmt.Fprintln(w, s)
	}
}

// scopeFlags returns explicit --dir / --session flags to preserve in hints
// (empty when neither was passed, keeping default copy-paste hints concise).
func scopeFlags(lf *leadFlags) string {
	if lf == nil {
		return ""
	}
	var parts []string
	if lf.dir != "" {
		parts = append(parts, "--dir "+shellQuote(lf.dir))
	}
	if lf.session != "" {
		parts = append(parts, "--session "+shellQuote(lf.session))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " ") + " "
}

// nextSteps ends a list of agents with what to do about their results: one
// line for patches ready to review and apply, ready gates, input conflicts,
// and agents that failed (plus partial-patch salvage hints when present).
func nextSteps(w io.Writer, scope string, agents []client.Agent) {
	var ready, gates, conflicts, failed, partial []client.Agent
	for _, ag := range agents {
		switch {
		case ag.ReadyGate:
			gates = append(gates, ag)
		case ag.State == "done" && ag.Settled && ag.Patch != nil && !ag.Applied && ag.Why == "":
			ready = append(ready, ag)
		case ag.State == "input_conflict" && !ag.Accepted:
			conflicts = append(conflicts, ag)
		case slices.Contains([]string{"failed", "timed_out", "oom", "stopped"}, ag.State) && !ag.Accepted:
			failed = append(failed, ag)
			if ag.Patch != nil && !ag.Applied {
				partial = append(partial, ag)
			}
		}
	}
	for _, g := range gates {
		fmt.Fprintf(w, "Gate %s · rev %d by %s\n  Inspect `swarm inspect %s%s prompt` before releasing with `swarm update %s%s --release --expected-rev %d` or cancelling with `swarm cancel %s%s`\n",
			g.ID, g.SpecRev, g.LastAuthor, scope, g.ID, scope, g.ID, g.SpecRev, scope, g.ID)
	}
	for _, ag := range ready {
		if slices.Contains(ag.Published, "acceptance_review.md") {
			extra := ""
			if len(ag.Includes) > 0 {
				extra += ", includes=" + strings.Join(ag.Includes, ",")
			}
			if len(ag.Demoted) > 0 {
				extra += ", demoted=" + strings.Join(ag.Demoted, ",")
			}
			fmt.Fprintf(w, "acceptance report on %s: `swarm inspect %s%s files acceptance_review.md` (patch %s%s)\n",
				ag.ID, scope, ag.ID, short(ag.Patch.SHA), extra)
		}
	}
	switch len(ready) {
	case 0:
	case 1:
		id := ready[0].ID
		fmt.Fprintf(w, "review with `swarm inspect %s%s diff`, apply with `swarm apply %s%s %s`\n", scope, id, scope, id, short(ready[0].Patch.SHA))
	default:
		fmt.Fprintf(w, "review with `swarm inspect %sID diff`, apply with `swarm apply %sID SHA`\n", scope, scope)
	}
	for _, ag := range conflicts {
		if ag.RetryBlocked != "" {
			fmt.Fprintf(w, "Cannot retry %s. %s\n", ag.ID, ag.RetryBlocked)
			continue
		}
		fmt.Fprintf(w, "resolve %s's input conflict by retrying with `swarm retry %s%s --from-conflict ref` (or `--from` for non-conflicting parents and `--ref` for conflicting ones; referenced parents mount `diff.patch` under `/inputs/<id>/`)\n", ag.ID, scope, ag.ID)
	}
	switch len(failed) {
	case 0:
	case 1:
		fmt.Fprintf(w, "see why %s failed with `swarm inspect %s%s log`\n", failed[0].ID, scope, failed[0].ID)
	default:
		fmt.Fprintf(w, "see why one failed with `swarm inspect %sID log`\n", scope)
	}
	for _, ag := range partial {
		fmt.Fprintf(w, "partial patch on %s: review with `swarm inspect %s%s diff`, apply with `swarm apply %s%s %s --force`\n",
			ag.ID, scope, ag.ID, scope, ag.ID, short(ag.Patch.SHA))
	}
}

// duration renders whole seconds compactly: 9s, 3m05s, 1h02m.
func duration(sec int) string {
	switch {
	case sec < 60:
		return fmt.Sprintf("%ds", sec)
	case sec < 3600:
		return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
	}
	return fmt.Sprintf("%dh%02dm", sec/3600, sec%3600/60)
}

func messageLine(m client.Message, scope string) string {
	s := fmt.Sprintf("%s %s from %s: %s", m.ID, m.Kind, m.From, clip(m.Body, 4000))
	if m.Kind == "question" {
		s += fmt.Sprintf("\n  answer with: swarm message %s%s --reply-to %s '...'", scope, m.From, m.ID)
	}
	return s
}

func indentText(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "  " + l
	}
	return strings.Join(lines, "\n")
}

func short(sha string) string {
	if len(sha) > shaLen {
		return sha[:shaLen]
	}
	return sha
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func quote(s string, n int) string {
	if s == "" {
		return ""
	}
	return `"` + clip(s, n) + `"`
}
