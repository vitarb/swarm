package node

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestBriefDepth3LeafSuppressionAndBudgetHeadroom(t *testing.T) {
	zero := 0
	leaf := brief(api.Assignment{
		Task:                    model.TaskSpec{ID: "leaf", MaxChildren: 6},
		EffectiveChildAllowance: &zero,
		RemainingRunBudget:      10,
	})
	if strings.Contains(leaf, "swarm spawn") || strings.Contains(leaf, "swarm pull") {
		t.Fatalf("Depth-3 leaf with EffectiveChildAllowance=0 must not receive delegation instructions:\n%s", leaf)
	}

	three := 3
	mgr := brief(api.Assignment{
		Task:                    model.TaskSpec{ID: "sub1", MaxChildren: 6},
		EffectiveChildAllowance: &three,
		RemainingRunBudget:      12,
	})
	for _, want := range []string{
		"Spawn up to 3 agents",
		"run budget: 12 remaining",
		"avoid unnecessary fan-out and keep time for integration",
	} {
		if !strings.Contains(mgr, want) {
			t.Fatalf("delegating manager brief missing %q:\n%s", want, mgr)
		}
	}
}

func TestBrief(t *testing.T) {
	const (
		intro     = `You are agent "t1" on swarm. Keep only owned edits in /workspace. Put scratch files in /tmp. No commit needed.` + "\n"
		publish   = "Share contracts or reports via /publish/.\n"
		inbox     = `If blocked, batch questions into one call: swarm ask 'question' (or swarm ask - <<'EOF' for code); lead replies arrive in /inbox/messages.md.` + "\n"
		inboxPeer = `Check /inbox/messages.md at milestones. Batch questions with swarm ask 'question' (stdin via -).` + "\n"
		report    = "Keep chatter terse; bound test commands with short timeouts and stop background servers; end with a short report: changes, files, verification.\n\n"
	)
	answer := func(task model.TaskID, extra ...string) api.PublishedRef {
		in := api.PublishedRef{Task: task, Files: []model.File{{Path: "result.md"}}}
		for _, p := range extra {
			in.Files = append(in.Files, model.File{Path: p})
		}
		return in
	}
	for _, c := range []struct {
		name string
		as   api.Assignment
		want string
	}{
		{"plain", api.Assignment{}, intro + publish + inbox + report},
		{
			"one from with its answer",
			api.Assignment{From: []api.ResultRef{{Task: "a1"}}, Inputs: []api.PublishedRef{answer("a1", "notes.txt")}},
			intro + "/workspace already contains the changes of agent \"a1\"; its final report is at /inputs/a1/result.md.\n" +
				publish + inbox + report,
		},
		{
			// Only paths that exist are named.
			"from without an answer",
			api.Assignment{From: []api.ResultRef{{Task: "a1"}}},
			intro + "/workspace already contains the changes of agent \"a1\".\n" + publish + inbox + report,
		},
		{
			"two from, one answer",
			api.Assignment{From: []api.ResultRef{{Task: "a1"}, {Task: "a2"}}, Inputs: []api.PublishedRef{{Task: "a1"}, answer("a2")}},
			intro + "/workspace already contains the changes of agents \"a1\" and \"a2\"; final reports are at /inputs/a2/result.md.\n" +
				publish + inbox + report,
		},
		{
			"three from",
			api.Assignment{From: []api.ResultRef{{Task: "a1"}, {Task: "a2"}, {Task: "a3"}},
				Inputs: []api.PublishedRef{answer("a1"), answer("a2"), answer("a3")}},
			intro + "/workspace already contains the changes of agents \"a1\", \"a2\" and \"a3\"; their final reports are at " +
				"/inputs/a1/result.md, /inputs/a2/result.md and /inputs/a3/result.md.\n" + publish + inbox + report,
		},
		{
			"refs; one published nothing",
			api.Assignment{Inputs: []api.PublishedRef{answer("r1"), {Task: "r2"}, {Task: "r3", Files: []model.File{{Path: "x/y.txt"}}}}},
			intro + "The reports and files published by agents \"r1\" and \"r3\" are under /inputs/r1/ and /inputs/r3/.\n" +
				publish + inbox + report,
		},
		{
			"may delegate one",
			api.Assignment{Task: model.TaskSpec{MaxChildren: 1}},
			intro + publish + inboxPeer +
				"Spawn up to 1 agent via swarm spawn/plan (inherits /workspace). Specify outcome, ownership and acceptance checks for independent work. Work concurrently. Use swarm wait, swarm inspect <id> handoff and swarm pull <id>.\n" +
				"Pull incrementally. Audit requirements, callers and failure paths. Fix gaps, verify once, stop servers, report concisely.\n\n",
		},
		{
			"from, ref and delegation",
			api.Assignment{
				Task:   model.TaskSpec{MaxChildren: 2},
				From:   []api.ResultRef{{Task: "a1"}},
				Inputs: []api.PublishedRef{answer("a1"), answer("r1")},
			},
			intro + "/workspace already contains the changes of agent \"a1\"; its final report is at /inputs/a1/result.md.\n" +
				"The reports and files published by agent \"r1\" are under /inputs/r1/.\n" +
				publish + inboxPeer +
				"Spawn up to 2 agents via swarm spawn/plan (inherits /workspace). Specify outcome, ownership and acceptance checks for independent work. Work concurrently. Use swarm wait, swarm inspect <id> handoff and swarm pull <id>.\n" +
				"Pull incrementally. Audit requirements, callers and failure paths. Fix gaps, verify once, stop servers, report concisely.\n\n",
		},
		{
			"writable retry with partial patch",
			api.Assignment{PrevAttempt: 2, PrevPatch: &model.File{Path: "diff.patch"}, PrevResult: &model.File{Path: "result.md"}},
			intro + "Previous attempt (#2) left partial outputs under /inputs/_prev/ (/inputs/_prev/diff.patch and /inputs/_prev/result.md); " +
				"inspect them or run `git apply /inputs/_prev/diff.patch` instead of starting from scratch.\n" +
				publish + inbox + report,
		},
		{
			"writable retry without a patch",
			api.Assignment{PrevAttempt: 3, PrevResult: &model.File{Path: "result.md"}},
			intro + "Previous attempt (#3) left partial outputs under /inputs/_prev/ (/inputs/_prev/result.md); inspect them before starting over.\n" +
				publish + inbox + report,
		},
		{
			"writable retry with a published file named diff.patch is not apply-able",
			api.Assignment{PrevAttempt: 4, PrevPublished: []model.File{{Path: "diff.patch/notes.md"}, {Path: "result.md/x.txt"}}},
			intro + "Previous attempt (#4) left partial outputs under /inputs/_prev/ (/inputs/_prev/published/diff.patch/notes.md and " +
				"/inputs/_prev/published/result.md/x.txt); inspect them before starting over.\n" +
				publish + inbox + report,
		},
		{
			"writable retry escapes control characters in published names",
			api.Assignment{PrevAttempt: 5, PrevPublished: []model.File{{Path: "a\nb.txt"}, {Path: "c\td"}}},
			intro + "Previous attempt (#5) left partial outputs under /inputs/_prev/ (/inputs/_prev/published/a\\x0ab.txt and " +
				"/inputs/_prev/published/c\\x09d); inspect them before starting over.\n" +
				publish + inbox + report,
		},
		{
			"writable retry lists many files with a cap",
			api.Assignment{PrevAttempt: 1,
				PrevPatch:     &model.File{Path: "diff.patch"},
				PrevResult:    &model.File{Path: "result.md"},
				PrevPublished: []model.File{{Path: "notes.md"}, {Path: "extra.txt"}, {Path: "more.bin"}}},
			intro + "Previous attempt (#1) left partial outputs under /inputs/_prev/ (/inputs/_prev/diff.patch, /inputs/_prev/result.md, " +
				"/inputs/_prev/published/notes.md and +2 more); inspect them or run `git apply /inputs/_prev/diff.patch` instead of starting from scratch.\n" +
				publish + inbox + report,
		},
		{
			"read-only retry with a patch",
			api.Assignment{
				Task:        model.TaskSpec{ReadOnly: true},
				PrevAttempt: 1,
				PrevPatch:   &model.File{Path: "diff.patch"},
			},
			"You are agent \"t1\" on swarm. /workspace is a read-only copy of the repository; do not modify files there or run builds that write into /workspace.\n" +
				"Previous attempt (#1) left partial outputs under /inputs/_prev/ (/inputs/_prev/diff.patch); inspect them before starting over.\n" +
				"Write any reports or artifacts you want to hand over in /publish/.\n" +
				inbox +
				"Keep chatter terse and end with a concise findings report.\n\n",
		},
		{
			"read-only solo",
			api.Assignment{Task: model.TaskSpec{ReadOnly: true}},
			"You are agent \"t1\" on swarm. /workspace is a read-only copy of the repository; do not modify files there or run builds that write into /workspace.\n" +
				"Write any reports or artifacts you want to hand over in /publish/.\n" +
				inbox +
				"Keep chatter terse and end with a concise findings report.\n\n",
		},
		{
			"read-only delegator",
			api.Assignment{Task: model.TaskSpec{ReadOnly: true, MaxChildren: 2}},
			"You are agent \"t1\" on swarm. /workspace is a read-only copy of the repository; do not modify files there or run builds that write into /workspace.\n" +
				"Write any reports or artifacts you want to hand over in /publish/.\n" +
				inboxPeer +
				"You may start up to 2 agents with swarm spawn [--role <name>] \"task\" (inherits /workspace unless --from is set), swarm wait, and swarm inspect <id> handoff.\n" +
				"Keep chatter terse and end with a concise findings report.\n\n",
		},
		{
			"scratch read-only",
			api.Assignment{
				Task:      model.TaskSpec{ReadOnly: true},
				Workspace: model.Workspace{Deps: model.DepsNone, Scratch: true},
			},
			"You are agent \"t1\" on swarm. This is a scratch run with no repository; /workspace is empty and read-only.\n" +
				"Write any reports or artifacts you want to hand over in /publish/.\n" +
				inbox +
				"Keep chatter terse and end with a concise findings report.\n\n",
		},
		{
			"diff_base review context",
			api.Assignment{
				Task: model.TaskSpec{
					ReadOnly: true,
					DiffBase: "run_base",
					DiffInputs: []model.File{
						{Path: "diff.patch"},
						{Path: "changed_files.txt"},
					},
				},
			},
			"You are agent \"t1\" on swarm. /workspace is a read-only copy of the repository; do not modify files there or run builds that write into /workspace.\n" +
				"A diff against \"run_base\" is mounted at /inputs/_diff/diff.patch and /inputs/_diff/changed_files.txt.\n" +
				"Write any reports or artifacts you want to hand over in /publish/.\n" +
				inbox +
				"Keep chatter terse and end with a concise findings report.\n\n",
		},
		{
			"input_files mounted read-only",
			api.Assignment{
				Task: model.TaskSpec{
					ReadOnly: true,
					InputFiles: []model.File{
						{Path: "design.md"},
						{Path: "sub/cfg.toml"},
					},
				},
			},
			"You are agent \"t1\" on swarm. /workspace is a read-only copy of the repository; do not modify files there or run builds that write into /workspace.\n" +
				"Input files are mounted read-only at /inputs/_files/design.md and /inputs/_files/sub/cfg.toml.\n" +
				"Write any reports or artifacts you want to hand over in /publish/.\n" +
				inbox +
				"Keep chatter terse and end with a concise findings report.\n\n",
		},
		{
			"read-only from with diff.patch",
			api.Assignment{
				Task: model.TaskSpec{ReadOnly: true},
				From: []api.ResultRef{{Task: "a1"}},
				Inputs: []api.PublishedRef{{
					Task:  "a1",
					Files: []model.File{{Path: "result.md"}, {Path: "diff.patch"}},
				}},
			},
			"You are agent \"t1\" on swarm. /workspace is a read-only copy of the repository; do not modify files there or run builds that write into /workspace.\n" +
				"/workspace already contains the changes of agent \"a1\"; its final report is at /inputs/a1/result.md.\n" +
				"Its patch diff is at /inputs/a1/diff.patch.\n" +
				"Write any reports or artifacts you want to hand over in /publish/.\n" +
				inbox +
				"Keep chatter terse and end with a concise findings report.\n\n",
		},
		{
			"writable from includes diff.patch",
			api.Assignment{
				From: []api.ResultRef{{Task: "a1"}},
				Inputs: []api.PublishedRef{{
					Task:  "a1",
					Files: []model.File{{Path: "result.md"}, {Path: "diff.patch"}},
				}},
			},
			intro + "/workspace already contains the changes of agent \"a1\"; its final report is at /inputs/a1/result.md.\n" +
				"Its patch diff is at /inputs/a1/diff.patch.\n" +
				publish + inbox + report,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.as.Task.ID = "t1"
			got := brief(c.as)
			if got != c.want {
				t.Errorf("brief:\n%s\nwant:\n%s", got, c.want)
			}
			// Short enough to be read: the task is the prompt.
			if words := len(strings.Fields(got)); words > 150 {
				t.Errorf("%d words", words)
			}
		})
	}
	if words := len(strings.Fields(brief(api.Assignment{Task: model.TaskSpec{ID: "t1"}}))); words > 120 {
		t.Errorf("the common brief has %d words", words)
	}
}

