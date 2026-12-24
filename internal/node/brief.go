package node

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// resultFile and diffFile are the names under which the server hands over a
// finished input's final answer and patch, next to the files it published.
const (
	resultFile = "result.md"
	diffFile   = "diff.patch"
)

// demotedInput records a From input that conflicted during --from-conflict=ref
// materialization and was left under /inputs/<task>/ instead of /workspace.
type demotedInput struct {
	Task      model.TaskID
	Commit    model.GitHash
	MergeBase model.GitHash
	Paths     []string
}

type briefOptions struct {
	hasSwarmBase         bool
	prevPatchApplyable   bool
	hasIndex             bool
	hasConflictsManifest bool
	hasBoard             bool
	mountedInputs        []string
	mountedInputsTotal   int
	briefNotes           []string
}

// brief is what an agent reads before its task: who it is, where its
// deliverable goes, what it builds on, how to reach the others and, only
// when it may delegate, how. Plain sentences, one topic per line; the task
// text follows after a blank line.
func brief(as api.Assignment) string {
	return briefWithOptions(as, nil, briefOptions{prevPatchApplyable: len(as.From) == 0})
}

func briefWithConflicts(as api.Assignment, demoted []demotedInput) string {
	return briefWithOptions(as, demoted, briefOptions{prevPatchApplyable: len(as.From) == 0})
}

