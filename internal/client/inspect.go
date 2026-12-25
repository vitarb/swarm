package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Inspection limits.
const (
	defaultMaxBytes = 60000
	// UnlimitedMaxBytes disables truncation in Inspect (pass --max-bytes -1 on the CLI;
	// CLI `inspect diff` and explicit `inspect files PATH` use it automatically when
	// --max-bytes is omitted).
	UnlimitedMaxBytes = -1
	stderrTail        = 4000 // bytes of stderr appended to the log of an attempt that did not end done
)

// Inspect shows one aspect of an agent in full.
func (s *Session) Inspect(ctx context.Context, r InspectRequest) (*Inspection, error) {
	view := r.View
	if view == "" {
		view = ViewStatus
	}
	if !slices.Contains(Views, view) {
		return nil, fmt.Errorf("no view %q; views are %s", view, strings.Join(Views, ", "))
	}
	if r.Attempt < 0 {
		return nil, fmt.Errorf("attempt must be >= 1 (got %d)", r.Attempt)
	}
	if r.Live && view != ViewDiff {
		return nil, errors.New("live is only supported with view diff")
	}
	if r.Stat && view != ViewDiff {
		return nil, errors.New("stat is only supported with view diff")
	}
	max := r.MaxBytes
	if max == 0 {
		max = defaultMaxBytes
	} else if max < 0 {
		max = UnlimitedMaxBytes
	}
	filter := s.inspectable
	if view == ViewHistory {
		filter = s.visible
	}
	id, err := TargetID(r.ID, r.Run)
	if err != nil {
		return nil, err
	}
	f, _, err := s.lookupReadOnly(ctx, id, filter)
	if err != nil {
		return nil, err
	}
	var a *model.Attempt
	if r.Attempt > 0 {
		for _, cand := range f.task.Attempts {
			if cand.N == r.Attempt {
				a = cand
				break
			}
		}
		if a == nil {
			return nil, fmt.Errorf("%s has no attempt %d (it has %d attempts)", r.ID, r.Attempt, len(f.task.Attempts))
		}
	} else {
		a = f.view.Run.Deciding(f.task)
	}
	switch view {
	case ViewHandoff:
		return s.handoffView(ctx, f, a, max)
	case ViewStatus:
		ag := s.agentOf(ctx, f)
		return &Inspection{Agent: &ag, Attempts: attempts(f.view, f.task, s.now())}, nil
	case ViewPrompt:
		spec := f.task.Spec
		if r.Attempt > 0 && a != nil {
			spec = f.task.SpecAt(a.SpecRev)
		}
		if spec.Prompt == "" {
			return &Inspection{Text: fmt.Sprintf("%s has no stored prompt", f.task.Spec.ID)}, nil
		}
		return s.artifactView(ctx, spec.Prompt, max)
	case ViewDiff:
		if r.Live && a != nil && a.Active() && a.Lost == nil {
			resp, err := s.api.LiveDiff(ctx, f.view.Run.ID, f.task.Spec.ID, r.Attempt)
			if err != nil {
				return nil, s.serverErr(err)
			}
			if resp.Diff == "" {
				return &Inspection{Text: fmt.Sprintf("%s has no uncommitted workspace changes yet", f.task.Spec.ID)}, nil
			}
			if r.Stat {
				return cutEnd(formatDiffStat(resp.Diff, resp.Truncated, resp.Bytes), max), nil
			}
			in := cutEnd(resp.Diff, max)
			if resp.Truncated && !in.Truncated {
				in.Truncated = true
				in.Bytes = resp.Bytes
			} else if resp.Truncated && resp.Bytes > in.Bytes {
				in.Bytes = resp.Bytes
			}
			return in, nil
		}
		if a == nil || a.Result == nil || a.Result.Patch == nil || a.Result.Patch.Bytes == 0 {
			return &Inspection{Text: noOutput(f.task, "changed nothing")}, nil
		}
		if r.Stat {
			text, _, err := s.artifact(ctx, a.Result.Patch.Digest, 0)
			if err != nil {
				return nil, s.serverErr(err)
			}
			return cutEnd(formatDiffStat(text, false, 0), max), nil
		}
		return s.artifactView(ctx, a.Result.Patch.Digest, max)
	case ViewResult:
		if a == nil || a.Result == nil || a.Result.Result == "" {
			return &Inspection{Text: noOutput(f.task, "gave no answer")}, nil
		}
		return s.artifactView(ctx, a.Result.Result, max)
	case ViewLog:
		return s.logView(ctx, f.task, a, max, r.Verbose)
	case ViewChecks:
		return s.checksView(ctx, f, max)
	case ViewHistory:
		return s.historyView(f.view, max), nil
	}
	return s.filesView(ctx, f.task, a, r.Path, max)
}

