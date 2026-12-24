package tui

import (
	"context"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

// The monitor only needs a bounded preview. Patches can be much larger than
// a terminal session should download automatically.
const previewBytes = 256 << 10

type artifact struct {
	digest    string
	text      string
	log       *AgentStream
	truncated bool
	tail      bool
	mode      previewMode
	err       error
}

func (a artifact) fetch(ctx context.Context, c *api.Client) *artifact {
	// A previous attempt has its own immutable log. Load it through the
	// cancellable preview path, never into the current attempt's live tail.
	if id, ok := strings.CutPrefix(a.digest, "log:"); ok {
		a.log = readAttemptLogs(ctx, c, id, a.log, true, a.mode == previewFailedLog)
		if a.log.errText != "" {
			a.err = fmt.Errorf("reading log: %s", a.log.errText)
		}
		return &a
	}
	if id, ok := strings.CutPrefix(a.digest, "check:"); ok {
		a.text, a.truncated, a.err = readLogTail(ctx, c, model.AttemptID(id), api.LogOutput, previewBytes)
		a.tail = a.truncated
		return &a
	}
	if a.mode == previewCheck {
		b, _, truncated, err := c.GetArtifactTail(ctx, model.Digest(a.digest), previewBytes)
		if err != nil {
			a.err = err
			return &a
		}
		a.truncated, a.tail = truncated, truncated
		a.text = trimTailBytes(b, truncated)
		return &a
	}
	body, _, err := c.GetArtifactSized(ctx, model.Digest(a.digest))
	if err != nil {
		a.err = err
		return &a
	}
	defer body.Close()
	b, err := io.ReadAll(io.LimitReader(body, previewBytes+1))
	if err != nil {
		a.err = err
		return &a
	}
	a.truncated = len(b) > previewBytes
	end := min(previewBytes, len(b))
	// A preview boundary inside a UTF-8 rune does not make a text file binary.
	for a.truncated && end > previewBytes-utf8.UTFMax && !utf8.RuneStart(b[end]) {
		end--
	}
	a.text = string(b[:end])
	return &a
}

// trimTailBytes aligns a tail-truncated buffer to a clean UTF-8 rune and line
// boundary so the first rendered line is never a half-cut fragment.
func trimTailBytes(b []byte, truncated bool) string {
	start := 0
	for start < len(b) && start < utf8.UTFMax && !utf8.RuneStart(b[start]) {
		start++
	}
	s := string(b[start:])
	if truncated {
		if i := strings.IndexByte(s, '\n'); i >= 0 && i+1 < len(s) {
			s = s[i+1:]
		}
	}
	return s
}

func checkStatus(c ui.CheckRow) (status, color string) {
	if !model.TaskState(c.State).Terminal() {
		if c.Lost {
			return "lost", ansiRed
		}
		if c.Reconnecting {
			return "reconnecting", ansiYellow
		}
	}
	status, color = c.State, ansiYellow
	if c.State == string(model.StateDone) {
		status, color = "passed", ansiGreen
	} else if model.TaskState(c.State).Terminal() {
		color = ansiRed
	}
	if c.Exit != nil {
		status += fmt.Sprintf(" (exit %d)", *c.Exit)
	}
	return status, color
}

// Start on the check that blocks the patch. Operators can page through the
// other checks in declaration order regardless of the order they finish.
func preferredCheck(r ui.Row) int {
	if i := slices.IndexFunc(r.Checks, ui.CheckRow.FailedRequired); i >= 0 {
		return i
	}
	if i := slices.IndexFunc(r.Checks, func(c ui.CheckRow) bool { return !model.TaskState(c.State).Terminal() }); i >= 0 {
		return i
	}
	return max(0, slices.IndexFunc(r.Checks, func(c ui.CheckRow) bool { return c.State != string(model.StateDone) }))
}

// Keep the automatic preview and its network request in lockstep. Selecting
// an explicit view overrides the preview, including if no output exists yet.
func inspectorView(snap Snapshot, r ui.Row) (view, digest string, index int) {
	view, index = snap.View, snap.CheckIndex
	item := snap.ItemID
	if snap.history.evidence {
		m, src := snap.history.current()
		if r.ID != src.Agent {
			r = snap.evidenceRow()
		}
		view = client.EvidenceView(m, src)
		switch view {
		case client.ViewChecks:
			index = slices.IndexFunc(r.Checks, func(c ui.CheckRow) bool {
				return c.Name == src.Check && (src.Attempt == "" || c.Attempt == src.Attempt) &&
					(src.Log == "" || c.Log == src.Log)
			})
			digest = src.Log
			if digest == "" && index >= 0 {
				digest = r.Checks[index].Log
			}
			return
		case client.ViewResult:
			return view, src.Result, 0
		case client.ViewDiff:
			if src.Attempt != "" && src.Attempt != r.Attempt {
				return view, "", 0
			}
		case client.ViewLog:
			item = src.Attempt
		}
	}
	if view == "" && r.ReadyGate && snap.PinnedID == r.ID && !snap.history.evidence {
		return client.ViewPrompt, r.GatePrompt, 0
	}
	if view == "" && r.State == string(model.StateDone) {
		index = preferredCheck(r)
		switch {
		case len(r.Checks) > 0 && (!r.Settled || r.Checks[index].FailedRequired()):
			view = client.ViewChecks
		case r.Result != "":
			view = client.ViewResult
		case r.Patch != nil:
			view = client.ViewDiff
		}
	}
	switch view {
	case client.ViewDiff:
		if r.Patch != nil {
			digest = r.Patch.SHA
		}
	case client.ViewResult:
		digest = r.Result
	case client.ViewFiles:
		index = slices.IndexFunc(r.Files, func(f model.File) bool { return item == "" || f.Path == item })
		if index >= 0 {
			digest = string(r.Files[index].Digest)
		}
	case client.ViewLog:
		index = r.DecidingIndex()
		if item != "" {
			index = slices.IndexFunc(r.Attempts, func(a ui.Bar) bool { return a.ID == item })
			if item != r.Attempt {
				digest = "log:" + item
			}
		}
	case client.ViewChecks:
		if len(r.Checks) > 0 {
			index = min(max(0, index), len(r.Checks)-1)
			c := r.Checks[index]
			digest = c.Log
			if digest == "" && c.Attempt != "" {
				digest = "check:" + c.Attempt
			}
		}
	}
	return
}

func wantedArtifact(snap Snapshot, r ui.Row) string {
	_, digest, _ := inspectorView(snap, r)
	return digest
}

func inspectorScroll(k key, snap Snapshot, r ui.Row, sc Scrubber, w, h int) int {
	// Only End needs the whole artifact. Otherwise wrap through the next page.
	limit := snap.Scroll + 2*h
	if k == keyEnd {
		limit = math.MaxInt
	}
	body := inspectorBody(snap, r, sc, max(1, w-2), limit)
	last := max(0, len(body)-max(1, h-1))
	return moveIndex(k, min(snap.Scroll, last), last+1, max(1, h-2))
}

// A retry can change the model, host and usage. Only the selected
// attempt's facts belong next to its log, even if it has no telemetry.
func priorLogRow(r ui.Row, i int) ui.Row {
	prev := ui.Row{Agent: client.Agent{ID: r.ID, State: "Attempt"}}
	if i < 0 {
		return prev
	}
	a := r.Attempts[i]
	prev.Attempts = r.Attempts[i : i+1]
	prev.Model, prev.Effort, prev.Node = a.Model, a.Effort, a.Node
	prev.Turns, prev.ToolCalls, prev.ToolErrors, prev.Seconds = a.Turns, a.ToolCalls, a.ToolErrors, a.Seconds
	if a.Outcome != "" {
		prev.State, prev.Settled = a.Outcome, true
	} else if a.Lost {
		prev.State, prev.Settled = "lost", true
	}
	if a.Usage != nil {
		prev.Usage, prev.TokenPartial, prev.TokenReported = a.Usage, a.TokenPartial, true
		prev.Tokens = a.Usage.Total()
	}
	return prev
}

func renderInspector(snap Snapshot, r ui.Row, sc Scrubber, w, h int) []string {
	if h < 1 || w < 1 {
		return nil
	}
	scroll := max(0, snap.Scroll)
	// One row of lookahead is enough to signal overflow. Avoid formatting
	// thousands of lines every time a heartbeat arrives.
	body := inspectorBody(snap, r, sc, max(1, w-2), min(math.MaxInt-h, scroll)+h)
	start := min(scroll, max(0, len(body)-(h-1)))
	end := min(len(body), start+h-1)
	var left, right string
	if snap.history.evidence {
		m, src := snap.history.current()
		left = paint(ansiCyan+ansiBold, " "+snap.history.sourceLabel(sc))
		when := historyTime(m)
		for _, a := range r.Attempts {
			if a.ID == src.Attempt && src.Result != "" && !a.Finished.IsZero() {
				when = a.Finished.Local().Format("02 Jan 15:04:05")
				break
			}
		}
		right = paint(ansiMuted, when+" ")
	} else {
		view, digest, i := inspectorView(snap, r)
		if view == client.ViewLog && digest != "" {
			r = priorLogRow(r, i)
		}
		status := statusOf(r)
		left = " " + paint(ansiCyan+ansiBold, truncPlain(sc.Text(r.ID), max(5, w/3))) + "  " + paint(status.color, status.glyph+" "+status.label)
		if view != "" {
			left += "  " + paint(ansiBlue, strings.ToUpper(view))
		}
	}
	if start > 0 {
		left += paint(ansiMuted, fmt.Sprintf("  ↑%d", start))
	}
	if end < len(body) {
		left += paint(ansiMuted, "  ↓ more")
	}
	if !snap.history.evidence {
		if r.Node != "" {
			right = paint(ansiMuted, " @"+sc.NodeLabel(r.Node)+" ")
		}
		if budget := w - visibleLen(left) - visibleLen(right) - 3; budget >= 10 {
			right = paint(ansiPurple, truncModelEffort(r, sc, min(36, budget))) + right
		}
		if r.Title != "" && r.Title != r.ID {
			left += "  " + paint(ansiText, truncPlain(sc.Text(r.Title), w-visibleLen(left)-visibleLen(right)-4))
		}
	}
	header := left + strings.Repeat(" ", max(1, w-visibleLen(left)-visibleLen(right))) + right
	lines := []string{bar(header, w)}
	for _, line := range body[start:end] {
		lines = append(lines, padANSI(" "+line, w))
	}
	return lines
}

func inspectorBody(snap Snapshot, r ui.Row, sc Scrubber, w, limit int) []string {
	var out []string
	add := func(col, text string) {
		for _, line := range wrapProse(sc.Text(text), w) {
			if len(out) >= limit {
				break
			}
			out = append(out, paint(col, line))
		}
	}
	addStderr := func(st *AgentStream) {
		if st.stderrErr != "" {
			add(ansiRed, "Unable to read stderr · "+st.stderrErr)
		}
		if len(st.Stderr) > 0 && len(out) < limit {
			add(ansiRed, "Stderr tail")
			for _, line := range st.Stderr {
				if len(out) >= limit {
					break
				}
				add(ansiText, line)
			}
		}
	}
	view, digest, index := inspectorView(snap, r)
	st := snap.stream(r)
	if snap.history.evidence {
		if _, src := snap.history.current(); src.Attempt != "" && (snap.PinnedID != "" || len(r.Attempts) > 1 || src.Attempt != r.Attempt) {
			add(ansiMuted, attemptLabel(r, src.Attempt))
		}
	}
	prior := view == client.ViewLog && digest != ""
	if prior {
		st = nil
		if snap.Artifact != nil && snap.Artifact.digest == digest {
			st = snap.Artifact.log
		}
	}
	if snap.PinnedID != "" && (!snap.history.evidence || prior) {
		meta := r
		if prior {
			meta = priorLogRow(r, index)
			if snap.history.evidence && meta.Model != "" {
				add(ansiPurple, truncModelEffort(meta, sc, w))
			}
		}
		parts := focusMetrics(meta, st, snap.Now)
		if n := len(r.Attempts); n > 1 && snap.View == "" {
			parts = append([]string{fmt.Sprintf("Deciding attempt %d/%d", r.DecidingIndex()+1, n)}, parts...)
		}
		if len(parts) > 0 {
			add(ansiMuted, strings.Join(parts, "  ·  "))
		}
		if bd := tokenBreakdown(meta); bd != "" {
			add(ansiMuted, bd)
		}
		if snap.View == "" && view != client.ViewDiff {
			sc.agentContext(r, add)
		}
	}
	switch view {
	case client.ViewStatus:
		status := statusOf(r)
		add(status.color, "Current status · "+status.label)
		if r.Why != "" {
			add(ansiText, r.Why)
		}
		return out
	case "message":
		if snap.Page != nil {
			for _, m := range snap.Page.Messages {
				if m.ID == snap.MessageID {
					add(ansiBlue, m.From+" to "+formatMessageRecipient(m)+"  ·  "+m.Kind+" "+m.ID)
					body := m.Body
					if sc.Enabled && m.To == "board" {
						body = "(hidden in presentation mode)"
					}
					return append(out, markdown(sc.Text(body), w, limit-len(out))...)
				}
			}
		}
		add(ansiMuted, "Message unavailable")
		return out
	case client.ViewLog:
		if !snap.history.evidence && index >= 0 && len(r.Attempts) > 1 {
			add(ansiCyan, attemptLabel(r, r.Attempts[index].ID))
		}
		if st == nil && (prior || r.Attempt != "") {
			add(ansiMuted, "Loading log…")
			return out
		}
		if st != nil && st.errText != "" {
			add(ansiRed, "Unable to refresh log · "+st.errText)
		}
		if st == nil || (len(st.Events) == 0 && len(st.Stderr) == 0 && st.errText == "" && st.stderrErr == "") {
			add(ansiMuted, "No activity recorded yet")
			return out
		}
		if len(st.Events) > 0 {
			add(ansiMuted, "Recent activity · newest first")
			for _, ev := range slices.Backward(st.Events) {
				if ev.Kind == "tool_end" && !ev.Error {
					continue
				}
				out = append(out, logEntry(ev, sc, w, limit-len(out))...)
				if len(out) >= limit {
					break
				}
			}
		}
		addStderr(st)
		return out
	case client.ViewChecks:
		if index < 0 {
			if digest == "" {
				add(ansiMuted, "No check output for this attempt")
			}
			break
		}
		if len(r.Checks) == 0 {
			add(ansiMuted, "No checks for this agent")
			return out
		}
		c := r.Checks[index]
		kind := "required"
		if c.Advisory {
			kind = "advisory"
		}
		status, col := checkStatus(c)
		add(col, fmt.Sprintf("Check %d/%d  %s  ·  %s  ·  %s", index+1, len(r.Checks), c.Name, kind, status))
		if c.Reason != "" {
			add(ansiText, c.Reason)
		}
		if c.FailedRequired() && r.Patch != nil && !r.Applied {
			add(ansiRed, "Apply blocked by required check")
		}
	case client.ViewDiff:
		if snap.history.evidence && digest == "" {
			add(ansiMuted, "No patch available for this attempt")
			return out
		}
		if r.Patch == nil {
			add(ansiMuted, "No patch for this agent")
			return out
		}
		p := r.Patch
		add(ansiCyan, fmt.Sprintf("Diff  %s  ·  %s  +%d −%d", p.SHA[:min(12, len(p.SHA))], quantity(p.Files, "file"), p.Insertions, p.Deletions))
		if !snap.history.evidence {
			sc.agentContext(r, add)
		}
	case client.ViewFiles:
		if index < 0 {
			add(ansiMuted, "No published file available")
			return out
		}
		f := r.Files[index]
		add(ansiCyan, fmt.Sprintf("File %d/%d  ·  %s  ·  %d B", index+1, len(r.Files), f.Path, f.Size))
		if digest == "" {
			add(ansiMuted, "Preview unavailable")
			return out
		}
	case client.ViewPrompt:
		add(ansiText, r.Why)
		if sc.Enabled {
			add(ansiMuted, "Prompt hidden while presenting")
			return out
		}
		if digest != "" {
			add(ansiBlue, "Proposed instructions")
		}
	case client.ViewResult:
		if digest == "" {
			add(ansiMuted, "No final answer available")
			return out
		}
	default:
		if len(r.Questions) > 0 && !model.TaskState(r.State).Terminal() {
			i := slices.IndexFunc(r.Questions, func(q client.Message) bool { return q.ID == snap.MessageID })
			q := r.Questions[max(0, i)]
			recipient := q.To
			if recipient == "" {
				recipient = model.AddrLead
			}
			label := "Question " + q.ID + "  ·  to " + recipient
			if !q.Time.IsZero() && snap.Now.After(q.Time) {
				label += "  ·  " + fmtShortDur(snap.Now.Sub(q.Time)) + " ago"
			}
			add(ansiYellow, label)
			return append(out, markdown(sc.Text(q.Body), w, limit-len(out))...)
		}
		if r.Why != "" {
			add(ansiText, r.Why)
		}
		if r.Activity != nil && r.Activity.Waiting && snap.Page != nil {
			// The agent's last log entry predates its wait. Show the
			// work it is waiting on instead, even if those tiles are paged.
			children := false
			for _, child := range snap.Page.Agents {
				if child.Parent != r.ID || child.Settled {
					continue
				}
				if !children {
					add(ansiMuted, "Waiting for children")
					children = true
				}
				status := statusOf(child)
				add(status.color, status.glyph+" "+child.ID+"  ·  "+status.label)
				add(ansiText, rowActivity(snap.Page, child, snap.stream(child)))
				if len(out) >= limit {
					break
				}
			}
			if !children {
				add(ansiMuted, agentAction(snap.Page, r))
			}
			return out
		}
		if doing := agentAction(snap.Page, r); doing != "" && doing != r.Why {
			add(ansiText, doing)
		}
		if st != nil && len(st.LatestCode) > 0 && r.IsExecuting() {
			code := func(label, file string, lines []string) {
				add(ansiCyan, label+"  "+file)
				if text, ok := markdownFile(file, lines); ok {
					out = append(out, markdown(sc.Text(text), w, limit-len(out))...)
					return
				}
				for _, line := range lines {
					if len(out) >= limit {
						break
					}
					out = append(out, highlightCode(sc.Text(line), w))
				}
			}
			code("Last edit", st.LatestFile, st.LatestCode)
			if len(out) < limit {
				if path, lines := st.earlierEdit(); len(lines) > 0 {
					code("Earlier edit", path, lines)
				}
			}
		} else if st != nil {
			focused := snap.PinnedID != "" && (r.IsExecuting() || (r.Settled && r.State != string(model.StateDone) && r.State != string(model.StateBlocked) && r.State != string(model.StateCancelled)))
			maxEntries := 5
			if focused && !r.IsExecuting() {
				maxEntries = 10
			}
			count := 0
			for _, ev := range slices.Backward(st.Events) {
				if len(out) >= limit || count == maxEntries {
					break
				}
				if ev.Summary == "" || ev.Summary == r.Why || (ev.Kind == "tool_end" && !ev.Error) ||
					(r.Activity != nil && r.Activity.Doing == ev.Summary) {
					continue
				}
				if !focused {
					add(ansiMuted, ev.Summary)
					break
				}
				if count == 0 {
					add(ansiMuted, "Recent activity · newest first")
				}
				out = append(out, logEntry(ev, sc, w, limit-len(out))...)
				count++
			}
			if focused {
				addStderr(st)
			}
			if focused && r.Settled && r.State != string(model.StateDone) && r.Result != "" && len(out) < limit {
				add(ansiBlue, "Partial result recorded · press [v] to read")
			}
		}
		if len(out) == 0 {
			add(ansiMuted, "No activity recorded yet")
		}
		return out
	}
	if digest == "" {
		return out
	}
	a := snap.Artifact
	switch {
	case a == nil || a.digest != digest:
		add(ansiMuted, "Loading "+view+"…")
	case a.err != nil:
		add(ansiRed, "Unable to load "+view+" · "+a.err.Error())
	case a.text == "":
		add(ansiMuted, "No output")
	case view == client.ViewFiles && (strings.ContainsRune(a.text, 0) || !utf8.ValidString(a.text)):
		add(ansiMuted, "Binary file · no text preview")
	default:
		if a.truncated {
			if a.tail {
				add(ansiYellow, fmt.Sprintf("Truncated · last %d KiB (earlier output omitted)", previewBytes/1024))
			} else {
				add(ansiYellow, fmt.Sprintf("Truncated · first %d KiB", previewBytes/1024))
			}
		}
		if view == client.ViewResult || view == client.ViewPrompt {
			return append(out, markdown(sc.Text(a.text), w, limit-len(out))...)
		}
		if view == client.ViewFiles {
			if text, ok := markdownFile(r.Files[index].Path, strings.Split(a.text, "\n")); ok {
				return append(out, markdown(sc.Text(text), w, limit-len(out))...)
			}
		}
		compact := snap.PinnedID == "" && snap.View == ""
		var gitHeader bool
		for line := range strings.Lines(a.text) {
			if len(out) >= limit {
				break
			}
			line = strings.TrimSuffix(line, "\n")
			col, bg := ansiText, ""
			if view == client.ViewDiff {
				switch {
				case strings.HasPrefix(line, "diff --git "):
					col, bg, gitHeader = ansiBold+ansiCyan, ansiBgBar, true
					if compact {
						src, dst, ok := strings.Cut(strings.TrimPrefix(line, "diff --git a/"), " b/")
						if ok && src == dst {
							line = src
						}
					}
				case strings.HasPrefix(line, "@@"):
					gitHeader = false
					col = ansiBlue
				case gitHeader:
					if compact && (strings.HasPrefix(line, "index ") || strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ")) {
						continue
					}
					col = ansiMuted
				case strings.HasPrefix(line, "+"):
					col, bg = ansiGreen, ansiBgAdd
				case strings.HasPrefix(line, "-"):
					col, bg = ansiRed, ansiBgDelete
				}
			}
			for offset, part := range wrapLine(sanitizeLine(sc.Text(line)), w, false) {
				if len(out) == limit {
					break
				}
				if view == client.ViewFiles {
					out = append(out, highlightCode(part, w))
				} else if bg == ansiBgAdd || bg == ansiBgDelete {
					prefix := ""
					if offset == 0 {
						prefix, part = paint(col, part[:1]), part[1:]
					}
					out = append(out, background(bg, prefix+highlightCode(part, w-visibleLen(prefix)), w))
				} else {
					out = append(out, paint(bg+col, fitPlain(part, w)))
				}
			}
		}
	}
	return out
}

func focusMetrics(r ui.Row, st *AgentStream, now time.Time) []string {
	var parts []string
	if r.ReadOnly {
		parts = append(parts, "read-only")
	}
	if d := r.Elapsed(now); d > 0 {
		parts = append(parts, fmtShortDur(d))
	}
	if r.Tokens > 0 || r.TokenReported {
		parts = append(parts, reportedTokens(r.Tokens, r.TokenReported, r.TokenPartial)+" tok")
	}
	if r.Turns > 0 {
		parts = append(parts, quantity(r.Turns, "turn"))
	}
	calls := r.ToolCalls
	if st != nil {
		calls = max(calls, st.ToolCalls)
	}
	if calls > 0 {
		parts = append(parts, quantity(calls, "tool"))
	}
	if r.ToolErrors > 0 {
		parts = append(parts, quantity(r.ToolErrors, "tool error"))
	}
	return parts
}

func tokenBreakdown(r ui.Row) string {
	u := r.Usage
	if u == nil {
		return ""
	}
	var parts []string
	if u.InputTokens > 0 {
		parts = append(parts, fmtTokens(u.InputTokens)+" in")
	}
	totalIn := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	if u.CacheReadTokens > 0 {
		pct := int((u.CacheReadTokens*100 + totalIn/2) / max(1, totalIn))
		parts = append(parts, fmt.Sprintf("%s cached (%d%% cached input)", fmtTokens(u.CacheReadTokens), pct))
	}
	if u.CacheWriteTokens > 0 {
		parts = append(parts, fmtTokens(u.CacheWriteTokens)+" cache write")
	}
	if u.OutputTokens > 0 {
		parts = append(parts, fmtTokens(u.OutputTokens)+" out")
	}
	if len(parts) == 0 {
		return ""
	}
	return "Tokens · " + strings.Join(parts, "  ·  ")
}

func logEntry(ev api.LogEvent, sc Scrubber, w, limit int) []string {
	kind, color := ev.Kind, ansiBlue
	switch {
	case ev.Error || kind == "error":
		kind, color = "error", ansiRed
	case kind == "tool_start":
		kind = "tool"
	case kind == "result":
		color = ansiGreen
	case kind == "thinking":
		color = ansiMuted
	case kind == "message":
		color = ansiPurple
	}
	prefix := ""
	if w >= 50 && !ev.T.IsZero() {
		prefix = paint(ansiMuted, ev.T.Local().Format("15:04:05")+"  ")
	}
	if w >= 26 {
		prefix += paint(color, fitPlain(sc.Text(kind), 9)+" ")
	}
	indent := visibleLen(prefix)
	summary := ev.Summary
	if summary == "" {
		summary = ev.Tool
	}
	var rows []string
	if kind == "message" || kind == "result" {
		rows = markdown(sc.Text(summary), w-indent, limit)
	} else {
		if kind == "tool" {
			color = ansiText
		}
		for _, part := range wrapProse(sc.Text(summary), w-indent) {
			if len(rows) >= limit {
				break
			}
			rows = append(rows, paint(color, part))
		}
	}
	for i, part := range rows {
		rows[i] = prefix + part
		prefix = strings.Repeat(" ", indent)
	}
	return rows
}

func agentAction(page *ui.Page, r ui.Row) string {
	if r.Activity == nil {
		return ""
	}
	a := r.Activity
	doing := a.Doing
	if a.Waiting && page != nil {
		var children []string
		for _, child := range page.Agents {
			if child.Parent == r.ID && !child.Settled {
				children = append(children, child.ID)
			}
		}
		if len(children) > 0 {
			doing = "Waiting · active children  " + strings.Join(children, ", ")
		}
	}
	if doing == "" {
		doing = a.Phase
	}
	if a.ActiveTool != "" && (a.ActiveToolSeconds >= 2 || a.ActiveToolCount > 1) {
		toolLabel := a.ActiveTool
		if a.ActiveToolCount > 1 {
			toolLabel += fmt.Sprintf(" (+%d)", a.ActiveToolCount-1)
		}
		if a.ActiveToolSeconds >= 1 {
			toolLabel += " " + fmtShortDur(time.Duration(a.ActiveToolSeconds)*time.Second)
		}
		if doing == "" {
			doing = toolLabel
		} else {
			doing += "  ·  " + toolLabel
		}
	} else if a.Quiet >= 5 {
		doing += "  ·  quiet " + fmtShortDur(time.Duration(a.Quiet)*time.Second)
	}
	if a.EditCount > 0 {
		editLabel := quantity(a.EditCount, "edit")
		if len(a.EditedFiles) > 0 {
			editLabel += " (" + a.EditedFiles[0]
			if len(a.EditedFiles) > 1 {
				editLabel += fmt.Sprintf(" +%d", len(a.EditedFiles)-1)
			}
			editLabel += ")"
		}
		if doing == "" {
			doing = editLabel
		} else {
			doing += "  ·  " + editLabel
		}
	}
	return doing
}

func formatMessageRecipient(m ui.Message) string {
	if (m.To == "peers" || m.To == "leads" || m.To == "children") && len(m.Recipients) > 0 {
		return m.To + " (" + strings.Join(m.Recipients, ", ") + ")"
	}
	if m.To != "" {
		return m.To
	}
	return strings.Join(m.Recipients, ", ")
}
