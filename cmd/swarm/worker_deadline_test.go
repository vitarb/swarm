package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/node/spool"
)

func TestWorkerDeadlineAgyOneShotAndTrustBoundary(t *testing.T) {
	origNow := workerDeadlineNow
	t.Cleanup(func() { workerDeadlineNow = origNow })

	tmp := t.TempDir()
	inbox := filepath.Join(tmp, "inbox")
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// Put an untrusted peer message in inbox to prove _worker-deadline NEVER reads/injects it.
	if err := os.WriteFile(filepath.Join(inbox, "messages.md"), []byte("UNTRUSTED_PEER_INJECTION\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := func(k string) string {
		switch k {
		case "SWARM_INBOX_DIR":
			return inbox
		case "HOME":
			return home
		default:
			return ""
		}
	}
	invoke := func() string {
		var out, errBuf bytes.Buffer
		c := &cli{stdout: &out, stderr: &errBuf, env: env, cwd: tmp}
		if code := runWorkerDeadline(c, []string{"agy"}); code != exitOK {
			t.Fatalf("exit=%d stderr=%s", code, errBuf.String())
		}
		return strings.TrimSpace(out.String())
	}

	// 1. Missing deadline.json -> {}.
	if got := invoke(); got != "{}" {
		t.Fatalf("missing deadline.json = %q, want {}", got)
	}

	// 2. Corrupt deadline.json -> {}.
	if err := os.WriteFile(filepath.Join(inbox, "deadline.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := invoke(); got != "{}" {
		t.Fatalf("corrupt deadline.json = %q, want {}", got)
	}

	// 3. Valid deadline.json before warn_at -> {}.
	t0 := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	dl, ok := spool.ComputeDeadline(t0, 600) // warn at +510s (lead 90s), hard at +600s
	if !ok {
		t.Fatal("ComputeDeadline(600) failed")
	}
	if err := spool.WriteJSON(filepath.Join(inbox, "deadline.json"), dl); err != nil {
		t.Fatal(err)
	}
	workerDeadlineNow = func() time.Time { return t0.Add(509 * time.Second) }
	if got := invoke(); got != "{}" {
		t.Fatalf("before warn_at = %q, want {}", got)
	}

	// 4. Past warn_at -> emits valid injectSteps with live remaining seconds and zero untrusted inbox text.
	workerDeadlineNow = func() time.Time { return t0.Add(525 * time.Second) }
	got := invoke()
	var parsed struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
		TerminationBehavior string `json:"terminationBehavior"`
	}
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("invalid JSON %q: %v", got, err)
	}
	if len(parsed.InjectSteps) != 1 {
		t.Fatalf("injectSteps len = %d, want 1 (%s)", len(parsed.InjectSteps), got)
	}
	msg := parsed.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msg, "<swarm-deadline") || !strings.Contains(msg, "~75s remain") {
		t.Fatalf("unexpected deadline message: %q", msg)
	}
	if strings.Contains(msg, "UNTRUSTED_PEER_INJECTION") {
		t.Fatalf("untrusted inbox leaked into systemMessage: %q", msg)
	}

	// 5. Subsequent call after warning -> {} (strictly one-shot via marker).
	if got2 := invoke(); got2 != "{}" {
		t.Fatalf("second invocation = %q, want {}", got2)
	}
}
