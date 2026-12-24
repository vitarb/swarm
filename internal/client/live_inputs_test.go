package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInputFilesEndToEnd(t *testing.T) {
	e := newEnv(t, map[string]string{"main.go": "package main\n"})
	e.startNode("n1")
	s := e.session("lead")

	extDir := t.TempDir()
	specPath := filepath.Join(extDir, "design.md")
	cfgPath := filepath.Join(extDir, "config.toml")
	if err := os.WriteFile(specPath, []byte("spec-body-42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("mode = \"strict\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	task := strings.Join([]string{
		"FAKE_SH:cat ../inputs/_files/design.md ../inputs/_files/sub/cfg.toml > ../publish/read_inputs.txt",
		"FAKE_RESULT:verified-inputs",
	}, "\n")
	ag, err := s.Spawn(e.ctx, SpawnRequest{
		ID:         "reader",
		Task:       task,
		Harness:    "fake",
		InputFiles: []string{specPath, "sub/cfg.toml=" + cfgPath},
	})
	if err != nil {
		t.Fatalf("Spawn with InputFiles: %v", err)
	}
	if ag.ID != "reader" {
		t.Fatalf("id = %q, want reader", ag.ID)
	}
	res, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"reader"}, All: true, TimeoutSeconds: 60})
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if len(res.Settled) != 1 || res.Settled[0].State != "done" {
		t.Fatalf("settled = %+v", res.Settled)
	}
	in, err := s.Inspect(e.ctx, InspectRequest{ID: "reader", View: ViewFiles, Path: "read_inputs.txt"})
	if err != nil {
		t.Fatalf("Inspect published file: %v", err)
	}
	if !strings.Contains(in.Text, "spec-body-42") || !strings.Contains(in.Text, `mode = "strict"`) {
		t.Fatalf("read_inputs.txt = %q, want both mounted input file contents", in.Text)
	}

	// Reject unsafe destination paths and directories.
	if _, err := s.Spawn(e.ctx, SpawnRequest{
		Task:       "FAKE_RESULT:ok",
		Harness:    "fake",
		InputFiles: []string{"../escape.txt=" + specPath},
	}); err == nil {
		t.Fatal("expected error for path-traversal input_files destination")
	}
	if _, err := s.Spawn(e.ctx, SpawnRequest{
		Task:       "FAKE_RESULT:ok",
		Harness:    "fake",
		InputFiles: []string{extDir},
	}); err == nil {
		t.Fatal("expected error for directory in input_files")
	}
}

func TestInspectDiffLiveAndInterruptChildToolEndToEnd(t *testing.T) {
	e := newEnv(t, map[string]string{"main.go": "package main\n"})
	e.startNode("n1")
	s := e.session("lead")

	// Start an agent that writes a file, spawns a long-running child tool (sleep 30),
	// then writes a post-interrupt proof file once the child is interrupted.
	task := strings.Join([]string{
		"FAKE_WRITE:live_progress.txt:in-flight-edit",
		"FAKE_SH:touch child_started.txt && sleep 30",
		"FAKE_WRITE:after_interrupt.txt:worker-survived",
		"FAKE_RESULT:survived-interrupt",
	}, "\n")
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "worker", Task: task, Harness: "fake"}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	e.until(s, "worker", "running", running)

	// Poll inspect diff --live until both the live edit and the child-started marker appear.
	deadline := time.Now().Add(20 * time.Second)
	var liveText string
	for time.Now().Before(deadline) {
		in, err := s.Inspect(e.ctx, InspectRequest{ID: "worker", View: ViewDiff, Live: true})
		if err == nil && strings.Contains(in.Text, "+in-flight-edit") && strings.Contains(in.Text, "child_started.txt") {
			liveText = in.Text
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if liveText == "" {
		t.Fatalf("Inspect diff --live never showed in-flight-edit and child_started.txt")
	}

	// Interrupt the active child tool subprocess (sleep 30) without killing the worker.
	t0 := time.Now()
	if _, err := s.Interrupt(e.ctx, InterruptRequest{ID: "worker"}); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}

	// Worker must finish well before the 30s sleep would expire, with state=done.
	res, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"worker"}, All: true, TimeoutSeconds: 15})
	if err != nil {
		t.Fatalf("Wait after interrupt: %v", err)
	}
	elapsed := time.Since(t0)
	if res.TimedOut || len(res.Settled) != 1 {
		t.Fatalf("Wait after interrupt: %+v (elapsed=%v)", res, elapsed)
	}
	got := res.Settled[0]
	if got.State != "done" || got.Summary != "survived-interrupt" {
		t.Fatalf("worker after interrupt: state=%s summary=%q why=%q", got.State, got.Summary, got.Why)
	}
	if elapsed >= 20*time.Second {
		t.Fatalf("interrupt did not unblock sleep 30 promptly (elapsed=%v)", elapsed)
	}

	// Verify final patch includes both the pre-interrupt edit and post-interrupt proof.
	// Also verify --live gracefully returns the captured patch after completion.
	finalDiff, err := s.Inspect(e.ctx, InspectRequest{ID: "worker", View: ViewDiff, Live: true})
	if err != nil {
		t.Fatalf("Inspect final diff with Live=true: %v", err)
	}
	if !strings.Contains(finalDiff.Text, "+in-flight-edit") || !strings.Contains(finalDiff.Text, "+worker-survived") {
		t.Fatalf("final diff missing expected edits:\n%s", finalDiff.Text)
	}

	// Interrupting an already-finished agent must return an error.
	if _, err := s.Interrupt(e.ctx, InterruptRequest{ID: "worker"}); err == nil {
		t.Fatal("expected error interrupting finished agent")
	}
}