// TargetID qualifies a bare agent id with an explicit run, or reports the
// conflict when the id already names a different run. It is the shared rule
// behind --run across CLI and MCP commands.
func TargetID(id, run string) (string, error) {
	if run == "" {
		return id, nil
	}
	if runPart, _, ok := strings.Cut(id, "/"); ok {
		if runPart != run {
			return "", fmt.Errorf("agent %q belongs to run %q, not run %q given with --run", id, runPart, run)
		}
		return id, nil
	}
	return run + "/" + id, nil
}

// noOutput says why a view of an agent is empty.
func noOutput(t *model.Task, done string) string {
	if t.State.Terminal() {
		return fmt.Sprintf("%s %s (%s)", t.Spec.ID, done, t.State)
	}
	return fmt.Sprintf("%s is %s; nothing yet", t.Spec.ID, t.State)
}

// artifactView reads an artifact, cut at its end.
func (s *Session) artifactView(ctx context.Context, d model.Digest, max int) (*Inspection, error) {
	text, _, err := s.artifact(ctx, d, 0)
	if err != nil {
		return nil, s.serverErr(err)
	}
	return cutEnd(text, max), nil
}

// attempts lists every attempt's spec, execution metadata, and outcome.
func attempts(v *api.RunView, t *model.Task, now time.Time) []Attempt {
	run := v.Run
	out := []Attempt{}
	for _, a := range t.Attempts {
		spec := t.SpecAt(a.SpecRev)
		baseCommit := run.Base.Commit
		if spec.Base != nil && spec.Base.Commit != "" {
			baseCommit = spec.Base.Commit
		}
		var effBase string
		if !run.Spec.Workspace.Scratch && baseCommit != "" {
			effBase = shortCommit(baseCommit)
		}
		var demoted []string
		for _, d := range a.Demoted {
			demoted = append(demoted, string(d))
		}
		resolvedModel := a.ResolvedModel(spec)
		requestedModel := ""
		if a.Model != "" && a.Model != spec.Model {
			requestedModel = spec.Model
		}
		at := Attempt{
			N:              a.N,
			ID:             string(a.ID),
			SpecRev:        a.SpecRev,
			Cause:          a.Cause,
			Role:           spec.Role,
			Harness:        spec.Harness,
			Model:          resolvedModel,
			RequestedModel: requestedModel,
			Effort:         spec.Effort,
			CPU:            spec.Resources.CPU,
			MemoryMiB:      spec.Resources.MemoryMiB,
			TimeoutSeconds: spec.Resources.TimeoutSeconds,
			EffectiveBase:  effBase,
			Demoted:        demoted,
			Node:           string(a.Node),
			Phase:          string(a.Phase),
			Outcome:        string(a.Phase),
			CreatedAt:      a.Created,
			PlacedAt:       a.Placed,
			StartedAt:      a.Started,
			FinishedAt:     a.Finished,
		}
		if !a.Placed.IsZero() && !a.Created.IsZero() {
			qms := max(int64(0), a.Placed.Sub(a.Created).Milliseconds())
			at.QueueMS = &qms
		}
		if a.Lost != nil {
			at.Lost = true
			lt := a.Lost.Time
			at.LostAt = &lt
		}
		live := v.Live[a.ID]
		if r := a.Result; r != nil {
			at.Outcome = string(r.Outcome)
			at.Exit = r.Exit
			if r.Error != nil {
				at.ErrorCode = r.Error.Code
			}
			if r.Outcome != model.OutcomeDone {
				why := failure(outcomeState(r.Outcome), a, spec.Resources)
				if why != string(r.Outcome) && (r.Exit == nil || why != fmt.Sprintf("exit %d", *r.Exit)) {
					at.Reason = why // more than the outcome and exit say
				}
			}
			if !a.Started.IsZero() {
				dms := r.Metrics.DurationMS
				if dms == 0 && !a.Finished.IsZero() {
					dms = max(int64(0), a.Finished.Sub(a.Started).Milliseconds())
				}
				at.DurationMS = &dms
				at.Seconds = int(dms / 1000)
			}
			at.Turns = r.Metrics.Turns
			at.ToolCalls = r.Metrics.ToolCalls
			at.ToolErrors = r.Metrics.ToolErrors
			at.MetricsPartial = r.Metrics.Partial
			if r.Metrics.CPUSeconds > 0 {
				cpu := r.Metrics.CPUSeconds
				at.CPUSeconds = &cpu
			}
			if r.Metrics.PeakMemoryMiB > 0 {
				mem := r.Metrics.PeakMemoryMiB
				at.PeakMemoryMiB = &mem
			}
			if a.HasPatch() {
				at.PatchSHA = string(r.Patch.Digest)
			}
			if r.Result != "" {
				at.ResultSHA = string(r.Result)
			}
			if len(r.Published) > 0 {
				at.Published = make([]string, len(r.Published))
				for i, pf := range r.Published {
					at.Published[i] = pf.Path
				}
			}
		} else if a.Active() {
			if !a.Started.IsZero() && !now.IsZero() {
				dms := max(int64(0), now.Sub(a.Started).Milliseconds())
				at.DurationMS = &dms
				at.Seconds = int(dms / 1000)
			}
			p := live.Progress
			at.Turns = p.Turns
			at.ToolCalls = p.ToolCalls
			at.ToolErrors = p.ToolErrors
			if p.CPUSeconds > 0 {
				cpu := p.CPUSeconds
				at.CPUSeconds = &cpu
				at.MetricsPartial = true
			}
			if p.PeakMemoryMiB > 0 {
				mem := p.PeakMemoryMiB
				at.PeakMemoryMiB = &mem
				at.MetricsPartial = true
			}
			if p.Turns > 0 || p.ToolCalls > 0 || p.ToolErrors > 0 {
				at.MetricsPartial = true
			}
		}
		u, partial, reported := api.AttemptUsage(spec.Harness, a, live)
		at.Tokens, at.TokenPartial, at.TokenReported = u.Total(), partial, reported
		if reported || u.NonZero() {
			at.Usage = &u
		}
		if a.Lost != nil && at.Reason == "" {
			at.Reason = "its node lost it"
		}
		out = append(out, at)
	}
	return out
}