func briefWithOptions(as api.Assignment, demoted []demotedInput, opts briefOptions) string {
	hasSwarmBase := opts.hasSwarmBase
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	switch {
	case as.Workspace.Scratch && as.Task.ReadOnly:
		line(`You are agent %q on swarm. This is a scratch run with no repository; /workspace is empty and read-only.`, as.Task.ID)
	case as.Workspace.Scratch:
		line(`You are agent %q on swarm. This is a scratch run with no repository; /workspace is an empty scratch directory.`, as.Task.ID)
	case as.Task.ReadOnly:
		line(`You are agent %q on swarm. /workspace is a read-only copy of the repository; do not modify files there or run builds that write into /workspace.`, as.Task.ID)
	default:
		line(`You are agent %q on swarm. Work in /workspace (private repo copy); leave only owned changes there—put scratch stubs/notes in /tmp (no need to commit).`, as.Task.ID)
	}
	if !as.Workspace.Scratch && as.Workspace.GitBaseline {
		baseOrigin := "the run base"
		origin := "the materialized workspace"
		if as.Base.Head != "" {
			short := string(as.Base.Head)
			if len(short) > 12 {
				short = short[:12]
			}
			origin = "source " + short
			if as.Base.Dirty {
				origin += " (+ dirty tree)"
			}
			baseOrigin = origin
		}
		if hasSwarmBase {
			if as.Task.ReadOnly {
				line(`Git in /workspace has 2 synthetic commits (swarm-base=%s, HEAD=merged): inspect upstream changes with git diff swarm-base..HEAD or /inputs/.`, baseOrigin)
			} else {
				line(`Git in /workspace has 2 synthetic commits (swarm-base=%s, HEAD=merged): git diff swarm-base..HEAD for upstream; git diff HEAD and git status --short for yours.`, baseOrigin)
			}
		} else {
			if len(as.From) > len(demoted) {
				origin += " and merged inputs"
			}
			if as.Task.ReadOnly {
				line(`Git HEAD in /workspace is a synthetic one-commit baseline derived from %s; prior git history is unavailable (inspect upstream patches under /inputs/).`, origin)
			} else {
				line(`Git HEAD in /workspace is a synthetic one-commit baseline derived from %s; prior git history is unavailable (use git diff HEAD and git status --short for your edits, and /inputs/ for upstream patches).`, origin)
			}
		}
	}
	demotedSet := map[model.TaskID]bool{}
	for _, d := range demoted {
		demotedSet[d.Task] = true
	}
	from := map[model.TaskID]bool{}
	var built []string
	for _, f := range as.From {
		if demotedSet[f.Task] {
			continue
		}
		from[f.Task] = true
		built = append(built, string(f.Task))
	}
	var reports, diffs, refs, refDirs []string
	for _, in := range as.Inputs {
		switch {
		case from[in.Task]:
			if slices.ContainsFunc(in.Files, func(f model.File) bool { return f.Path == resultFile }) {
				reports = append(reports, path.Join("/inputs", string(in.Task), resultFile))
			}
			if slices.ContainsFunc(in.Files, func(f model.File) bool { return f.Path == diffFile }) {
				diffs = append(diffs, path.Join("/inputs", string(in.Task), diffFile))
			}
		case !from[in.Task] && !demotedSet[in.Task] && len(in.Files) > 0:
			refs = append(refs, string(in.Task))
			refDirs = append(refDirs, "/inputs/"+string(in.Task)+"/")
		}
	}
	combinedFromDiffs := false
	switch {
	case len(built) == 0:
	case hasSwarmBase && opts.hasIndex:
		line(`/workspace merges %s; see /inputs/_index.json for paths/specs (skip merged diff.patch unless checking attribution).`, agents(built))
		combinedFromDiffs = true
	case !hasSwarmBase && opts.hasIndex:
		line(`/workspace merges %s; see /inputs/_index.json and /inputs/<id>/{result.md,diff.patch}.`, agents(built))
		combinedFromDiffs = true
	case hasSwarmBase && len(built) == 1:
		// Authoritative view is git diff swarm-base..HEAD; avoid nudging agents
		// to re-read merged patches on top of the live diff.
		line(`/workspace already contains the changes of %s (optional notes/spec under /inputs/%s/).`, agents(built), built[0])
		combinedFromDiffs = true
	case hasSwarmBase && len(built) >= 2:
		line(`/workspace already contains the changes of %s (optional notes/spec under /inputs/<id>/).`, agents(built))
		combinedFromDiffs = true
	case len(built) >= 2 && len(reports) == len(built) && len(diffs) == len(built):
		line(`/workspace already contains the changes of %s (reports/patches: /inputs/<id>/{result.md,diff.patch}).`, agents(built))
		combinedFromDiffs = true
	case len(built) >= 4 && len(reports) == len(built) && len(diffs) == 0:
		line(`/workspace already contains the changes of %s; their final reports are under /inputs/<id>/result.md.`, agents(built))
	case len(reports) == 0:
		line(`/workspace already contains the changes of %s.`, agents(built))
	case len(built) == 1:
		line(`/workspace already contains the changes of %s; its final report is at %s.`, agents(built), reports[0])
	case len(reports) == len(built):
		line(`/workspace already contains the changes of %s; their final reports are at %s.`, agents(built), and(reports))
	default:
		line(`/workspace already contains the changes of %s; final reports are at %s.`, agents(built), and(reports))
	}
	if !combinedFromDiffs {
		if len(diffs) == 1 {
			line(`Its patch diff is at %s.`, diffs[0])
		} else if len(diffs) > 1 {
			line(`Their patch diffs are at %s.`, and(diffs))
		}
	}
	if len(demoted) == 1 {
		d := demoted[0]
		if opts.hasConflictsManifest {
			line(`Agent %q conflicted in [%s] and was NOT merged; reconcile all changes (incl. clean files) via /inputs/_conflicts/manifest.json.`,
				d.Task, formatConflictPaths(d.Paths))
		} else {
			line(`Agent %q conflicted in [%s] and was NOT merged; reconcile all its changes (incl. clean files) from /inputs/%s/diff.patch and /inputs/%s/result.md.`,
				d.Task, formatConflictPaths(d.Paths), d.Task, d.Task)
		}
	} else if len(demoted) > 1 {
		entries := make([]string, len(demoted))
		for i, d := range demoted {
			entries[i] = fmt.Sprintf("%q [%s]", d.Task, formatConflictPaths(d.Paths))
		}
		if opts.hasConflictsManifest {
			line(`Unmerged conflicts (reconcile all changes, incl. clean files, via /inputs/_conflicts/manifest.json): %s.`,
				strings.Join(entries, "; "))
		} else {
			line(`Unmerged conflicts (reconcile all changes, incl. clean files, from /inputs/<id>/{diff.patch,result.md}): %s.`,
				strings.Join(entries, "; "))
		}
	}
	if len(as.Task.DiffInputs) > 0 {
		diffPaths := make([]string, 0, len(as.Task.DiffInputs))
		for _, f := range as.Task.DiffInputs {
			diffPaths = append(diffPaths, path.Join("/inputs/_diff", sanitizeDisplay(f.Path)))
		}
		if as.Task.DiffBase != "" {
			line(`A diff against %q is mounted at %s.`, as.Task.DiffBase, and(diffPaths))
		} else {
			line(`Diff context is mounted at %s.`, and(diffPaths))
		}
	}
	if len(as.Task.InputFiles) > 0 {
		const maxShown = 4
		shown := make([]string, 0, min(maxShown, len(as.Task.InputFiles)))
		for i, f := range as.Task.InputFiles {
			if i >= maxShown {
				break
			}
			shown = append(shown, path.Join("/inputs/_files", sanitizeDisplay(f.Path)))
		}
		if extra := len(as.Task.InputFiles) - len(shown); extra > 0 {
			shown = append(shown, fmt.Sprintf("+%d more under /inputs/_files/", extra))
		}
		if len(as.Task.InputFiles) == 1 {
			line(`An input file is mounted read-only at %s.`, shown[0])
		} else {
			line(`Input files are mounted read-only at %s.`, and(shown))
		}
	}
	if as.PrevAttempt > 0 && (as.PrevPatch != nil || as.PrevResult != nil || len(as.PrevPublished) > 0) {
		shown := make([]string, 0, min(3, prevOutputCount(as)))
		if as.PrevPatch != nil {
			shown = append(shown, path.Join("/inputs/_prev", diffFile))
		}
		if as.PrevResult != nil {
			shown = append(shown, path.Join("/inputs/_prev", resultFile))
		}
		for _, f := range as.PrevPublished {
			if len(shown) >= 3 {
				break
			}
			shown = append(shown, path.Join("/inputs/_prev", prevPublishedDir, sanitizeDisplay(f.Path)))
		}
		if extra := prevOutputCount(as) - len(shown); extra > 0 {
			shown = append(shown, fmt.Sprintf("+%d more", extra))
		}
		// Only an explicitly captured, start-tree-relative workspace patch
		// (PrevPatch with prevPatchApplyable) may be recommended for `git apply`;
		// base-relative patches on a From retry or published files are
		// inspection-only so upstream edits are never double-applied.
		if !as.Task.ReadOnly && as.PrevPatch != nil && opts.prevPatchApplyable {
			line("Previous attempt (#%d) left partial outputs under /inputs/_prev/ (%s); inspect them or run `git apply /inputs/_prev/%s` instead of starting from scratch.", as.PrevAttempt, and(shown), diffFile)
		} else {
			line(`Previous attempt (#%d) left partial outputs under /inputs/_prev/ (%s); inspect them before starting over.`, as.PrevAttempt, and(shown))
		}
	}
	if len(refs) > 0 {
		line(`The reports and files published by %s are under %s.`, agents(refs), and(refDirs))
	}
	if len(as.OptionalInputs) > 0 {
		parts := make([]string, 0, len(as.OptionalInputs))
		for _, opt := range as.OptionalInputs {
			switch {
			case opt.Disposition == model.OptCancelled:
				parts = append(parts, fmt.Sprintf("%q (cancelled)", opt.Task))
			case len(opt.Files) == 0 || opt.Disposition == model.OptAbsent:
				parts = append(parts, fmt.Sprintf("%q (no output)", opt.Task))
			default:
				names := make([]string, 0, min(3, len(opt.Files)))
				for i, f := range opt.Files {
					if i >= 3 {
						break
					}
					names = append(names, sanitizeDisplay(f.Path))
				}
				if extra := len(opt.Files) - len(names); extra > 0 {
					names = append(names, fmt.Sprintf("+%d more", extra))
				}
				label := ""
				if opt.Disposition == model.OptPartial {
					label = ", partial"
				}
				parts = append(parts, fmt.Sprintf("%q (/inputs/%s/: %s%s)", opt.Task, opt.Task, strings.Join(names, ", "), label))
			}
		}
		line(`Optional inputs: %s; proceed independently if missing or partial.`, strings.Join(parts, "; "))
	}
	if opts.hasBoard {
		line(`Shared peer observations are at /inputs/_board.md; verify relevant claims against source or tests.`)
	}
	if len(opts.mountedInputs) > 0 {
		total := opts.mountedInputsTotal
		if total < len(opts.mountedInputs) {
			total = len(opts.mountedInputs)
		}
		if extra := total - len(opts.mountedInputs); extra > 0 {
			line(`Mounted in /inputs/ (%d files; all /inputs/_* listed): %s, +%d more.`, total, strings.Join(opts.mountedInputs, ", "), extra)
		} else {
			line(`Mounted in /inputs/ (exact): %s. Do not probe unlisted /inputs/ paths.`, strings.Join(opts.mountedInputs, ", "))
		}
	}
	if as.Task.ReadOnly {
		line(`Write any reports or artifacts you want to hand over in /publish/.`)
	} else {
		line(`Put reusable contracts, test scripts or reports to hand over in /publish/.`)
	}
	canDelegate := as.Task.MaxChildren
	if as.EffectiveChildAllowance != nil {
		canDelegate = *as.EffectiveChildAllowance
	}
	if len(as.Peers) > 0 || canDelegate > 0 {
		line(`Messages arrive in /inbox/messages.md; check at milestones. If blocked, batch questions into one call: swarm ask 'question' (or swarm ask - <<'EOF' for code).`)
	} else {
		line(`If blocked, batch questions into one call: swarm ask 'question' (or swarm ask - <<'EOF' for code); lead replies arrive in /inbox/messages.md.`)
	}
	if len(as.Peers) > 0 {
		if canDelegate > 0 {
			line(`Peers: %s; swarm message peers 'note'.`, formatPeers(as.Peers, as.PeerCount, maxBriefPeers))
		} else {
			line(`Peers: %s; swarm message peers 'note' or swarm inspect <id> result.`, formatPeers(as.Peers, as.PeerCount, maxBriefPeers+1))
		}
	}
	if as.BoardWritable {
		line(`Share verified cross-task facts with: swarm note 'path: fact; evidence' [--warning] (skip status updates).`)
	}
	if n := canDelegate; n > 0 {
		noun := "agents"
		if n == 1 {
			noun = "agent"
		}
		budgetHint := ""
		if as.RemainingRunBudget > 0 {
			budgetHint = fmt.Sprintf(" (run budget: %d remaining; avoid unnecessary fan-out and keep time for integration)", as.RemainingRunBudget)
		}
		if as.Task.ReadOnly {
			line(`You may start up to %d %s%s with swarm spawn [--role <name>] "task" (inherits /workspace unless --from is set), swarm status --json, swarm wait, and swarm inspect <id> diff|result|files [path].`, n, noun, budgetHint)
		} else {
			line(`Spawn up to %d %s%s via swarm spawn/plan (inherits /workspace), wait, inspect, swarm pull <id>: delegate independent slices with verbatim requirements (flag out-of-scope needs); while running, audit your code.`, n, noun, budgetHint)
		}
	}
	if sec := as.Task.Resources.TimeoutSeconds; sec > 0 && sec <= 300 {
		line(`Task limit %ds. Publish useful output early.`, sec)
	} else if sec > 300 {
		line(`Deadline in /inbox/deadline.json; finish and write /publish/ outputs before timeout.`)
	}
	for _, note := range opts.briefNotes {
		if n := strings.TrimSpace(note); n != "" {
			line(`%s`, sanitizeDisplay(n))
		}
	}
	switch {
	case as.Task.ReadOnly:
		if opts.hasIndex {
			line(`Keep chatter terse; batch independent reads/searches in parallel and end with a concise findings report.`)
		} else {
			line(`Keep chatter terse and end with a concise findings report.`)
		}
	case as.Task.SkipChecks:
		line(`Keep chatter terse; add concise persistent tests for owned behavior, run only focused package tests with short timeouts (skip unrelated subpackages and extra toolchains), stop background servers; end with a terse 4-bullet handoff: requirements/symbols, tests added, focused verification results, caveats.`)
	case canDelegate > 0 && len(as.AutoChecks) > 0:
		line(`Pull incrementally; reconcile every requirement across pulled and own diffs (callers, failure paths), fix gaps, run targeted checks (auto-checks: %s), stop servers, report concisely.`, formatAutoChecks(as.AutoChecks))
	case canDelegate > 0:
		line(`Pull incrementally; reconcile every requirement across pulled and own diffs (callers, failure paths), fix gaps, verify once, stop servers, report concisely.`)
	case as.Task.Stage == "accept" && len(as.AutoChecks) > 0:
		line(`Batch independent reads/searches in parallel; audit requirements, conflicts, shared interfaces, fix root causes, run targeted checks (post-run auto-checks: %s), stop servers, report concisely.`, formatAutoChecks(as.AutoChecks))
	case as.Task.Stage == "accept":
		line(`Batch independent reads/searches in parallel; audit requirements, conflicts, shared interfaces, fix root causes, run focused tests then final verification once (parallel suites when safe), stop servers, report concisely.`)
	case len(as.AutoChecks) > 0:
		line(`Keep chatter terse; run targeted regressions with short timeouts (post-run auto-checks: %s), stop background servers; end with a short report: changes, files, verification.`, formatAutoChecks(as.AutoChecks))
	default:
		line(`Keep chatter terse; bound test commands with short timeouts and stop background servers; end with a short report: changes, files, verification.`)
	}
	b.WriteString("\n")
	return b.String()
}