func TestBriefWithConflicts(t *testing.T) {
	as := api.Assignment{
		Task: model.TaskSpec{ID: "integrate"},
		From: []api.ResultRef{{Task: "sim-core"}, {Task: "sim-engine"}, {Task: "ui-canvas"}},
		Inputs: []api.PublishedRef{
			{Task: "sim-core", Files: []model.File{{Path: "result.md"}}},
			{Task: "sim-engine", Files: []model.File{{Path: "result.md"}, {Path: "diff.patch"}}},
			{Task: "ui-canvas", Files: []model.File{{Path: "result.md"}}},
		},
	}
	got := briefWithConflicts(as, []demotedInput{{Task: "sim-engine", Paths: []string{"a.js", "b.js", "c.js", "d.js"}}})
	if !strings.Contains(got, `/workspace already contains the changes of agents "sim-core" and "ui-canvas"`) {
		t.Errorf("brief did not exclude demoted input from workspace list:\n%s", got)
	}
	if !strings.Contains(got, `Agent "sim-engine" conflicted in [a.js, b.js, c.js +1 more] and was NOT merged; reconcile all its changes (incl. clean files) from /inputs/sim-engine/diff.patch and /inputs/sim-engine/result.md.`) {
		t.Errorf("brief missing bounded demoted reconciliation guidance:\n%s", got)
	}
}