func outcomeState(o model.Outcome) model.TaskState { return model.TaskState(o) }

// logView renders the attempt's stream log, and its stderr tail when the
// attempt did not end done. It is cut at its start, so the end always shows.
func (s *Session) logView(ctx context.Context, t *model.Task, a *model.Attempt, max int, verbose bool) (*Inspection, error) {
	if a == nil {
		return &Inspection{Text: noOutput(t, "never ran")}, nil
	}
	raw, err := s.log(ctx, a.ID, api.LogStream)
	if err != nil {
		return nil, err
	}
	text := renderLogWithOptions(raw, verbose)
	attemptDone := a.Result != nil && a.Result.Outcome == model.OutcomeDone
	switch {
	case text != "":
	case a.Started.IsZero() && (a.Result != nil || t.State.Terminal()):
		text = fmt.Sprintf("%s never started (%s)\n", t.Spec.ID, t.State)
	case a.Result != nil || t.State.Terminal():
		text = "(no activity recorded)\n"
	default:
		text = "(no activity recorded yet)\n"
	}
	if !attemptDone {
		if errLog, err := s.log(ctx, a.ID, api.LogStderr); err == nil && len(bytes.TrimSpace(errLog)) > 0 {
			if len(errLog) > stderrTail {
				errLog = errLog[len(errLog)-stderrTail:]
			}
			text += "--- stderr ---\n" + string(errLog)
		}
	}
	in := &Inspection{Text: text}
	if max > 0 && len(text) > max {
		in.Text, in.Truncated, in.Bytes = cutStart(text, max), true, int64(len(text))
	}
	return in, nil
}

