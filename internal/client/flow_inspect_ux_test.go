package client

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestSpawnFlowResourcesPrecedenceAndStructuralAcceptPrompt(t *testing.T) {
	e := newEnv(t, map[string]string{"app.txt": "base\n"})
	writeFile(t, filepath.Join(e.repo, "swarm.toml"), `
[roles.worker]
harness = "claude"
model = "local-worker"

[roles.architect]
harness = "codex"
model = "frontier-accept"
`)
	lead := openWorktree(e, e.repo, "lead-flow-res")

	prev, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:           "implement-accept",
		Task:           "Harden distributed state machine",
		Preview:        true,
		CPU:            4,
		MemoryMiB:      8192,
		TimeoutSeconds: 1800,
		StepResources: map[string]FlowResources{
			"accept": {CPU: 8, MemoryMiB: 16384, TimeoutSeconds: 2400},
		},
		Slices: []FlowSlice{
			{ID: "raft", Role: "architect", Task: "Fix Raft lock nesting", CPU: 6, MemoryMiB: 12288},
			{ID: "watch", Role: "worker", Task: "Fix WATCH visibility"},
		},
	})
	if err != nil {
		t.Fatalf("SpawnFlow preview: %v", err)
	}
	if len(prev.Tasks) != 3 {
		t.Fatalf("tasks = %d, want 3 (2 slices -> fused accept)", len(prev.Tasks))
	}
	// Slice override beats flow defaults; omitted slice timeout inherits flow default.
	sRaft := prev.Tasks[0]
	if sRaft.Role != "architect" || sRaft.CPU != 6 || sRaft.MemoryMiB != 12288 || sRaft.TimeoutSeconds != 1800 {
		t.Fatalf("raft slice preview = %+v, want role=architect cpu=6 mem=12288 timeout=1800", sRaft)
	}
	// Worker slice inherits flow defaults.
	sWatch := prev.Tasks[1]
	if sWatch.Role != "worker" || sWatch.CPU != 4 || sWatch.MemoryMiB != 8192 || sWatch.TimeoutSeconds != 1800 {
		t.Fatalf("watch slice preview = %+v, want role=worker cpu=4 mem=8192 timeout=1800", sWatch)
	}
	// Fused accept takes step_resources over flow defaults.
	st := prev.Tasks[2]
	if st.CPU != 8 || st.MemoryMiB != 16384 || st.TimeoutSeconds != 2400 {
		t.Fatalf("step %s preview = %+v, want cpu=8 mem=16384 timeout=2400", st.ID, st)
	}

	// Unknown or obsolete steps in step_resources fail fast.
	for _, badStep := range []string{"review", "integrate"} {
		if _, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
			Flow:          "implement-accept",
			Task:          "Harden",
			Preview:       true,
			StepResources: map[string]FlowResources{badStep: {CPU: 8}},
		}); err == nil || !strings.Contains(err.Error(), `has no step "`+badStep+`"`) {
			t.Fatalf("invalid step_resources %q err = %v, want unknown step error", badStep, err)
		}
	}

	// Launch real flow and verify upgraded structural accept prompt and slice integrator hint.
	res, err := lead.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:          "implement-accept",
		Task:          "Harden distributed state machine",
		Prefix:        "h1",
		CPU:           4,
		StepResources: map[string]FlowResources{"accept": {CPU: 8, MemoryMiB: 16384, TimeoutSeconds: 2400}},
		Slices:        []FlowSlice{{ID: "raft", Role: "architect", Task: "Fix Raft lock nesting"}},
	})
	if err != nil {
		t.Fatalf("SpawnFlow launch: %v", err)
	}
	accPrompt, err := lead.Inspect(e.ctx, InspectRequest{Run: res.Run, ID: "h1-accept", View: ViewPrompt})
	if err != nil {
		t.Fatalf("inspect accept prompt: %v", err)
	}
	for _, want := range []string{"structural concurrency", "supporting files outside the initial slice diff", "Fix Raft lock nesting"} {
		if !strings.Contains(accPrompt.Text, want) {
			t.Errorf("accept prompt missing %q:\n%s", want, accPrompt.Text)
		}
	}
	slicePrompt, err := lead.Inspect(e.ctx, InspectRequest{Run: res.Run, ID: "h1-raft", View: ViewPrompt})
	if err != nil {
		t.Fatalf("inspect slice prompt: %v", err)
	}
	if !strings.Contains(slicePrompt.Text, "delivers to active and queued siblings") {
		t.Errorf("slice prompt missing peers active/queued guidance:\n%s", slicePrompt.Text)
	}
}

