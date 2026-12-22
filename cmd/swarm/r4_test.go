package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCLIInputFileLiveDiffAndInterrupt(t *testing.T) {
	e := newLeadEnv(t)

	// 1. --input-file mounts host file under /inputs/_files/ (works with commas in path).
	extDir := t.TempDir()
	inPath := filepath.Join(extDir, "a,b.txt")
	if err := os.WriteFile(inPath, []byte("comma-safe-payload\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.must(
		"spawn", "--id", "f1", "--harness", "fake",
		"--input-file", "ref/data.txt="+inPath,
		"FAKE_SH:cat ../inputs/_files/ref/data.txt > ../publish/out.txt\nFAKE_RESULT:ok",
	)
	e.must("wait", "f1", "--all", "--timeout", "30")
	out := e.must("inspect", "f1", "files", "out.txt")
	if !strings.Contains(out, "comma-safe-payload") {
		t.Fatalf("inspect files out.txt = %q, want comma-safe-payload", out)
	}

	// 2. --live requires view diff.
	if code, _, errOut := e.swarm("inspect", "f1", "log", "--live"); code != exitUsage || !strings.Contains(errOut, "--live requires the diff view") {
		t.Fatalf("inspect log --live: code=%d err=%q", code, errOut)
	}

	// 3. Live diff + interrupt on a running worker.
	e.must(
		"spawn", "--id", "w1", "--harness", "fake",
		"FAKE_WRITE:wip.txt:working\nFAKE_SH:touch ready.txt && sleep 30\nFAKE_WRITE:done.txt:ok\nFAKE_RESULT:finished",
	)

	deadline := time.Now().Add(20 * time.Second)
	sawLive := false
	for time.Now().Before(deadline) {
		code, liveOut, _ := e.swarm("inspect", "w1", "diff", "--live")
		if code == exitOK && strings.Contains(liveOut, "+working") && strings.Contains(liveOut, "ready.txt") {
			sawLive = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !sawLive {
		t.Fatalf("swarm inspect w1 diff --live did not report in-flight workspace changes")
	}

	out = e.must("interrupt", "w1")
	if !strings.Contains(out, "interrupted active child tool(s) of w1") {
		t.Fatalf("swarm interrupt w1 = %q", out)
	}

	out = e.must("wait", "w1", "--all", "--timeout", "15")
	if !strings.Contains(out, "finished") {
		t.Fatalf("wait w1 after interrupt = %q", out)
	}
}
