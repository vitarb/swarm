package node

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

const (
	inboxJSONL = "messages.jsonl"
	inboxMD    = "messages.md"
	inboxSeq   = "seq"
)

// deliver appends messages the inbox does not hold yet, in seq order, to
// both inbox files. The server repeats a delivery until a report shows the
// new seq, so a message already written is skipped. A write that fails
// returns the error, so the poll loop backs off before the repeat.
func (a *attempt) deliver(msgs []model.Message) error {
	msgs = slices.Clone(msgs)
	slices.SortFunc(msgs, func(x, y model.Message) int { return cmp.Compare(x.Seq, y.Seq) })
	a.mu.Lock()
	defer a.mu.Unlock()
	wrote := false
	var err error
	for _, m := range msgs {
		if m.Seq <= a.inbox {
			continue
		}
		var line []byte
		line, err = json.Marshal(m)
		if err == nil {
			// The JSONL file first: it is what a restarted agent counts from.
			err = appendFile(filepath.Join(a.dir.Inbox(), inboxJSONL), append(line, '\n'))
		}
		if err == nil {
			err = appendFile(filepath.Join(a.dir.Inbox(), inboxMD), []byte(renderMessage(m)))
		}
		if err == nil {
			// Publish monotonic seq marker ONLY after both JSONL and Markdown
			// are durable so worker hooks never observe an incomplete write.
			err = spool.WriteFile(filepath.Join(a.dir.Inbox(), inboxSeq), []byte(strconv.FormatUint(m.Seq, 10)+"\n"))
		}
		if err != nil {
			err = fmt.Errorf("writing the inbox of %s: %w", a.id, err)
			break
		}
		a.inbox, wrote = m.Seq, true
	}
	if wrote {
		a.n.kick()
	}
	return err
}

func renderMessage(m model.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s from %s\n\nid: %s", m.Kind, m.From, m.ID)
	if m.ReplyTo != "" {
		fmt.Fprintf(&b, " (reply to %s)", m.ReplyTo)
	}
	fmt.Fprintf(&b, "\n\n%s\n", strings.TrimRight(m.Body, "\n"))
	for _, f := range m.Artifacts {
		fmt.Fprintf(&b, "\nattachment: %s (%d bytes, sha256 %s)\n", f.Path, f.Size, f.Digest)
	}
	b.WriteString("\n")
	return b.String()
}

func appendFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// lastInboxSeq is the highest seq in an inbox's JSONL file; 0 when none.
func lastInboxSeq(dir string) uint64 {
	msgs := readInboxJSONL(dir)
	if len(msgs) == 0 {
		return 0
	}
	return msgs[len(msgs)-1].Seq
}

// recoverInbox replays completed JSONL records and repairs messages.md and the
// monotonic seq marker if a previous node process crashed between appending
// JSONL and publishing the Markdown/seq files. That guarantees recovery never
// acknowledges a seq to the server without a readable inbox on disk.
func recoverInbox(dir string) uint64 {
	msgs := readInboxJSONL(dir)
	if len(msgs) == 0 {
		return 0
	}
	last := msgs[len(msgs)-1].Seq
	seqBytes, seqErr := os.ReadFile(filepath.Join(dir, inboxSeq))
	markerSeq, _ := strconv.ParseUint(strings.TrimSpace(string(seqBytes)), 10, 64)
	_, mdErr := os.Stat(filepath.Join(dir, inboxMD))
	if seqErr != nil || markerSeq < last || mdErr != nil {
		var b strings.Builder
		for _, m := range msgs {
			b.WriteString(renderMessage(m))
		}
		_ = os.MkdirAll(dir, 0o755)
		if err := spool.WriteFile(filepath.Join(dir, inboxMD), []byte(b.String())); err != nil {
			return markerSeq
		}
		if err := spool.WriteFile(filepath.Join(dir, inboxSeq), []byte(strconv.FormatUint(last, 10)+"\n")); err != nil {
			return markerSeq
		}
	}
	return last
}

// readInboxJSONL parses newline-terminated records from messages.jsonl,
// deduplicated and sorted by Seq (ignoring any incomplete trailing line).
func readInboxJSONL(dir string) []model.Message {
	data, err := os.ReadFile(filepath.Join(dir, inboxJSONL))
	if err != nil || len(data) == 0 {
		return nil
	}
	lastNL := strings.LastIndexByte(string(data), '\n')
	if lastNL < 0 {
		return nil
	}
	bySeq := map[uint64]model.Message{}
	sc := bufio.NewScanner(strings.NewReader(string(data[:lastNL+1])))
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		var m model.Message
		if json.Unmarshal(sc.Bytes(), &m) == nil && m.Seq > 0 {
			bySeq[m.Seq] = m
		}
	}
	if len(bySeq) == 0 {
		return nil
	}
	out := make([]model.Message, 0, len(bySeq))
	for _, m := range bySeq {
		out = append(out, m)
	}
	slices.SortFunc(out, func(x, y model.Message) int { return cmp.Compare(x.Seq, y.Seq) })
	return out
}