func TestInspectUnlimitedMaxBytesAndRunMessages(t *testing.T) {
	e := newEnv(t, map[string]string{"big.txt": "base\n"})
	e.startNode("n1")
	lead := openWorktree(e, e.repo, "lead-inspect-msg")

	// Produce a patch larger than 60,000 bytes (FAKE_WRITE:path:content).
	largePayload := strings.Repeat("x", 70000)
	ag, err := lead.Spawn(e.ctx, SpawnRequest{
		ID:      "big",
		Harness: "fake",
		Task:    "FAKE_SLEEP:1\nFAKE_WRITE:big.txt:" + largePayload + "\nFAKE_RESULT:wrote big",
	})
	if err != nil {
		t.Fatalf("Spawn big: %v", err)
	}
	if _, err := lead.Message(e.ctx, MessageRequest{
		Run:  ag.Run,
		To:   ag.ID,
		Text: "hello from lead",
	}); err != nil {
		t.Fatalf("lead.Message: %v", err)
	}
	w, err := lead.Wait(e.ctx, WaitRequest{IDs: []string{ag.ID}, All: true, TimeoutSeconds: 30})
	if err != nil || w.TimedOut {
		t.Fatalf("Wait big: %+v (%v)", w, err)
	}

	// Default MaxBytes == 0 truncates at 60000 (protects MCP context windows).
	capped, err := lead.Inspect(e.ctx, InspectRequest{Run: ag.Run, ID: ag.ID, View: ViewDiff})
	if err != nil {
		t.Fatalf("Inspect capped diff: %v", err)
	}
	if !capped.Truncated || len(capped.Text) != defaultMaxBytes || capped.Bytes <= defaultMaxBytes {
		t.Fatalf("capped diff: truncated=%v len=%d bytes=%d", capped.Truncated, len(capped.Text), capped.Bytes)
	}

	// UnlimitedMaxBytes (-1) returns the complete patch untruncated.
	full, err := lead.Inspect(e.ctx, InspectRequest{Run: ag.Run, ID: ag.ID, View: ViewDiff, MaxBytes: UnlimitedMaxBytes})
	if err != nil {
		t.Fatalf("Inspect unlimited diff: %v", err)
	}
	if full.Truncated || int64(len(full.Text)) != capped.Bytes {
		t.Fatalf("unlimited diff: truncated=%v len=%d want=%d", full.Truncated, len(full.Text), capped.Bytes)
	}

	// Stat: true summarizes the 70 KB patch into a compact per-file diffstat.
	stat, err := lead.Inspect(e.ctx, InspectRequest{Run: ag.Run, ID: ag.ID, View: ViewDiff, Stat: true})
	if err != nil {
		t.Fatalf("Inspect diff stat: %v", err)
	}
	if stat.Truncated || !strings.Contains(stat.Text, "big.txt | +1 -1") || !strings.Contains(stat.Text, "1 file changed, +1 -1") {
		t.Fatalf("unexpected diffstat: truncated=%v text=%q", stat.Truncated, stat.Text)
	}
	if _, err := lead.Inspect(e.ctx, InspectRequest{Run: ag.Run, ID: ag.ID, View: ViewResult, Stat: true}); err == nil || !strings.Contains(err.Error(), "view diff") {
		t.Fatalf("stat with non-diff view err = %v, want view diff error", err)
	}

	// Close the run and verify Session.Messages reads recorded messages on a closed run.
	if _, err := lead.CloseRun(e.ctx, CloseRunRequest{Run: ag.Run, Reason: "done"}); err != nil {
		t.Fatalf("CloseRun: %v", err)
	}

	allMsgs, err := lead.Messages(e.ctx, MessagesRequest{Run: ag.Run})
	if err != nil {
		t.Fatalf("Messages closed run: %v", err)
	}
	if allMsgs.Run != ag.Run || len(allMsgs.Messages) != 1 || allMsgs.Messages[0].Body != "hello from lead" {
		t.Fatalf("Messages = %+v", allMsgs)
	}
	filtered, err := lead.Messages(e.ctx, MessagesRequest{Run: ag.Run, Task: "other-task"})
	if err != nil || len(filtered.Messages) != 0 {
		t.Fatalf("filtered Messages = %+v (%v), want 0", filtered, err)
	}
	matched, err := lead.Messages(e.ctx, MessagesRequest{Run: ag.Run, Task: ag.ID, Limit: 1})
	if err != nil || len(matched.Messages) != 1 {
		t.Fatalf("matched Messages = %+v (%v), want 1", matched, err)
	}
}