// log reads a whole attempt log. A log the server has not received is empty.
func (s *Session) log(ctx context.Context, a model.AttemptID, name string) ([]byte, error) {
	var buf bytes.Buffer
	_, _, err := s.api.GetLog(ctx, a, name, 0, 0, &buf)
	var ae *api.Error
	if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, s.serverErr(err)
	}
	return buf.Bytes(), nil
}

// checksView shows the output of the agent's checks, failed ones first.
func (s *Session) checksView(ctx context.Context, f found, max int) (*Inspection, error) {
	run := f.view.Run
	var tasks []*model.Task
	for _, id := range run.Order {
		c := run.Tasks[id]
		if c.Spec.Kind == model.KindCheck && slices.Contains(c.Spec.From, f.task.Spec.ID) {
			tasks = append(tasks, c)
		}
	}
	if len(tasks) == 0 {
		if run.Spec.Workspace.Scratch {
			return &Inspection{Text: "no checks run on scratch runs (workspace: \"none\")"}, nil
		}
		if f.task.State != model.StateDone {
			return &Inspection{Text: fmt.Sprintf("%s is %s; checks run once it is done", f.task.Spec.ID, f.task.State)}, nil
		}
		return &Inspection{Text: "no checks ran on " + string(f.task.Spec.ID) + "; checks are set in swarm.toml [checks.<name>]"}, nil
	}
	failed := func(t *model.Task) bool { return t.State.Terminal() && t.State != model.StateDone }
	slices.SortStableFunc(tasks, func(a, b *model.Task) int {
		switch fa, fb := failed(a), failed(b); {
		case fa && !fb:
			return -1
		case fb && !fa:
			return 1
		}
		return 0
	})
	var b strings.Builder
	for _, c := range tasks {
		a := run.Deciding(c)
		name := c.Spec.Check
		if name == "" {
			name = string(c.Spec.ID)
		}
		check := projectCheck(f.view, c)
		status := check.State
		if c.State == model.StateDone {
			status = "passed"
		}
		if check.Exit != nil {
			status += fmt.Sprintf(" (exit %d)", *check.Exit)
		}
		fmt.Fprintf(&b, "== %s: %s — %s\n", name, status, c.Spec.Command)
		if check.Reason != "" {
			fmt.Fprintln(&b, check.Reason)
		}
		if a == nil || a.Node == "" {
			continue
		}
		var out []byte
		if a.Result != nil && a.Result.Check != nil && a.Result.Check.Log != "" {
			text, _, err := s.artifact(ctx, a.Result.Check.Log, max)
			if err != nil {
				return nil, s.serverErr(err)
			}
			out = []byte(text)
		} else {
			var err error
			if out, err = s.log(ctx, a.ID, api.LogOutput); err != nil {
				return nil, err
			}
		}
		b.Write(out)
		if len(out) > 0 && out[len(out)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	return cutEnd(b.String(), max), nil
}

// filesView lists what the agent published, or shows one file.
func (s *Session) filesView(ctx context.Context, t *model.Task, a *model.Attempt, path string, max int) (*Inspection, error) {
	var files []model.File
	if a != nil && a.Result != nil {
		files = a.Result.Published
	}
	if path == "" {
		in := &Inspection{Files: []File{}}
		for _, f := range files {
			in.Files = append(in.Files, File{Path: f.Path, Size: f.Size})
		}
		if len(files) == 0 {
			in.Text = noOutput(t, "published no files")
		}
		return in, nil
	}
	path = strings.TrimPrefix(path, "/publish/")
	for _, f := range files {
		if f.Path == path {
			return s.artifactView(ctx, f.Digest, max)
		}
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Path)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%s published no files", t.Spec.ID)
	}
	return nil, fmt.Errorf("%s published no %q; it published %s", t.Spec.ID, path, strings.Join(names, ", "))
}

func cutEnd(text string, max int) *Inspection {
	if max < 0 || len(text) <= max {
		return &Inspection{Text: text}
	}
	return &Inspection{Text: text[:max], Truncated: true, Bytes: int64(len(text))}
}

// cutStart keeps the last max bytes, starting at a line boundary when one is
// near.
func cutStart(text string, max int) string {
	tail := text[len(text)-max:]
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i < max/2 {
		tail = tail[i+1:]
	}
	return tail
}

type diffStatEntry struct {
	oldPath string
	newPath string
	renamed bool
	binary  bool
	ins     int
	del     int
}

func (e diffStatEntry) displayPath() string {
	if e.renamed && e.oldPath != "" && e.newPath != "" && e.oldPath != e.newPath {
		return e.oldPath + " => " + e.newPath
	}
	if e.newPath != "" {
		return e.newPath
	}
	return e.oldPath
}

// formatDiffStat summarizes a unified git diff into compact per-file +/- lines
// and a total summary line so Leads can inspect patch shape in a few hundred
// bytes without pulling the full diff body.
func formatDiffStat(diffText string, sourceTruncated bool, sourceBytes int64) string {
	if strings.TrimSpace(diffText) == "" {
		return "(empty diff)"
	}
	var entries []diffStatEntry
	var cur *diffStatEntry
	inHunk := false
	seenGitHeader := false

	startEntry := func(oldPath, newPath string) {
		entries = append(entries, diffStatEntry{oldPath: oldPath, newPath: newPath})
		cur = &entries[len(entries)-1]
		inHunk = false
	}

	for _, rawLine := range strings.Split(diffText, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if rest, ok := strings.CutPrefix(line, "diff --git "); ok {
			seenGitHeader = true
			oldP, newP := parseGitDiffHeaderPaths(rest)
			startEntry(oldP, newP)
			continue
		}
		if !seenGitHeader {
			if p, ok := strings.CutPrefix(line, "--- "); ok && !inHunk {
				oldP := cleanDiffPath(p, "a/")
				if cur == nil || cur.newPath != "" || cur.ins > 0 || cur.del > 0 {
					startEntry(oldP, "")
				} else {
					cur.oldPath = oldP
				}
				continue
			}
			if p, ok := strings.CutPrefix(line, "+++ "); ok && !inHunk {
				newP := cleanDiffPath(p, "b/")
				if cur == nil {
					startEntry("", newP)
				} else if newP != "" {
					cur.newPath = newP
				}
				continue
			}
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			inHunk = true
			continue
		}
		if !inHunk {
			switch {
			case strings.HasPrefix(line, "rename from "):
				cur.oldPath = cleanDiffPath(strings.TrimPrefix(line, "rename from "), "")
				cur.renamed = true
			case strings.HasPrefix(line, "rename to "):
				cur.newPath = cleanDiffPath(strings.TrimPrefix(line, "rename to "), "")
				cur.renamed = true
			case strings.HasPrefix(line, "--- "):
				if p := cleanDiffPath(strings.TrimPrefix(line, "--- "), "a/"); p != "" {
					cur.oldPath = p
				}
			case strings.HasPrefix(line, "+++ "):
				if p := cleanDiffPath(strings.TrimPrefix(line, "+++ "), "b/"); p != "" {
					cur.newPath = p
				}
			case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
				cur.binary = true
			}
			continue
		}
		if strings.HasPrefix(line, "+") {
			cur.ins++
		} else if strings.HasPrefix(line, "-") {
			cur.del++
		}
	}

	if len(entries) == 0 {
		return "(no file changes parsed)"
	}

	maxWidth := 0
	totalIns, totalDel := 0, 0
	paths := make([]string, len(entries))
	for i, e := range entries {
		p := e.displayPath()
		if p == "" {
			p = "(unknown)"
		}
		paths[i] = p
		if len(p) > maxWidth {
			maxWidth = len(p)
		}
		totalIns += e.ins
		totalDel += e.del
	}
	if maxWidth > 60 {
		maxWidth = 60
	}

	var b strings.Builder
	for i, e := range entries {
		p := paths[i]
		pad := max(1, maxWidth-len(p)+1)
		if e.binary {
			fmt.Fprintf(&b, "%s%s| Bin\n", p, strings.Repeat(" ", pad))
		} else {
			fmt.Fprintf(&b, "%s%s| +%d -%d\n", p, strings.Repeat(" ", pad), e.ins, e.del)
		}
	}
	noun := "files"
	if len(entries) == 1 {
		noun = "file"
	}
	fmt.Fprintf(&b, "%d %s changed, +%d -%d", len(entries), noun, totalIns, totalDel)
	if sourceTruncated {
		fmt.Fprintf(&b, "\n(partial: computed from truncated live diff, %d of %d bytes)", len(diffText), sourceBytes)
	}
	return b.String()
}

func parseGitDiffHeaderPaths(rest string) (string, string) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", ""
	}
	// Handle quoted git paths like `"a/dir/with space.go" "b/dir/with space.go"`.
	if strings.HasPrefix(rest, `"`) {
		aTok, tail, ok := splitQuotedToken(rest)
		if ok {
			bTok, _, _ := splitQuotedToken(strings.TrimSpace(tail))
			return cleanDiffPath(aTok, "a/"), cleanDiffPath(bTok, "b/")
		}
	}
	// Standard unquoted `a/<old> b/<new>`: split on ` b/` (handles spaces inside paths
	// when the second path has the `b/` prefix).
	if idx := strings.LastIndex(rest, " b/"); idx >= 0 {
		return cleanDiffPath(rest[:idx], "a/"), cleanDiffPath(rest[idx+1:], "b/")
	}
	parts := strings.Fields(rest)
	if len(parts) >= 2 {
		return cleanDiffPath(parts[0], "a/"), cleanDiffPath(parts[1], "b/")
	}
	return cleanDiffPath(rest, "a/"), ""
}

func splitQuotedToken(s string) (tok, rest string, ok bool) {
	if !strings.HasPrefix(s, `"`) {
		f, r, _ := strings.Cut(s, " ")
		return f, r, f != ""
	}
	esc := false
	for i := 1; i < len(s); i++ {
		if esc {
			esc = false
			continue
		}
		if s[i] == '\\' {
			esc = true
			continue
		}
		if s[i] == '"' {
			return s[:i+1], s[i+1:], true
		}
	}
	return s, "", false
}

func cleanDiffPath(raw, prefix string) string {
	s := strings.TrimSpace(raw)
	// Strip optional tab timestamp suffix on plain unified diff headers.
	if i := strings.IndexByte(s, '\t'); i >= 0 {
		s = s[:i]
	}
	if s == "/dev/null" {
		return ""
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2 {
		if u, err := strconv.Unquote(s); err == nil {
			s = u
		} else {
			s = s[1 : len(s)-1]
		}
	}
	if prefix != "" {
		s = strings.TrimPrefix(s, prefix)
	}
	return s
}
