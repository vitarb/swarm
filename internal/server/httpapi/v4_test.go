package httpapi

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/server"
)

func TestPromptAppendAndRetentionPinSafety(t *testing.T) {
	e := newEnv(t, true, server.Config{Retention: time.Hour})
	ctx := e.ctx
	_ = e.node("n1", nodeInfo(1, 4, nil))

	// Create run 1 with an artifact prompt, close it, and age past retention.
	run1 := e.createRun()
	if _, err := e.lead.Declare(ctx, run1, api.DeclareRequest{Tasks: []api.TaskRequest{
		{ID: "t1", Prompt: "initial prompt", Hold: true},
	}}); err != nil {
		t.Fatal(err)
	}
	v1, err := e.lead.Run(ctx, run1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	prompt1 := v1.Run.Task("t1").Spec.Prompt

	// PromptAppend updates prompt atomically against ExpectedRev.
	if _, err := e.lead.UpdateTask(ctx, run1, "t1", api.UpdateTaskRequest{
		ExpectedRev:  v1.Run.Task("t1").SpecRev,
		PromptAppend: "extra guidance",
	}); err != nil {
		t.Fatalf("PromptAppend update: %v", err)
	}
	v1, err = e.lead.Run(ctx, run1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	gotPrompt, err := os.ReadFile(e.srv.artifacts.path(v1.Run.Task("t1").Spec.Prompt))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotPrompt) != "initial prompt\n\nextra guidance" {
		t.Fatalf("PromptAppend body = %q", string(gotPrompt))
	}

	// Close run1 (force since t1 is held) and advance clock past retention.
	if _, err := e.lead.CloseRun(ctx, run1, api.CloseRunRequest{Reason: "done", Force: true}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(2 * time.Hour)

	// Re-upload prompt1 (same digest) right before Tick() prunes run1: pin grace must protect it!
	if err := e.lead.PutArtifact(ctx, prompt1, bytes.NewReader([]byte("initial prompt"))); err != nil {
		t.Fatal(err)
	}
	e.srv.Engine().Tick()
	if !e.srv.artifacts.has(prompt1) {
		t.Fatalf("recently uploaded artifact %s was deleted by concurrent retention prune", prompt1)
	}

	// Stats route works for Lead.
	st, err := e.lead.Stats(ctx, "", time.Time{})
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.Rows == nil {
		t.Fatalf("expected non-nil Stats.Rows: %+v", st)
	}
}