func TestFormatDiffStat(t *testing.T) {
	if got := formatDiffStat("   \n", false, 0); got != "(empty diff)" {
		t.Fatalf("empty diffstat = %q", got)
	}
	patch := strings.Join([]string{
		"diff --git a/cmd/app.go b/cmd/app.go",
		"index 1111111..2222222 100644",
		"--- a/cmd/app.go",
		"+++ b/cmd/app.go",
		"@@ -1,3 +1,4 @@",
		" package main",
		"-var old = 1",
		"+var cur = 2",
		"+var extra = 3",
		"diff --git a/old.go b/new.go",
		"similarity index 90%",
		"rename from old.go",
		"rename to new.go",
		"--- a/old.go",
		"+++ b/new.go",
		"@@ -1 +1 @@",
		"-a",
		"+b",
		`diff --git "a/dir/with space.txt" "b/dir/with space.txt"`,
		"deleted file mode 100644",
		`--- "a/dir/with space.txt"`,
		"+++ /dev/null",
		"@@ -1,2 +0,0 @@",
		"-line1",
		"-line2",
		"diff --git a/img.png b/img.png",
		"new file mode 100644",
		"Binary files /dev/null and b/img.png differ",
	}, "\n")

	got := formatDiffStat(patch, false, 0)
	for _, want := range []string{
		"cmd/app.go",
		"| +2 -1",
		"old.go => new.go",
		"| +1 -1",
		"dir/with space.txt",
		"| +0 -2",
		"img.png",
		"| Bin",
		"4 files changed, +3 -4",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("diffstat missing %q:\n%s", want, got)
		}
	}

	partial := formatDiffStat(patch, true, 9999)
	if !strings.Contains(partial, "(partial: computed from truncated live diff,") || !strings.Contains(partial, "of 9999 bytes)") {
		t.Fatalf("partial live diffstat missing truncation caveat:\n%s", partial)
	}
}

func TestBatchCapacityWarnings(t *testing.T) {
	free4 := 4
	busy0 := 0
	nodes := []api.NodeView{{
		ID:    "node-a",
		State: api.NodeReady,
		Info: api.NodeInfo{
			Harnesses:     map[string]api.HarnessStatus{"pi": {Installed: true, Ready: true, Models: []string{"local/coder-small"}}},
			ModelTopology: map[string]api.ModelTopology{"local/coder-small": {Slots: []string{"0"}}},
		},
	}}
	econ := &api.EconomicsResponse{
		Candidates: []api.CandidateEconomics{{
			Node:     "node-a",
			Harness:  "pi",
			Model:    "local/coder-small",
			Locality: "local",
			Capacity: api.CandidateCapacity{
				InferenceState:     api.ModelReady,
				InferenceSlots:     4,
				InferenceBusy:      &busy0,
				EffectiveFreeSlots: &free4,
			},
		}},
	}
	specs := make([]model.TaskSpec, 6)
	for i := range specs {
		specs[i] = model.TaskSpec{
			ID:      model.TaskID("art" + string(rune('a'+i))),
			Kind:    model.KindAgent,
			Harness: "pi",
			Model:   "local/coder-small",
		}
	}
	// Hold one and make one dependent -> only 4 concurrent ready root tasks, fitting 4 slots.
	specs[4].Hold = true
	specs[5].From = []model.TaskID{"arta"}
	if got := batchCapacityWarnings(specs, nodes, econ); len(got) != 0 {
		t.Fatalf("4 ready tasks on 4 free slots should not warn, got %v", got)
	}
	// Make all 6 concurrent ready root tasks -> exceeds 4 free slots (~2 waves).
	specs[4].Hold = false
	specs[5].From = nil
	got := batchCapacityWarnings(specs, nodes, econ)
	if len(got) != 1 || !strings.Contains(got[0], "6 concurrent ready task(s) exceed 4 bounded warm local free slot(s)") || !strings.Contains(got[0], "~2 waves") {
		t.Fatalf("unexpected batchCapacityWarnings: %v", got)
	}
}

