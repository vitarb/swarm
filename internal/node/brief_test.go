package node

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestBrief(t *testing.T) {
	const (
		intro   = `You are agent "t1" on swarm. Work in /workspace (private repo copy); leave only owned changes there—put scratch stubs/tests in /tmp (no need to commit).` + "\n"
		publish = "Put reusable contracts, test scripts or reports to hand over in /publish/.\n"
		inbox   = `Messages arrive in /inbox/messages.md; check at milestones. If blocked, batch questions into one call: swarm ask 'question' (or swarm ask - <<'EOF' for code).` + "\n"
		report  = "Keep chatter terse; bound test commands with short timeouts and stop background servers; end with a short report: changes, files, verification.\n\n"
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
			intro + publish + inbox +
				"You may start up to 1 agent with swarm spawn [--role <name>] \"task\" (inherits /workspace unless --from is set), swarm status --json, swarm wait, swarm inspect <id> diff|result|files [path], and swarm pull <id>.\n" +
				report,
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
				publish + inbox +
				"You may start up to 2 agents with swarm spawn [--role <name>] \"task\" (inherits /workspace unless --from is set), swarm status --json, swarm wait, swarm inspect <id> diff|result|files [path], and swarm pull <id>.\n" +
				report,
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
				inbox +
				"You may start up to 2 agents with swarm spawn [--role <name>] \"task\" (inherits /workspace unless --from is set), swarm status --json, swarm wait, and swarm inspect <id> diff|result|files [path].\n" +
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
			"clean writable from omits redundant diff.patch",
			api.Assignment{
				From: []api.ResultRef{{Task: "a1"}},
				Inputs: []api.PublishedRef{{
					Task:  "a1",
					Files: []model.File{{Path: "result.md"}, {Path: "diff.patch"}},
				}},
			},
			intro + "/workspace already contains the changes of agent \"a1\"; its final report is at /inputs/a1/result.md.\n" +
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
	got := briefWithConflicts(as, []demotedInput{{Task: "sim-engine", Paths: []string{"src/sim/types.js"}}})
	if !strings.Contains(got, `/workspace already contains the changes of agents "sim-core" and "ui-canvas"`) {
		t.Errorf("brief did not exclude demoted input from workspace list:\n%s", got)
	}
	if !strings.Contains(got, `Agent "sim-engine" conflicted with earlier inputs in [src/sim/types.js] and was NOT merged into /workspace; reconcile its changes from /inputs/sim-engine/diff.patch`) {
		t.Errorf("brief missing demoted reconciliation guidance:\n%s", got)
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
	if !strings.Contains(got, `Peers: w2, w3, w4 (+17); swarm message peers 'note'.`) {
		t.Fatalf("unexpected delegator peer brief:\n%s", got)
	}
	if words := len(strings.Fields(got)); words > 150 {
		t.Fatalf("delegator peer brief exceeded 150 words (%d):\n%s", words, got)
	}

	as.Task.MaxChildren = 0
	got = brief(as)
	if !strings.Contains(got, `Peers: w2, w3, w4, w5 (+16); swarm message peers 'note' or swarm inspect <id> result.`) {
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
