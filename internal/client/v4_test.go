package client

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// TestV4GateLifecycleAndRecovery exercises the complete dynamic DAG loop:
// batch declaration -> upstream failure settles downstream -> retry with spec
// override -> downstream held gate wakes Wait (including with All: true and
// explicit downstream IDs) -> release via Update -> done -> close_run.
func TestV4GateLifecycleAndRecovery(t *testing.T) {
	e := newEnv(t, map[string]string{
		"main.go": "package main\n",
		"swarm.toml": defaultProject + `
[roles.scout]
description = "Fast read-only mapper"
read_only = true

[roles.worker]
description = "Code writer"
read_only = false
`,
	})
	e.startNode("n1")
	e.waitForNode("n1")
	s := e.session("lead")

	// Status before first spawn discovers roles and fleet.
	st0, err := s.Status(e.ctx, StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(st0.Roles) != 2 || len(st0.Fleet) != 1 || st0.Run != nil {
		t.Fatalf("initial status = %+v", st0)
	}

	// Declare a 3-node DAG atomically: scout (fails first) -> gate (hold: true) -> final.
	// Deliberately list tasks out of dependency order to verify stable topo sorting.
	batch, err := s.SpawnBatch(e.ctx, SpawnBatchRequest{
		Goal: "feature pipeline",
		Tasks: []BatchTaskSpec{
			{ID: "final", Stage: "ship", Role: "worker", Harness: "fake", From: []string{"gate"}, Task: "FAKE_WRITE:final.txt:shipped\nFAKE_RESULT:shipped"},
			{ID: "gate", Stage: "build", Role: "worker", Harness: "fake", Ref: []string{"scout"}, Hold: true, Task: "FAKE_WRITE:build.txt:built\nFAKE_RESULT:built"},
			{ID: "scout", Stage: "scout", Role: "scout", Harness: "fake", Task: "FAKE_EXIT:1"},
		},
	})
	if err != nil {
		t.Fatalf("SpawnBatch: %v", err)
	}
	if len(batch.Agents) != 3 || batch.Agents[0].ID != "final" || batch.Agents[2].ID != "scout" {
		t.Fatalf("batch agents order = %+v", batch.Agents)
	}

	// Wait(All: true): scout fails and both gate & final settle as transitively blocked!
	res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if res.TimedOut || len(res.Settled) != 3 {
		t.Fatalf("expected all 3 to settle after scout fails: %+v", res)
	}
	var finalWhy string
	for _, ag := range res.Settled {
		if ag.ID == "final" {
			finalWhy = ag.Why
		}
	}
	if !strings.Contains(finalWhy, "upstream input scout ended failed (via gate)") {
		t.Errorf("final transitive why = %q", finalWhy)
	}

	// Retry scout with a fixed prompt override (atomic EvTaskUpdated + EvAttemptCreated).
	newTask := "FAKE_PUBLISH:map.md:repo map\nFAKE_RESULT:mapped"
	if _, err := s.Retry(e.ctx, RetryRequest{ID: "scout", Task: &newTask}); err != nil {
		t.Fatalf("Retry scout: %v", err)
	}

	// Waiting explicitly for downstream "final" with All: true must STILL wake on
	// upstream ready gate "gate" once scout completes (no deadlock!).
	res2, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"final"}, All: true, TimeoutSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if res2.TimedOut || len(res2.Gates) != 1 || res2.Gates[0].ID != "gate" || !res2.Gates[0].ReadyGate {
		t.Fatalf("wait(ids:[final], all:true) should wake on upstream ready gate: %+v", res2)
	}

	// Status exposes OpenRuns with ready_gates and stages.
	st1, err := s.Status(e.ctx, StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(st1.OpenRuns) != 1 || !st1.OpenRuns[0].Active || !slices.Equal(st1.OpenRuns[0].ReadyGates, []string{"gate"}) {
		t.Fatalf("status open_runs = %+v", st1.OpenRuns)
	}
	if !slices.Equal(st1.OpenRuns[0].Stages, []string{"scout", "build", "ship"}) {
		t.Errorf("stages = %v", st1.OpenRuns[0].Stages)
	}

	// CloseRun without Force refuses while tasks/gates are non-terminal.
	if _, err := s.CloseRun(e.ctx, CloseRunRequest{}); err == nil {
		t.Fatal("CloseRun succeeded with held gate")
	}

	// Release gate via Update (and append extra instruction).
	release := false
	upd, err := s.Update(e.ctx, UpdateRequest{ID: "gate", Hold: &release, PromptAppend: "\nFAKE_WRITE:extra.txt:ok"})
	if err != nil {
		t.Fatalf("Update release: %v", err)
	}
	if upd.Hold || upd.ReadyGate {
		t.Errorf("gate still held after release: %+v", upd)
	}

	// Now wait(all: true) for gate + final to finish!
	res3, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"gate", "final"}, All: true, TimeoutSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if res3.TimedOut || len(res3.Settled) != 2 {
		t.Fatalf("wait after release: %+v", res3)
	}
	for _, ag := range res3.Settled {
		if ag.State != "done" {
			t.Errorf("%s state = %s (%s)", ag.ID, ag.State, ag.Why)
		}
	}

	// Inspect attempt 1 vs attempt 2 on scout.
	in1, err := s.Inspect(e.ctx, InspectRequest{ID: "scout", View: ViewStatus})
	if err != nil || len(in1.Attempts) != 2 || in1.Attempts[0].Outcome != "failed" || in1.Attempts[1].Outcome != "done" {
		t.Fatalf("inspect scout attempts = %+v (err=%v)", in1, err)
	}
	if in1.Attempts[0].SpecRev == in1.Attempts[1].SpecRev {
		t.Errorf("expected distinct SpecRevs across override retry: %+v", in1.Attempts)
	}
	inA1, err := s.Inspect(e.ctx, InspectRequest{ID: "scout", View: ViewResult, Attempt: 1})
	if err != nil || !strings.Contains(inA1.Text, "gave no answer") {
		t.Errorf("inspect attempt 1 result = %+v (err=%v)", inA1, err)
	}
	inA2, err := s.Inspect(e.ctx, InspectRequest{ID: "scout", View: ViewResult, Attempt: 2})
	if err != nil || strings.TrimSpace(inA2.Text) != "mapped" {
		t.Errorf("inspect attempt 2 result = %+v (err=%v)", inA2, err)
	}

	// Patch.Paths is populated on final.
	var finalPatch *Patch
	for _, ag := range res3.Settled {
		if ag.ID == "final" {
			finalPatch = ag.Patch
		}
	}
	if finalPatch == nil || !slices.Contains(finalPatch.Paths, "final.txt") || !slices.Contains(finalPatch.Paths, "build.txt") {
		t.Fatalf("final patch paths = %+v", finalPatch)
	}

	// Safe CloseRun succeeds once everything is terminal.
	closed, err := s.CloseRun(e.ctx, CloseRunRequest{Reason: "shipped"})
	if err != nil || closed.Status != "closed" {
		t.Fatalf("CloseRun = %+v (err=%v)", closed, err)
	}
}

