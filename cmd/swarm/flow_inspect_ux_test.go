package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
)

func TestSliceAndStepResourcesFlags(t *testing.T) {
	var sf sliceFlag
	if err := sf.Set("s2-raft@architect=Harden Raft backlog"); err != nil {
		t.Fatalf("id@role=task failed: %v", err)
	}
	if err := sf.Set("s4-c-core=Fix memory accounting"); err != nil {
		t.Fatalf("id=task failed: %v", err)
	}
	if err := sf.Set("plain task without id"); err != nil {
		t.Fatalf("bare task failed: %v", err)
	}
	if len(sf) != 3 {
		t.Fatalf("len(sf) = %d, want 3", len(sf))
	}
	if sf[0].ID != "s2-raft" || sf[0].Role != "architect" || sf[0].Task != "Harden Raft backlog" {
		t.Fatalf("sf[0] = %+v", sf[0])
	}
	if sf[1].ID != "s4-c-core" || sf[1].Role != "" || sf[1].Task != "Fix memory accounting" {
		t.Fatalf("sf[1] = %+v", sf[1])
	}
	if sf[2].ID != "" || sf[2].Role != "" || sf[2].Task != "plain task without id" {
		t.Fatalf("sf[2] = %+v", sf[2])
	}
	if err := sf.Set("BAD_ID@worker=task"); err == nil {
		t.Fatal("expected error for invalid slice id")
	}
	if err := sf.Set("s1@BAD_ROLE=task"); err == nil {
		t.Fatal("expected error for invalid slice role")
	}

	sr := stepResourcesFlag{}
	if err := sr.Set("integrate=cpu:8,mem:16384,timeout:2400"); err != nil {
		t.Fatalf("stepResourcesFlag valid: %v", err)
	}
	if got := sr["integrate"]; got != (client.FlowResources{CPU: 8, MemoryMiB: 16384, TimeoutSeconds: 2400}) {
		t.Fatalf("sr[integrate] = %+v", got)
	}
	if err := sr.Set("integrate=bogus:1"); err == nil {
		t.Fatal("expected error for unknown resource key")
	}
}

func TestCLIInspectDiffUnlimitedByDefaultAndMessagesCommand(t *testing.T) {
	start := time.Now().Add(-time.Minute)
	largeDiff := "diff --git a/x b/x\n+" + strings.Repeat("a", 75000) + "\n"
	digest := model.Digest("sha256:large-diff")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Health{OK: true, Protocol: api.ProtocolVersion})
	})
	mux.HandleFunc("GET /v1/runs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]api.RunSummary{{ID: "run1", Status: model.StatusClosed}})
	})
	mux.HandleFunc("GET /v1/runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		run := &model.Run{
			ID:      "run1",
			Created: start,
			Status:  model.StatusClosed,
			Order:   []model.TaskID{"a1", "a2"},
			Tasks: map[model.TaskID]*model.Task{
				"a1": {
					Spec:  model.TaskSpec{ID: "a1", Kind: model.KindAgent},
					State: model.StateDone,
					Attempts: []*model.Attempt{{
						N: 1, ID: "att1", Task: "a1", Phase: model.PhaseFinished,
						Result: &model.AttemptFinished{
							Outcome: model.OutcomeDone,
							Patch:   &model.Patch{Digest: digest, Bytes: int64(len(largeDiff))},
							Published: []model.File{
								{Path: "report.md", Digest: digest, Size: int64(len(largeDiff))},
							},
						},
					}},
				},
				"a2": {Spec: model.TaskSpec{ID: "a2", Kind: model.KindAgent}, State: model.StateDone},
			},
			Messages: []model.Message{
				{MessagePosted: model.MessagePosted{ID: "m1", From: "a1", To: "peers", Recipients: []string{"a2"}, Kind: model.MsgNote, Body: "interface note"}, Time: start.Add(5 * time.Second)},
				{MessagePosted: model.MessagePosted{ID: "m2", From: "lead", To: "a1", Recipients: []string{"a1"}, Kind: model.MsgNote, Body: "looks good"}, Time: start.Add(10 * time.Second)},
			},
		}
		_ = json.NewEncoder(w).Encode(api.RunView{Run: run})
	})
	mux.HandleFunc("GET /v1/artifacts/{digest}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("digest") != string(digest) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(largeDiff)))
		_, _ = w.Write([]byte(largeDiff))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	m := newMachine(t, "")
	m.vars["SWARM_NO_AUTOSTART"] = "1"
	m.file(m.conf(), fmt.Sprintf("[client]\nserver = %q\n", srv.URL))

	// CLI `inspect a1 diff` returns the full >60 KB patch untruncated by default.
	code, out := m.sh("inspect", "a1", "diff", "--run", "run1")
	if code != exitOK || len(out) != len(largeDiff) {
		t.Fatalf("inspect diff default: code=%d len=%d want=%d", code, len(out), len(largeDiff))
	}

	// Explicit --max-bytes still truncates cleanly with loud warning (m.sh combines stdout + stderr).
	code, cutOut := m.sh("inspect", "a1", "diff", "--run", "run1", "--max-bytes", "100")
	if code != exitOK || !strings.Contains(cutOut, "WARNING: (cut to 100 of ") {
		t.Fatalf("inspect diff --max-bytes 100: code=%d out=%q", code, cutOut)
	}

	// `inspect files --path PATH` mirrors MCP and defaults to unlimited for single-file reads.
	code, fileOut := m.sh("inspect", "a1", "files", "--path", "report.md", "--run", "run1")
	if code != exitOK || len(fileOut) != len(largeDiff) {
		t.Fatalf("inspect files --path default: code=%d len=%d want=%d", code, len(fileOut), len(largeDiff))
	}
	code, fileCut := m.sh("inspect", "a1", "files", "--path", "report.md", "--run", "run1", "--max-bytes", "100")
	if code != exitOK || !strings.Contains(fileCut, "WARNING: (cut to 100 of ") {
		t.Fatalf("inspect files --path --max-bytes 100: code=%d out=%q", code, fileCut)
	}
	code, conflictOut := m.sh("inspect", "a1", "files", "report.md", "--path", "report.md", "--run", "run1")
	if code != exitUsage || !strings.Contains(conflictOut, "not both") {
		t.Fatalf("inspect files positional + --path: code=%d out=%q", code, conflictOut)
	}

	// `swarm messages` reads messages on closed run with --task and --json support.
	code, msgOut := m.sh("messages", "--run", "run1")
	if code != exitOK || !strings.Contains(msgOut, "interface note") || !strings.Contains(msgOut, "looks good") {
		t.Fatalf("messages text: code=%d out=%q", code, msgOut)
	}
	code, msgJSON := m.sh("messages", "--run", "run1", "--task", "a2", "--json")
	if code != exitOK {
		t.Fatalf("messages --task --json: code=%d out=%q", code, msgJSON)
	}
	var parsed client.MessagesResult
	if err := json.Unmarshal([]byte(msgJSON), &parsed); err != nil {
		t.Fatalf("unmarshal messages JSON: %v\n%s", err, msgJSON)
	}
	if parsed.Run != "run1" || len(parsed.Messages) != 1 || parsed.Messages[0].ID != "m1" {
		t.Fatalf("parsed messages = %+v, want only m1", parsed)
	}
}