func TestBriefRealisticMultiInputWordBudget(t *testing.T) {
	mkInputs := func(ids ...model.TaskID) ([]api.ResultRef, []api.PublishedRef) {
		from := make([]api.ResultRef, len(ids))
		ins := make([]api.PublishedRef, len(ids))
		for i, id := range ids {
			from[i] = api.ResultRef{Task: id}
			ins[i] = api.PublishedRef{
				Task:  id,
				Files: []model.File{{Path: "result.md"}, {Path: "diff.patch"}},
			}
		}
		return from, ins
	}

	// 4-slice fused accept (2 merged + 2 conflict-demoted, with 2-commit git orientation).
	from4, ins4 := mkInputs("f1-metrics", "f2-dynamic", "f3-version", "f4-priority")
	acc4 := api.Assignment{
		Task:      model.TaskSpec{ID: "accept", Stage: "accept"},
		Base:      model.Base{Head: "b10995f13abcdef0123456789abcdef012345678", Dirty: true},
		Workspace: model.Workspace{GitBaseline: true},
		From:      from4,
		Inputs:    ins4,
	}
	got4 := briefWithOptions(acc4, []demotedInput{
		{Task: "f3-version", Paths: []string{"mux.go", "chi.go"}},
		{Task: "f4-priority", Paths: []string{"mux.go", "tree.go", "context.go", "extra.go"}},
	}, briefOptions{hasSwarmBase: true})
	for _, want := range []string{
		"git diff swarm-base..HEAD",
		"optional notes/spec under /inputs/<id>/",
		"incl. clean files",
		"+1 more",
		"audit requirements",
		"lead replies arrive in /inbox/messages.md",
	} {
		if !strings.Contains(got4, want) {
			t.Errorf("4-input fused accept brief missing %q:\n%s", want, got4)
		}
	}
	if strings.Contains(got4, "check at milestones") {
		t.Errorf("peerless accept brief should not tell agent to poll inbox at milestones:\n%s", got4)
	}
	if words := len(strings.Fields(got4)); words > 150 {
		t.Errorf("4-input fused accept brief exceeded 150 words (%d):\n%s", words, got4)
	}

	// 4-slice fused accept with _index.json, _conflicts/manifest.json, and AutoChecks stays <= 150 words.
	acc4Idx := acc4
	acc4Idx.AutoChecks = []api.CheckRef{
		{Name: "unit", Command: "go test ./...", Required: true},
		{Name: "lint", Command: "go vet ./...", Required: false},
	}
	got4Idx := briefWithOptions(acc4Idx, []demotedInput{
		{Task: "f3-version", Paths: []string{"mux.go", "chi.go"}},
		{Task: "f4-priority", Paths: []string{"mux.go", "tree.go", "context.go", "extra.go"}},
	}, briefOptions{hasSwarmBase: true, hasIndex: true, hasConflictsManifest: true})
	for _, want := range []string{
		"/inputs/_index.json",
		"/inputs/_conflicts/manifest.json",
		"Batch independent reads/searches in parallel",
		"post-run auto-checks: unit, lint (opt)",
	} {
		if !strings.Contains(got4Idx, want) {
			t.Errorf("Iter3 4-input brief missing %q:\n%s", want, got4Idx)
		}
	}
	if words := len(strings.Fields(got4Idx)); words > 150 {
		t.Errorf("Iter3 4-input brief exceeded 150 words (%d):\n%s", words, got4Idx)
	}

	// 6-slice fused accept (all 6 merged, with 2-commit git orientation).
	from6, ins6 := mkInputs("s1-core", "s2-raft", "s3-transport", "s4-cluster", "s5-watch", "s6-tests")
	acc6 := api.Assignment{
		Task:      model.TaskSpec{ID: "accept", Stage: "accept"},
		Base:      model.Base{Head: "b10995f13abcdef0123456789abcdef012345678"},
		Workspace: model.Workspace{GitBaseline: true},
		From:      from6,
		Inputs:    ins6,
	}
	got6 := briefWithOptions(acc6, nil, briefOptions{hasSwarmBase: true, hasIndex: true})
	if words := len(strings.Fields(got6)); words > 150 {
		t.Errorf("6-input fused accept brief exceeded 150 words (%d):\n%s", words, got6)
	}

	// Parallel builder with SkipChecks=true, GitBaseline=true, and peers.
	b := api.Assignment{
		Task:      model.TaskSpec{ID: "f1-metrics", Stage: "build", SkipChecks: true},
		Base:      model.Base{Head: "b10995f13abcdef0123456789abcdef012345678"},
		Workspace: model.Workspace{GitBaseline: true},
		PeerCount: 3,
		Peers:     []api.PeerRef{{ID: "f2-dynamic"}, {ID: "f3-version"}, {ID: "f4-priority"}},
	}
	gotB := brief(b)
	if !strings.Contains(gotB, "Add concise persistent tests for owned behavior") || !strings.Contains(gotB, "focused package tests") || !strings.Contains(gotB, "extra toolchains") {
		t.Errorf("builder SkipChecks brief missing persistent test/focused guidance:\n%s", gotB)
	}
	if words := len(strings.Fields(gotB)); words > 150 {
		t.Errorf("builder brief exceeded 150 words (%d):\n%s", words, gotB)
	}
}

