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

func TestMountedInputsManifestAndBrief(t *testing.T) {
	// Empty inputs dir returns nil (zero overhead on solo tasks).
	emptyDir := t.TempDir()
	if items, total := mountedInputsManifest(emptyDir); len(items) != 0 || total != 0 {
		t.Fatalf("empty dir manifest = (%v, %d), want (nil, 0)", items, total)
	}

	// Populated inputs dir lists reserved _* files first with line/byte sizes.
	dir := t.TempDir()
	mustWrite := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("w1/result.md", []byte("line1\nline2\n"))
	mustWrite("_diff/diff.patch", []byte("diff --git a/a.go b/a.go\n+ok\n"))
	mustWrite("_board.md", []byte("# Run Board\n- [finding] (w1, m1): fact\n"))
	mustWrite("_files/blob.bin", []byte{0x00, 0x01, 0x02, 0x03})

	items, total := mountedInputsManifest(dir)
	if total != 4 || len(items) != 4 {
		t.Fatalf("manifest = (%v, %d), want 4 entries", items, total)
	}
	// Reserved _* entries sorted ahead of w1/result.md.
	if !strings.HasPrefix(items[0], "_board.md (2L, ") ||
		!strings.HasPrefix(items[1], "_diff/diff.patch (2L, ") ||
		items[2] != "_files/blob.bin (4B)" ||
		!strings.HasPrefix(items[3], "w1/result.md (2L, ") {
		t.Fatalf("unexpected manifest order/format: %#v", items)
	}

	got := briefWithOptions(api.Assignment{
		Task: model.TaskSpec{ID: "review", ReadOnly: true},
	}, nil, briefOptions{
		hasBoard:           true,
		mountedInputs:      items,
		mountedInputsTotal: total,
	})
	if !strings.Contains(got, "Mounted in /inputs/ (exact): _board.md") ||
		!strings.Contains(got, "Do not probe unlisted /inputs/ paths.") {
		t.Fatalf("brief missing exact mounted inputs line:\n%s", got)
	}

	// Truncated manifest (> maxBriefMountedInputs) still includes all _* entries
	// and reports +N more without claiming only listed files exist.
	manyDir := t.TempDir()
	for i := range 10 {
		rel := filepath.Join("t"+string(rune('a'+i)), "result.md")
		if err := os.MkdirAll(filepath.Join(manyDir, filepath.Dir(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(manyDir, rel), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(manyDir, "_board.md"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manyItems, manyTotal := mountedInputsManifest(manyDir)
	if manyTotal != 11 || len(manyItems) != maxBriefMountedInputs || !strings.HasPrefix(manyItems[0], "_board.md") {
		t.Fatalf("unexpected truncated manifest: (%v, %d)", manyItems, manyTotal)
	}
	gotTrunc := briefWithOptions(api.Assignment{Task: model.TaskSpec{ID: "accept"}}, nil, briefOptions{
		mountedInputs:      manyItems,
		mountedInputsTotal: manyTotal,
	})
	if !strings.Contains(gotTrunc, "Mounted in /inputs/ (11 files; all /inputs/_* listed):") || !strings.Contains(gotTrunc, "+3 more.") {
		t.Fatalf("brief missing truncated mounted inputs line:\n%s", gotTrunc)
	}
	if strings.Contains(gotTrunc, "Do not probe unlisted /inputs/ paths.") {
		t.Fatalf("truncated manifest must not claim only listed paths exist:\n%s", gotTrunc)
	}
}