func TestApplyBatchAllSettledDedupAndSkipConflicts(t *testing.T) {
	e := newEnv(t, map[string]string{"shared.txt": "base\n"})
	e.startNode("n1")
	lead := openWorktree(e, e.repo, "lead-batch-apply")

	batch, err := lead.SpawnBatch(e.ctx, SpawnBatchRequest{
		Tasks: []BatchTaskSpec{
			{ID: "a1", Harness: "fake", Task: "FAKE_WRITE:a.txt:from-a1\nFAKE_RESULT:ok"},
			{ID: "a2", Harness: "fake", From: []string{"a1"}, Task: "FAKE_WRITE:b.txt:from-a2\nFAKE_RESULT:ok"},
			{ID: "c1", Harness: "fake", Task: "FAKE_WRITE:shared.txt:branch-1\nFAKE_RESULT:ok"},
			{ID: "c2", Harness: "fake", Task: "FAKE_WRITE:shared.txt:branch-2\nFAKE_RESULT:ok"},
		},
	})
	if err != nil {
		t.Fatalf("SpawnBatch: %v", err)
	}
	w, err := lead.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 30})
	if err != nil || w.TimedOut {
		t.Fatalf("Wait: %+v (%v)", w, err)
	}

	// Preview receipts behave like real ones, including implicit inputs.
	targets := map[string]ApplyTarget{}
	for _, ag := range w.Settled {
		if ag.Patch != nil {
			targets[ag.ID] = ApplyTarget{ID: ag.ID, ExpectedSHA: ag.Patch.SHA}
		}
	}
	for _, ids := range [][]string{{"a1", "a2", "a1"}, {"a2", "a1"}} {
		req := ApplyBatchRequest{Run: batch.Run, DryRun: true}
		for _, id := range ids {
			req.Targets = append(req.Targets, targets[id])
		}
		partial, err := lead.ApplyBatch(e.ctx, req)
		if err == nil || partial == nil || len(partial.Applied) != len(ids)-1 || partial.Failed == nil || partial.Failed.ID != "a1" || !strings.Contains(partial.Failed.Reason, "already applied") {
			t.Fatalf("preview %v: %+v %v", ids, partial, err)
		}
		if len(ids) == 3 {
			r := partial.Applied[1].Result
			if len(r.Includes) != 0 || !slices.Equal(r.Paths, []string{"b.txt"}) {
				t.Fatalf("preview repeated earlier input: %+v", r)
			}
		}
	}

	// c1 and c2 each merge cleanly into the original checkout. A preview
	// must see the conflict in sequence, even when we skip it and continue.
	dry, err := lead.ApplyBatch(e.ctx, ApplyBatchRequest{
		Run: batch.Run, AllSettled: true, SkipConflicts: true, DryRun: true,
	})
	if err != nil || len(dry.Applied) != 2 || len(dry.Skipped) != 1 || dry.Skipped[0].ID != "c2" {
		t.Fatalf("preview: %+v %v", dry, err)
	}
	if b, err := os.ReadFile(filepath.Join(e.repo, "shared.txt")); err != nil || string(b) != "base\n" {
		t.Fatalf("preview changed shared.txt: %q %v", b, err)
	}

	// AllSettled with SkipConflicts:
	// - a1 is superseded by a2 (From: ["a1"]) and skipped from direct apply (landed via a2.Includes)
	// - c1 lands cleanly on shared.txt
	// - c2 conflicts on shared.txt and is recorded in Skipped instead of aborting!
	res, err := lead.ApplyBatch(e.ctx, ApplyBatchRequest{
		Run:           batch.Run,
		AllSettled:    true,
		SkipConflicts: true,
	})
	if err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
	if len(res.Applied) != 2 || len(res.Skipped) != 1 {
		t.Fatalf("ApplyBatch = applied %d skipped %d, want 2 applied (a2, c1) and 1 skipped (c2): %+v",
			len(res.Applied), len(res.Skipped), res)
	}
	if res.Applied[0].ID != "a2" || len(res.Applied[0].Result.Includes) != 1 || res.Applied[0].Result.Includes[0] != "a1" {
		t.Fatalf("expected a2 to include a1, got %+v", res.Applied[0])
	}
	if res.Applied[1].ID != "c1" || res.Skipped[0].ID != "c2" {
		t.Fatalf("expected c1 applied and c2 skipped, got applied=%+v skipped=%+v", res.Applied, res.Skipped)
	}
	dry.DryRun = false
	for i := range dry.Applied {
		dry.Applied[i].Result.DryRun = false
	}
	if !reflect.DeepEqual(dry, res) {
		t.Fatalf("preview %+v differs from execution %+v", dry, res)
	}
}