func TestBriefWithPeersWordBudget(t *testing.T) {
	peers := []api.PeerRef{
		{ID: "w2", Title: "implement authentication middleware handlers with tests"},
		{ID: "w3", Title: "wire configuration parsing and error metrics"},
		{ID: "w4", Title: "update web ui dashboard"},
		{ID: "w5", Title: "update tui monitor"},
		{ID: "w6", Title: "extra five"},
	}
	as := api.Assignment{
		Task: model.TaskSpec{ID: "w1", MaxChildren: 2},
		From: []api.ResultRef{{Task: "a1"}},
		Inputs: []api.PublishedRef{
			{Task: "a1", Files: []model.File{{Path: "result.md"}}},
			{Task: "r1", Files: []model.File{{Path: "plan.md"}}},
		},
		PeerCount: 20,
		Peers:     peers,
	}
	got := brief(as)
	if !strings.Contains(got, `Peers: w2, w3, w4 (+17). Coordinate with swarm message <id> 'request' or swarm message peers 'change'.`) {
		t.Fatalf("unexpected delegator peer brief:\n%s", got)
	}
	if words := len(strings.Fields(got)); words > 150 {
		t.Fatalf("delegator peer brief exceeded 150 words (%d):\n%s", words, got)
	}

	as.Task.MaxChildren = 0
	got = brief(as)
	if !strings.Contains(got, `Peers: w2, w3, w4, w5 (+16). Coordinate with swarm message <id> 'request' or swarm message peers 'change'.`) {
		t.Fatalf("unexpected worker peer brief:\n%s", got)
	}
	if words := len(strings.Fields(got)); words > 150 {
		t.Fatalf("worker peer brief exceeded 150 words (%d):\n%s", words, got)
	}
}

