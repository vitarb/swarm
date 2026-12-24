package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

func TestSoloBriefZeroOverheadAndBoardMaterialization(t *testing.T) {
	// S0: Standalone solo task with no board and BoardWritable=false has zero board lines.
	solo := api.Assignment{Task: model.TaskSpec{ID: "solo", Kind: model.KindAgent}}
	gotSolo := brief(solo)
	if strings.Contains(gotSolo, "_board.md") || strings.Contains(gotSolo, "swarm note") {
		t.Fatalf("solo brief must not mention board:\n%s", gotSolo)
	}

	// Non-isolated task with board entries materializes /inputs/_board.md within 4096 bytes.
	tmp := t.TempDir()
	d := spool.Dir(tmp)
	if err := d.Create(); err != nil {
		t.Fatal(err)
	}
	a := &attempt{dir: d}
	asg := api.Assignment{
		Task:          model.TaskSpec{ID: "accept", Kind: model.KindAgent, Track: "t1"},
		BoardThrough:  42,
		BoardWritable: true,
		Board: []api.BoardEntry{
			{ID: "m1", Seq: 10, Time: time.Now(), From: "w1", Kind: model.MsgFinding, Body: "line1\x1b[31mred\x1b[0m", Validity: model.BoardCurrent},
			{ID: "m2", Seq: 12, Time: time.Now(), From: "w2", Kind: model.MsgWarning, Body: strings.Repeat("a", 500), Validity: model.BoardProvisional},
		},
	}
	exp := a.materializeBoard(d, asg)
	if exp == nil || len(exp.IDs) != 2 || exp.Bytes == 0 || exp.Bytes > maxBoardFileBytes {
		t.Fatalf("unexpected BoardExposure: %+v", exp)
	}
	raw, err := os.ReadFile(filepath.Join(d.Inputs(), boardFileName))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "\x1b") {
		t.Fatalf("ANSI escape leaked into _board.md: %q", text)
	}
	if !strings.Contains(text, "[warning, provisional]") || !strings.Contains(text, "untrusted coordination notes") {
		t.Fatalf("unexpected _board.md content:\n%s", text)
	}

	// Brief mentions /inputs/_board.md when hasBoard=true and swarm note when BoardWritable=true.
	gotWithBoard := briefWithOptions(asg, nil, briefOptions{hasBoard: true})
	if !strings.Contains(gotWithBoard, "/inputs/_board.md") || !strings.Contains(gotWithBoard, "swarm note") {
		t.Fatalf("expected board lines in brief:\n%s", gotWithBoard)
	}

	// Isolated task never materializes /inputs/_board.md and returns nil exposure.
	isoDir := spool.Dir(t.TempDir())
	if err := isoDir.Create(); err != nil {
		t.Fatal(err)
	}
	asg.Task.Isolated = true
	if got := a.materializeBoard(isoDir, asg); got != nil {
		t.Fatalf("isolated materializeBoard = %+v, want nil", got)
	}
	if _, err := os.Stat(filepath.Join(isoDir.Inputs(), boardFileName)); !os.IsNotExist(err) {
		t.Fatalf("isolated task must not materialize _board.md, err=%v", err)
	}
}

func TestInboxCrashRecoveryOrdering(t *testing.T) {
	dir := t.TempDir()
	// Simulate crash after writing seq 10 & 12 to JSONL + truncated partial trailing line,
	// BEFORE messages.md and seq marker were written.
	raw := `{"seq":10,"t":"2026-12-23T00:00:00Z","id":"m10","from":"lead","to":"w1","kind":"note","body":"first note"}` + "\n" +
		`{"seq":12,"t":"2026-12-23T00:01:00Z","id":"m12","from":"lead","to":"w1","kind":"note","body":"second note"}` + "\n" +
		`{"seq":15,"t":"2026-12-23T00:02:00Z","id":"m15","from":"lead","bo`
	if err := os.WriteFile(filepath.Join(dir, inboxJSONL), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	got := recoverInbox(dir)
	if got != 12 {
		t.Fatalf("recoverInbox = %d, want 12 (ignoring truncated trailing line)", got)
	}
	seqBytes, err := os.ReadFile(filepath.Join(dir, inboxSeq))
	if err != nil || strings.TrimSpace(string(seqBytes)) != "12" {
		t.Fatalf("recovered seq marker = %q (err=%v), want 12", string(seqBytes), err)
	}
	mdBytes, err := os.ReadFile(filepath.Join(dir, inboxMD))
	if err != nil || !strings.Contains(string(mdBytes), "first note") || !strings.Contains(string(mdBytes), "second note") {
		t.Fatalf("recovered messages.md missing content (err=%v):\n%s", err, string(mdBytes))
	}
}