// TestV4AcceptPartialDemotedIncludesAndBypassedChecks verifies:
// 1. Accepting a timed-out/failed agent with a partial patch unblocks downstream from & ref.
// 2. Demoted inputs (from_conflict="ref") are excluded from Includes and NOT marked Applied.
// 3. Force-applying across a failing required check returns BypassedChecks.
func TestV4AcceptPartialDemotedIncludesAndBypassedChecks(t *testing.T) {
	e := newEnv(t, map[string]string{
		"shared.txt": "base\n",
		"swarm.toml": defaultProject + "[checks.gatecheck]\ncommand = \"exit 1\"\nrequired = true\n",
	})
	e.startNode("n1")
	e.waitForNode("n1")
	s := e.session("lead")

	// Two parallel agents edit shared.txt (conflict!), and a third fails with a partial patch.
	if _, err := s.SpawnBatch(e.ctx, SpawnBatchRequest{
		Tasks: []BatchTaskSpec{
			{ID: "left", Harness: "fake", Task: "FAKE_WRITE:shared.txt:left-edit\nFAKE_WRITE:left.txt:ok"},
			{ID: "right", Harness: "fake", Task: "FAKE_WRITE:shared.txt:right-edit\nFAKE_WRITE:right.txt:ok"},
			{ID: "partial", Harness: "fake", Task: "FAKE_WRITE:part.txt:salvaged\nFAKE_RESULT:partial answer\nFAKE_EXIT:1"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
	if err != nil || res.TimedOut || len(res.Settled) != 3 {
		t.Fatalf("wait wave 1: %+v %v", res, err)
	}

	// Accept partial so downstream tasks can consume its patch and answer.
	acc, err := s.Accept(e.ctx, AcceptRequest{ID: "partial", Reason: "usable partial"})
	if err != nil {
		t.Fatalf("Accept partial: %v", err)
	}
	if !acc.Accepted || acc.State != "failed" || acc.AcceptedReason != "usable partial" {
		t.Fatalf("accepted agent = %+v", acc)
	}

	// Spawn merger with from=[left, right, partial] and from_conflict="ref".
	// left merges cleanly, right conflicts on shared.txt and is demoted to /inputs/right/,
	// and partial (accepted!) merges cleanly on part.txt.
	if _, err := s.Spawn(e.ctx, SpawnRequest{
		ID:           "merger",
		Harness:      "fake",
		From:         []string{"left", "right", "partial"},
		FromConflict: "ref",
		Task:         "FAKE_SH:test -f ../inputs/right/diff.patch && test -f part.txt && echo merged > merged.txt\nFAKE_RESULT:merged",
	}); err != nil {
		t.Fatalf("Spawn merger: %v", err)
	}
	resM, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"merger"}, TimeoutSeconds: 60})
	if err != nil || resM.TimedOut || len(resM.Settled) != 1 {
		t.Fatalf("wait merger: %+v %v", resM, err)
	}
	m := resM.Settled[0]
	if m.State != "done" || m.Patch == nil {
		t.Fatalf("merger = %+v", m)
	}
	if !slices.Equal(m.Demoted, []string{"right"}) {
		t.Errorf("merger.Demoted = %v, want [right]", m.Demoted)
	}
	// Includes MUST contain left and partial, and MUST NOT contain demoted right!
	if !slices.Contains(m.Includes, "left") || !slices.Contains(m.Includes, "partial") || slices.Contains(m.Includes, "right") {
		t.Errorf("merger.Includes = %v, want [left partial] without right", m.Includes)
	}

	// Apply merger with Force (required check gatecheck failed): BypassedChecks must list gatecheck,
	// left and partial become Applied, and demoted right stays Applied == false!
	ap, err := s.Apply(e.ctx, ApplyRequest{ID: "merger", ExpectedSHA: m.Patch.SHA, Force: true})
	if err != nil {
		t.Fatalf("Apply merger: %v", err)
	}
	if !slices.Equal(ap.BypassedChecks, []string{"gatecheck"}) {
		t.Errorf("BypassedChecks = %v, want [gatecheck]", ap.BypassedChecks)
	}
	v, err := e.api.Run(e.ctx, model.RunID(m.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !v.Run.Tasks["merger"].Applied || !v.Run.Tasks["left"].Applied || !v.Run.Tasks["partial"].Applied {
		t.Errorf("expected merger, left, partial applied: merger=%v left=%v partial=%v",
			v.Run.Tasks["merger"].Applied, v.Run.Tasks["left"].Applied, v.Run.Tasks["partial"].Applied)
	}
	if v.Run.Tasks["right"].Applied {
		t.Error("demoted input right was falsely marked Applied!")
	}
}

// TestV4ScratchRunOutsideGit verifies complete repo-less workflow outside git
// using workspace: "none", plus Apply refusal.
func TestV4ScratchRunOutsideGit(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	e.startNode("n1")
	e.waitForNode("n1")
	scratchDir := t.TempDir()
	s, err := Open(e.ctx, Options{Dir: scratchDir, API: e.api, Getenv: e.getenv, Hints: HintsMCP})
	if err != nil {
		t.Fatal(err)
	}

	// Spawning without workspace: "none" outside git is still refused.
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_RESULT:no", Harness: "fake"}); err == nil || !strings.Contains(err.Error(), "not inside a git repository") {
		t.Fatalf("expected noRepo without workspace=none, got %v", err)
	}

	// Status succeeds even before any scratch run exists.
	st0, err := s.Status(e.ctx, StatusRequest{})
	if err != nil || st0.Run != nil || len(st0.Fleet) != 1 {
		t.Fatalf("initial scratch status = %+v (err=%v)", st0, err)
	}

	// SpawnBatch with workspace: "none": two drafters + ref judge.
	batch, err := s.SpawnBatch(e.ctx, SpawnBatchRequest{
		Goal:      "compare proposals",
		Workspace: "none",
		Tasks: []BatchTaskSpec{
			{ID: "draft1", Harness: "fake", ReadOnly: new(true), Task: "FAKE_PUBLISH:p1.md:proposal one\nFAKE_RESULT:draft 1"},
			{ID: "draft2", Harness: "fake", ReadOnly: new(true), Task: "FAKE_PUBLISH:p2.md:proposal two\nFAKE_RESULT:draft 2"},
			{ID: "judge", Harness: "fake", ReadOnly: new(true), Ref: []string{"draft1", "draft2"},
				Task: "FAKE_SH:cat ../inputs/draft1/p1.md ../inputs/draft2/p2.md > \"$SWARM_FAKE_PUBLISH/verdict.md\"\nFAKE_RESULT:judged"},
		},
	})
	if err != nil {
		t.Fatalf("scratch SpawnBatch: %v", err)
	}

	res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
	if err != nil || res.TimedOut || len(res.Settled) != 3 {
		t.Fatalf("scratch Wait: %+v %v", res, err)
	}
	in, err := s.Inspect(e.ctx, InspectRequest{ID: "judge", View: ViewFiles, Path: "verdict.md"})
	if err != nil || !strings.Contains(in.Text, "proposal one") || !strings.Contains(in.Text, "proposal two") {
		t.Fatalf("judge verdict = %+v (err=%v)", in, err)
	}

	// Apply is refused cleanly on scratch runs.
	if _, err := s.Apply(e.ctx, ApplyRequest{ID: "judge", ExpectedSHA: "12345678"}); err == nil || !strings.Contains(err.Error(), "scratch run") {
		t.Fatalf("expected scratch run apply refusal, got %v", err)
	}

	// Status shows Scratch: true and CloseRun closes cleanly.
	st1, err := s.Status(e.ctx, StatusRequest{})
	if err != nil || st1.Run == nil || !st1.Run.Scratch || st1.Run.ID != batch.Run {
		t.Fatalf("scratch status = %+v (err=%v)", st1, err)
	}
	closed, err := s.CloseRun(e.ctx, CloseRunRequest{Reason: "done"})
	if err != nil || closed.Status != "closed" {
		t.Fatalf("scratch CloseRun = %+v (err=%v)", closed, err)
	}
}

// TestV4DiffBaseAndConcurrentActiveRun verifies diff_base ("run_base" and "HEAD")
// mounting under /inputs/_diff/ and independent ActiveRun cursors across two
// Lead instances sharing a checkout.
func TestV4DiffBaseAndConcurrentActiveRun(t *testing.T) {
	e := newEnv(t, map[string]string{"app.go": "package app\nconst V = 1\n"})
	e.startNode("n1")
	e.waitForNode("n1")
	s := e.session("lead")

	// First task on base commit.
	a1, err := s.Spawn(e.ctx, SpawnRequest{ID: "step1", Harness: "fake", Task: "FAKE_WRITE:app.go:package app; const V = 2\nFAKE_RESULT:v2"})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"step1"}, TimeoutSeconds: 60})
	if err != nil || len(res1.Settled) != 1 {
		t.Fatalf("wait step1: %+v %v", res1, err)
	}
	if _, err := s.Apply(e.ctx, ApplyRequest{ID: "step1", ExpectedSHA: res1.Settled[0].Patch.SHA}); err != nil {
		t.Fatal(err)
	}

	// Review task in the SAME unified run with diff_base: "run_base" sees diff.patch and changed_files.txt!
	rev, err := s.Spawn(e.ctx, SpawnRequest{
		ID:       "review",
		Harness:  "fake",
		ReadOnly: new(true),
		DiffBase: "run_base",
		Task:     "FAKE_SH:cp ../inputs/_diff/diff.patch \"$SWARM_FAKE_PUBLISH/saw.patch\" && cp ../inputs/_diff/changed_files.txt \"$SWARM_FAKE_PUBLISH/files.txt\"\nFAKE_RESULT:reviewed",
	})
	if err != nil {
		t.Fatalf("spawn review with diff_base: %v", err)
	}
	if rev.Run != a1.Run {
		t.Fatalf("review split into run %s, want unified run %s", rev.Run, a1.Run)
	}
	res2, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"review"}, TimeoutSeconds: 60})
	if err != nil || len(res2.Settled) != 1 || res2.Settled[0].State != "done" {
		t.Fatalf("wait review: %+v %v", res2, err)
	}
	sawPatch, err := s.Inspect(e.ctx, InspectRequest{ID: "review", View: ViewFiles, Path: "saw.patch"})
	if err != nil || !strings.Contains(sawPatch.Text, "+package app; const V = 2") {
		t.Fatalf("review saw.patch = %+v (err=%v)", sawPatch, err)
	}
	sawFiles, err := s.Inspect(e.ctx, InspectRequest{ID: "review", View: ViewFiles, Path: "files.txt"})
	if err != nil || !strings.Contains(sawFiles.Text, "app.go") {
		t.Fatalf("review files.txt = %+v (err=%v)", sawFiles, err)
	}

	// Two Lead instances in the same checkout can target distinct runs with
	// run-scoped task IDs.
	envA := func(k string) string {
		if k == "CLAUDE_CODE_SESSION_ID" {
			return "inst-a"
		}
		return e.getenv(k)
	}
	envB := func(k string) string {
		if k == "CLAUDE_CODE_SESSION_ID" {
			return "inst-b"
		}
		return e.getenv(k)
	}
	leadA, err := Open(e.ctx, Options{Dir: e.repo, API: e.api, Getenv: envA})
	if err != nil {
		t.Fatal(err)
	}
	leadB, err := Open(e.ctx, Options{Dir: e.repo, API: e.api, Getenv: envB})
	if err != nil {
		t.Fatal(err)
	}
	runA, err := leadA.Spawn(e.ctx, SpawnRequest{ID: "solo-a", Harness: "fake", NewRun: true, Goal: "track A", Task: "FAKE_RESULT:a"})
	if err != nil {
		t.Fatal(err)
	}
	runB, err := leadB.Spawn(e.ctx, SpawnRequest{ID: "solo-b", Harness: "fake", NewRun: true, Goal: "track B", Task: "FAKE_RESULT:b"})
	if err != nil {
		t.Fatal(err)
	}
	if runA.Run == runB.Run {
		t.Fatalf("new_run for A and B collided on %s", runA.Run)
	}
	// Duplicate ID inside the same run is rejected, while task IDs are run-scoped
	// across distinct open runs (and bare lookup surfaces the ambiguity).
	_, err = leadA.Spawn(e.ctx, SpawnRequest{ID: "solo-a", Run: runA.Run, Harness: "fake", Task: "FAKE_RESULT:dup"})
	mustErr(t, err, "already has an agent solo-a")
	if _, err := leadB.Spawn(e.ctx, SpawnRequest{ID: "solo-a", Run: runB.Run, Harness: "fake", Task: "FAKE_RESULT:run-b-dup"}); err != nil {
		t.Fatalf("run-scoped ID in separate open run rejected: %v", err)
	}
	if _, err := leadB.Inspect(e.ctx, InspectRequest{ID: "solo-a"}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error for bare ID across two open runs, got %v", err)
	}
	// Explicit follow-ups stay in each instance's chosen run.
	aNext, err := leadA.Spawn(e.ctx, SpawnRequest{ID: "solo-a2", Run: runA.Run, Harness: "fake", Task: "FAKE_RESULT:a2"})
	if err != nil || aNext.Run != runA.Run {
		t.Fatalf("leadA follow-up = %+v (want run %s, err=%v)", aNext, runA.Run, err)
	}
	bNext, err := leadB.Spawn(e.ctx, SpawnRequest{ID: "solo-b2", Run: runB.Run, Harness: "fake", Task: "FAKE_RESULT:b2"})
	if err != nil || bNext.Run != runB.Run {
		t.Fatalf("leadB follow-up = %+v (want run %s, err=%v)", bNext, runB.Run, err)
	}
	// Avoid unused os import check if needed.
	_ = os.DevNull
	_ = filepath.Separator
}