// TestSanitizeDisplayEscapesUnicodeControls: filenames shown in the brief
// escape every Unicode control character (C0/C1), bidirectional and other
// format controls (unicode.Cf), and the Unicode line/paragraph separators,
// so no published name can inject lines or reorder the prompt's display.
func TestSanitizeDisplayEscapesUnicodeControls(t *testing.T) {
	for in, want := range map[string]string{
		"ok.txt":       "ok.txt",
		"café.txt":     "café.txt",
		"a\nb.txt":     `a\x0ab.txt`,
		"c\td":         `c\x09d`,
		"bell\u0007":   `bell\x07`,
		"del\u007f":    `del\x7f`,
		"nel\u0085":    `nel\x85`, // C1 control
		"esc\u009b":    `esc\x9b`,
		"soft\u00adhy": `soft\xadhy`,  // soft hyphen (Cf)
		"zw\u200bsp":   `zw\u200bsp`,  // zero-width space (Cf)
		"bi\u202edir":  `bi\u202edir`, // right-to-left override (Cf)
		"ls\u2028ep":   `ls\u2028ep`,  // U+2028 LINE SEPARATOR
		"ps\u2029ar":   `ps\u2029ar`,  // U+2029 PARAGRAPH SEPARATOR
	} {
		if got := sanitizeDisplay(in); got != want {
			t.Errorf("sanitizeDisplay(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBriefEscapesUnicodeControlsInPrevNames: the retry brief shows a
// published filename with Unicode controls, bidi controls and line
// separators escaped, never as raw runes that a terminal would act on.
func TestBriefEscapesUnicodeControlsInPrevNames(t *testing.T) {
	as := api.Assignment{PrevAttempt: 2, PrevPublished: []model.File{{Path: "a\u2028b\u202ec.txt"}}}
	got := brief(as)
	if !strings.Contains(got, `/inputs/_prev/published/a\u2028b\u202ec.txt`) {
		t.Fatalf("retry brief does not escape the Unicode controls:\n%s", got)
	}
	if strings.ContainsAny(got, "\u2028\u2029\u202e") {
		t.Fatalf("retry brief passed a raw control rune through:\n%q", got)
	}
}

func TestBriefShortDeadline(t *testing.T) {
	for _, tc := range []struct {
		sec  int
		want string
	}{
		{0, ""},
		{1, "Task limit 1s. Publish useful output early."},
		{20, "Task limit 20s. Publish useful output early."},
		{300, "Task limit 300s. Publish useful output early."},
		{301, ""},
	} {
		as := api.Assignment{Task: model.TaskSpec{ID: "p1", Resources: model.Resources{TimeoutSeconds: tc.sec}}}
		got := brief(as)
		if tc.want == "" {
			if strings.Contains(got, "Task limit ") {
				t.Fatalf("timeout=%d should not emit deadline line:\n%s", tc.sec, got)
			}
		} else {
			if !strings.Contains(got, tc.want) {
				t.Fatalf("timeout=%d missing %q:\n%s", tc.sec, tc.want, got)
			}
			if words := len(strings.Fields(got)); words > 150 {
				t.Fatalf("timeout=%d exceeded 150-word cap (%d):\n%s", tc.sec, words, got)
			}
		}
	}
}

func TestBriefIncludesNodeBriefNotes(t *testing.T) {
	as := api.Assignment{Task: model.TaskSpec{ID: "t1"}}
	note := "Local reference CLI on PATH: docs-cli search <query>."
	got := briefWithOptions(as, nil, briefOptions{briefNotes: []string{note}})
	if !strings.Contains(got, note+"\n") {
		t.Fatalf("brief missing node brief_note:\n%s", got)
	}
}

func TestBriefPeerCommunicationScope(t *testing.T) {
	as := api.Assignment{
		Task:      model.TaskSpec{ID: "wire", Kind: model.KindAgent, Stage: "build", SkipChecks: true},
		Peers:     []api.PeerRef{{ID: "limiter"}},
		Workspace: model.Workspace{GitBaseline: true},
	}
	untracked := brief(as)
	for _, want := range []string{"swarm message <id>", "Board posting requires a track"} {
		if !strings.Contains(untracked, want) {
			t.Errorf("untracked worker missing %q:\n%s", want, untracked)
		}
	}
	if strings.Contains(untracked, "swarm note") {
		t.Errorf("untracked worker was told to post to the board:\n%s", untracked)
	}
	as.Task.Track = "limits"
	as.BoardWritable = true
	tracked := briefWithOptions(as, nil, briefOptions{hasBoard: true})
	for _, want := range []string{`Track "limits"`, "swarm note", "--notify", "/inputs/_board.md", "swarm message <id>"} {
		if !strings.Contains(tracked, want) {
			t.Errorf("tracked worker missing %q:\n%s", want, tracked)
		}
	}
	if words := len(strings.Fields(tracked)); words > 150 {
		t.Errorf("brief with board and active peers exceeded 150 words (%d):\n%s", words, tracked)
	}
}
