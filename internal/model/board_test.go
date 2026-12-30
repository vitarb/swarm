package model

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestBoardProvenanceValidityAndCorrections(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	var r Run
	seq := uint64(0)
	apply := func(actor string, body Body) {
		t.Helper()
		seq++
		if err := r.Apply(Event{Seq: seq, Time: t0.Add(time.Duration(seq) * time.Second), Actor: actor, Body: body}); err != nil {
			t.Fatalf("event %d (%T): %v", seq, body, err)
		}
		for _, want := range r.BoardEntries() {
			if got, ok := r.BoardEntry(want.ID); !ok || !reflect.DeepEqual(got, want) {
				t.Fatalf("event %d: lookup of %q = %+v, want %+v", seq, want.ID, got, want)
			}
		}
	}
	reject := func(actor string, body Body, want error) {
		t.Helper()
		err := r.Apply(Event{Seq: seq + 1, Time: t0.Add(time.Duration(seq+1) * time.Second), Actor: actor, Body: body})
		if !errors.Is(err, want) {
			t.Fatalf("event (%T) err = %v, want %v", body, err, want)
		}
	}

	res := Resources{CPU: 1, MemoryMiB: 1024, PIDs: 64, TimeoutSeconds: 60}
	spec := RunSpec{
		Goal:      "board test",
		Workspace: Workspace{Deps: DepsNone},
		Defaults:  Defaults{Harness: "pi", Resources: res},
		Policy:    Policy{MaxDepth: 3, MaxTasks: 20, MaxParallel: 4, MaxAttempts: 3, PendingTimeoutSeconds: 300},
	}
	apply(ActorLead, &RunCreated{Run: "r1", Spec: spec, Base: Base{Commit: gh("base"), Tree: gh("base-tree")}})

	// Reserved task id "board" must be rejected.
	if !ReservedTaskID(AddrBoard) {
		t.Fatal("AddrBoard must be reserved")
	}

	// Declare two tracked siblings (a, b), an isolated sibling (iso), an untracked solo task (solo),
	// and a downstream consumer (accept) on a different track with From=[a].
	apply(ActorLead, &TaskDeclared{Spec: TaskSpec{ID: "a", Kind: KindAgent, Track: "t1", Stage: "build", Harness: "pi", Prompt: dg("pa"), Resources: res}})
	apply(ActorLead, &TaskDeclared{Spec: TaskDeclaredSpec("b", "t1", "build", false)})
	apply(ActorLead, &TaskDeclared{Spec: TaskDeclaredSpec("iso", "t1", "build", true)})
	apply(ActorLead, &TaskDeclared{Spec: TaskDeclaredSpec("solo", "", "build", false)})
	apply(ActorLead, &TaskDeclared{Spec: TaskSpec{ID: "other", Kind: KindAgent, Track: "t2", Stage: "build", Harness: "pi", Prompt: dg("po"), Resources: res}})
	apply(ActorLead, &TaskDeclared{Spec: TaskSpec{ID: "accept", Kind: KindAgent, Track: "t2", Stage: "accept", Harness: "pi", From: []TaskID{"a"}, Prompt: dg("pacc"), Resources: res}})

	// Attempt 1 of `a` starts and posts a wrong finding, then fails.
	apply(ActorSystem, &AttemptCreated{Task: "a", Attempt: "a-1", Cause: CauseInitial, SpecRev: 2})
	apply(ActorSystem, &AttemptPlaced{Attempt: "a-1", Node: "n1", Epoch: 1})
	apply(ActorNode("n1"), &AttemptStarted{Attempt: "a-1", StartTree: gh("base-tree")})

	// Worker cannot post decision, cannot post with recipients, cannot omit attempt.
	reject(ActorTask("a"), &MessagePosted{ID: "bad1", From: "a", To: AddrBoard, Kind: MsgDecision, Track: "t1", Attempt: "a-1", Body: "nope"}, ErrIllegal)
	reject(ActorTask("a"), &MessagePosted{ID: "bad2", From: "a", To: AddrBoard, Recipients: []string{"b"}, Kind: MsgFinding, Track: "t1", Attempt: "a-1", Body: "nope"}, ErrInvalid)
	reject(ActorTask("a"), &MessagePosted{ID: "bad3", From: "a", To: AddrBoard, Kind: MsgFinding, Track: "t1", Body: "nope"}, ErrInvalid)

	// Isolated worker cannot post to board.
	apply(ActorSystem, &AttemptCreated{Task: "iso", Attempt: "iso-1", Cause: CauseInitial, SpecRev: 4})
	apply(ActorSystem, &AttemptPlaced{Attempt: "iso-1", Node: "n1", Epoch: 1})
	apply(ActorNode("n1"), &AttemptStarted{Attempt: "iso-1", StartTree: gh("base-tree")})
	reject(ActorTask("iso"), &MessagePosted{ID: "bad4", From: "iso", To: AddrBoard, Kind: MsgFinding, Track: "t1", Attempt: "iso-1", Body: "leak"}, ErrIllegal)

	// Attempt a-1 posts finding m1: currently provisional for same-track sibling b,
	// NOT visible to solo (empty track), NOT visible to other (t2), NOT visible to iso.
	apply(ActorTask("a"), &MessagePosted{ID: "m1", From: "a", To: AddrBoard, Kind: MsgFinding, Track: "t1", Attempt: "a-1", Body: "helper takes seconds"})
	if got := r.EligibleBoard(r.Tasks["b"], nil, nil); len(got) != 1 || got[0].ID != "m1" || got[0].Validity != BoardProvisional {
		t.Fatalf("same-track sibling b eligible = %+v, want provisional m1", got)
	}
	if got := r.EligibleBoard(r.Tasks["iso"], nil, nil); len(got) != 0 {
		t.Fatalf("isolated task iso got board entries: %+v", got)
	}
	if got := r.EligibleBoard(r.Tasks["solo"], nil, nil); len(got) != 0 {
		t.Fatalf("untracked solo task leaked t1 board entries: %+v", got)
	}
	if got := r.EligibleBoard(r.Tasks["other"], nil, nil); len(got) != 0 {
		t.Fatalf("t2 task leaked t1 board entries: %+v", got)
	}

	// Attempt a-1 fails -> m1 becomes BoardInvalidated and disappears from b's EligibleBoard!
	apply(ActorNode("n1"), &AttemptFinished{Attempt: "a-1", Outcome: OutcomeFailed, Error: &Failure{Code: FailExit, Message: "wrong"}})
	if got := r.EligibleBoard(r.Tasks["b"], nil, nil); len(got) != 0 {
		t.Fatalf("invalidated attempt finding still eligible: %+v", got)
	}
	if all := r.BoardEntries(); len(all) != 1 || all[0].Validity != BoardInvalidated {
		t.Fatalf("BoardEntries = %+v, want m1 invalidated", all)
	}

	// Attempt a-2 succeeds, posts m2, then supersedes m2 with m3.
	apply(ActorSystem, &AttemptCreated{Task: "a", Attempt: "a-2", Cause: CauseManual, SpecRev: 2})
	apply(ActorSystem, &AttemptPlaced{Attempt: "a-2", Node: "n1", Epoch: 1})
	apply(ActorNode("n1"), &AttemptStarted{Attempt: "a-2", StartTree: gh("base-tree")})
	apply(ActorTask("a"), &MessagePosted{ID: "m2", From: "a", To: AddrBoard, Kind: MsgFinding, Track: "t1", Attempt: "a-2", Body: "helper takes ms (draft)"})
	apply(ActorTask("a"), &MessagePosted{ID: "m3", From: "a", To: AddrBoard, Kind: MsgFinding, Track: "t1", Attempt: "a-2", Supersedes: "m2", Body: "helper takes milliseconds"})
	// Double-superseding m2 must be rejected.
	reject(ActorTask("a"), &MessagePosted{ID: "m3dup", From: "a", To: AddrBoard, Kind: MsgFinding, Track: "t1", Attempt: "a-2", Supersedes: "m2", Body: "again"}, ErrIllegal)
	apply(ActorNode("n1"), &AttemptFinished{Attempt: "a-2", Outcome: OutcomeDone, Patch: &Patch{Commit: gh("a2c"), Tree: gh("a2t"), Digest: dg("a2p"), Bytes: 10}})

	// Lead posts a run-wide decision d1 (Track == "") and a t1 warning w1, then retracts w1.
	apply(ActorLead, &MessagePosted{ID: "d1", From: AddrLead, To: AddrBoard, Kind: MsgDecision, Track: "", Body: "freeze public API"})
	apply(ActorLead, &MessagePosted{ID: "w1", From: AddrLead, To: AddrBoard, Kind: MsgWarning, Track: "t1", Body: "flaky test"})
	apply(ActorLead, &MessagePosted{ID: "r1", From: AddrLead, To: AddrBoard, Kind: MsgRetraction, Track: "t1", Supersedes: "w1"})

	// Check exact eligibility:
	// - b (t1): gets m3 (current) + d1 (Lead run-wide); m1 invalidated, m2 superseded, w1 retracted excluded!
	gotB := r.EligibleBoard(r.Tasks["b"], nil, nil)
	if len(gotB) != 2 || gotB[0].ID != "m3" || gotB[1].ID != "d1" {
		t.Fatalf("b eligible = %+v, want [m3, d1]", gotB)
	}
	// - solo (empty track): gets ONLY Lead run-wide d1 (never t1 findings!).
	gotSolo := r.EligibleBoard(r.Tasks["solo"], nil, nil)
	if len(gotSolo) != 1 || gotSolo[0].ID != "d1" {
		t.Fatalf("solo eligible = %+v, want [d1]", gotSolo)
	}
	// - accept (t2, From=[a] pinning a-2): gets m3 via pinned upstream attempt + d1!
	gotAccept := r.EligibleBoard(r.Tasks["accept"], []Input{{Task: "a", Attempt: "a-2"}}, nil)
	if len(gotAccept) != 2 || gotAccept[0].ID != "m3" || gotAccept[1].ID != "d1" {
		t.Fatalf("accept eligible = %+v, want [m3, d1]", gotAccept)
	}
	// - iso: gets NOTHING even with Lead run-wide d1!
	if got := r.EligibleBoard(r.Tasks["iso"], nil, nil); len(got) != 0 {
		t.Fatalf("iso got %+v, want empty", got)
	}

	// Child defaults inherit parent Track and Isolated=true.
	child := ApplyChildDefaults(&TaskSpec{Track: "t1", Isolated: true}, TaskSpec{ID: "c1", Kind: KindAgent})
	if child.Track != "t1" || !child.Isolated {
		t.Fatalf("ApplyChildDefaults did not inherit track/isolated: %+v", child)
	}
}

func TaskDeclaredSpec(id TaskID, track, stage string, isolated bool) TaskSpec {
	return TaskSpec{
		ID: id, Kind: KindAgent, Track: track, Stage: stage, Isolated: isolated, Harness: "pi",
		Prompt:    dg("p-" + string(id)),
		Resources: Resources{CPU: 1, MemoryMiB: 1024, PIDs: 64, TimeoutSeconds: 60},
	}
}
