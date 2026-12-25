package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

func TestChannelCommittedEvents(t *testing.T) {
	c, err := newChannel(t.Context(), []string{"q1", "q2"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.engine.Shutdown()
	commit := func(window int, posts ...channelPost) channelResult {
		t.Helper()
		got, err := c.commit(t.Context(), channelBatch{&window, posts})
		if err != nil {
			t.Fatal(err)
		}
		if got.Window != window || got.Run == "" || got.Messages == nil || got.Board == nil {
			t.Fatalf("bad envelope %+v", got)
		}
		return got
	}
	dm := channelPost{"q2", "q1", "hello"}
	note := channelPost{"q1", "", "ready"}
	drop := channelPost{"q1", "", "-"}
	first := commit(-3, dm, note, dm)
	if len(first.Messages) != 2 || first.Messages[0].channelPost != dm || first.Messages[0].ID == first.Messages[1].ID || len(first.Board) != 1 || first.Board[0].channelPost != note {
		t.Fatalf("%+v", first)
	}
	second := commit(-2)
	if len(second.Messages) != 0 || len(second.Board) != 1 || second.Board[0] != first.Board[0] {
		t.Fatalf("%+v", second)
	}
	third := commit(-1, note)
	if len(third.Board) != 1 || third.Board[0].Window != -1 || third.Board[0].ID == first.Board[0].ID {
		t.Fatalf("%+v", third)
	}
	if r := commit(0, drop); len(r.Board) != 0 {
		t.Fatalf("%+v", r)
	}
	last := commit(1, drop, note, drop, note)
	if len(last.Board) != 1 || last.Board[0].Window != 1 || last.Board[0].ID == first.Board[0].ID {
		t.Fatalf("%+v", last)
	}
	// Independently fold the engine's committed log. Check the receipts, the
	// concrete DM route and the complete board replacement chain.
	events, err := c.engine.Events(t.Context(), c.run, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	run, err := model.Fold(events.Events)
	if err != nil {
		t.Fatal(err)
	}
	m := run.Messages[0]
	if m.ID != first.Messages[0].ID || m.From != "lead:q2" || len(m.Recipients) != 1 || m.Recipients[0] != "lead:q1" {
		t.Fatalf("unexpected DM %+v", m)
	}
	board := run.BoardEntries()
	if len(board) != 4 || board[0].Validity != model.BoardSuperseded || board[1].Validity != model.BoardRetracted || board[2].Validity != model.BoardRetracted || board[3].ID != last.Board[0].ID || !board[3].Active() {
		t.Fatalf("unexpected board %+v", board)
	}
}

func TestChannelFailClosed(t *testing.T) {
	cases := []string{
		`{"window":0,"posts":[{"from":"q1","to":"q2","text":"valid"},{"from":"q2","to":"q2","text":"self"}]}`,
		`{"window":0,"posts":[{"from":"q1","to":"intruder","text":"private"}]}`,
		`{"window":0,"posts":[{"from":"intruder","text":"hello"}]}`,
		`{"window":-1,"posts":[]}`,
		`{"posts":[]}`,
		`{"not-json"`,
	}
	for _, bad := range cases {
		var out, diag bytes.Buffer
		in := strings.NewReader("{\"window\":-1,\"posts\":[]}\n" + bad + "\n{\"window\":1,\"posts\":[]}\n")
		c := &cli{stdin: in, stdout: &out, stderr: &diag}
		if runChannel(c, []string{"--members", "q1,q2"}) == 0 || diag.Len() == 0 || bytes.Count(out.Bytes(), []byte("\n")) != 1 {
			t.Fatalf("%s: out=%q stderr=%q", bad, out.String(), diag.String())
		}
		var got channelResult
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Run == "" || got.Window != -1 || got.Messages == nil || got.Board == nil {
			t.Fatalf("response %+v err=%v", got, err)
		}
	}
}