// prevOutputCount is how many files the prior attempt left, mounted or not.
func prevOutputCount(as api.Assignment) int {
	n := len(as.PrevPublished)
	if as.PrevPatch != nil {
		n++
	}
	if as.PrevResult != nil {
		n++
	}
	return n
}

// sanitizeDisplay escapes control characters (C0/C1 incl. newlines, tabs,
// DEL), bidirectional and other format controls, and the Unicode line and
// paragraph separators in a displayed path, so a published filename cannot
// inject extra lines into the prompt or reorder its display.
func sanitizeDisplay(p string) string {
	if strings.IndexFunc(p, needEscape) < 0 {
		return p
	}
	var b strings.Builder
	for _, r := range p {
		if needEscape(r) {
			if r <= 0xFF {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// needEscape reports whether a rune must be escaped in a displayed path: any
// Unicode control character, any bidirectional/format control (unicode.Cf),
// or the line/paragraph separators U+2028/U+2029 (a terminal renders them as
// real line breaks even though Go does not split on them).
func needEscape(r rune) bool {
	switch r {
	case '\u2028', '\u2029':
		return true
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

// agents names one or more agents in a sentence.
func agents(ids []string) string {
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = fmt.Sprintf("%q", id)
	}
	if len(ids) == 1 {
		return "agent " + quoted[0]
	}
	return "agents " + and(quoted)
}

// and joins a list as prose: "a", "a and b", "a, b and c".
func and(items []string) string {
	if len(items) <= 1 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

const (
	maxBriefPeers         = 3
	maxBriefConflictPaths = 3
)

func formatConflictPaths(paths []string) string {
	shown := min(len(paths), maxBriefConflictPaths)
	out := make([]string, shown)
	for i := range shown {
		out[i] = sanitizeDisplay(paths[i])
	}
	s := strings.Join(out, ", ")
	if extra := len(paths) - shown; extra > 0 {
		s += fmt.Sprintf(" +%d more", extra)
	}
	return s
}

func formatAutoChecks(checks []api.CheckRef) string {
	const limit = 4
	shown := min(len(checks), limit)
	parts := make([]string, shown)
	for i := range shown {
		label := sanitizeDisplay(checks[i].Name)
		if !checks[i].Required {
			label += " (opt)"
		}
		parts[i] = label
	}
	s := strings.Join(parts, ", ")
	if extra := len(checks) - shown; extra > 0 {
		s += fmt.Sprintf(" +%d more", extra)
	}
	return s
}

func formatPeers(peers []api.PeerRef, total, limit int) string {
	shown := min(len(peers), limit)
	parts := make([]string, shown)
	for i := range shown {
		parts[i] = string(peers[i].ID)
	}
	out := strings.Join(parts, ", ")
	if total < len(peers) {
		total = len(peers)
	}
	if extra := total - shown; extra > 0 {
		out += fmt.Sprintf(" (+%d)", extra)
	}
	return out
}
