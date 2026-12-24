package server

import (
	"crypto/rand"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/scrub"
)

type summarySource struct {
	seq   uint64
	ref   api.Evidence
	event string
}

// The worker sees numbered excerpts. It never supplies the evidence, node,
// timestamp or sequence associated with the resulting annotation.
type summaryOffer struct {
	request api.SummaryJob
	sources []summarySource
}

func (rs *runState) pendingSummary() uint64 {
	if len(rs.summarySources) == 0 || rs.summarySources[0].seq <= rs.summarySeq {
		return 0
	}
	return rs.summarySources[0].seq
}

// RequestSummary is a hint from a lead viewing a run. No work is queued when
// models are busy. Artifact reads and scrubbing stay outside the engine lock.
func (e *Engine) RequestSummary(id model.RunID, caller Caller, read func(model.Digest) string) error {
	if caller.Attempt != "" {
		return forbidden("an agent cannot request a run summary")
	}
	e.mu.Lock()
	e.summaryFunnel.Requested++
	rs := e.runs[id]
	if rs == nil {
		e.mu.Unlock()
		return notFound("no run %s", id)
	}
	now := e.now()
	seq := rs.pendingSummary()
	if seq == 0 {
		e.summaryFunnel.SkippedNoEvidence++
		e.mu.Unlock()
		return nil
	}
	if now.Before(rs.summaryAfter) {
		e.summaryFunnel.SkippedCooldown++
		e.mu.Unlock()
		return nil
	}
	if c, _ := e.idleModel(now, true); c == nil {
		e.summaryFunnel.SkippedNoModel++
		e.mu.Unlock()
		return nil
	}
	batch := rs.summaryBatch()
	e.mu.Unlock()
	if !batch.excerpts(read) {
		e.mu.Lock()
		e.summaryFunnel.SkippedEmptyExcerpt++
		e.mu.Unlock()
		return nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	now = e.now()
	if e.runs[id] != rs || rs.pendingSummary() != seq {
		e.summaryFunnel.SkippedNoEvidence++
		return nil
	}
	if now.Before(rs.summaryAfter) {
		e.summaryFunnel.SkippedCooldown++
		return nil
	}
	chosen, best := e.idleModel(now, true)
	if chosen == nil {
		e.summaryFunnel.SkippedNoModel++
		return nil
	}
	batch.request.ID, batch.request.Model = rand.Text(), best.Model
	chosen.display = &displayOffer{run: id, until: now.Add(api.SummaryBudget), summary: batch}
	e.summaryFunnel.Offered++
	rs.summaryAfter = now.Add(api.SummaryInterval)
	chosen.notify()
	return nil
}

// Capture immutable source IDs under the lock, including older context
// that may explain the new result. Do not send prompts or tool logs.
func (rs *runState) summaryBatch() *summaryOffer {
	b := &summaryOffer{sources: rs.summarySources}
	for _, src := range b.sources {
		in := api.SummaryInput{Agent: src.ref.Agent, Event: src.event}
		if src.ref.MessageID != "" {
			in.Excerpt = rs.events[src.seq-1].Body.(*model.MessagePosted).Body
		}
		if t := rs.run.Tasks[model.TaskID(in.Agent)]; t != nil && t.Spec.Title != in.Agent {
			in.Title = t.Spec.Title
		}
		b.request.Inputs = append(b.request.Inputs, in)
	}
	if len(rs.insights) > 0 {
		b.request.Previous = rs.insights[0].Text
	}
	return b
}

func (b *summaryOffer) excerpts(read func(model.Digest) string) bool {
	var sc scrub.Scrubber
	for i, src := range b.sources {
		ref := src.ref
		in := &b.request.Inputs[i]
		if ref.Result != "" {
			in.Excerpt = read(model.Digest(ref.Result))
		}
		in.Excerpt = excerpt(sc.Scrub(in.Excerpt))
		in.Title = excerpt(sc.Scrub(in.Title))
		if r := []rune(in.Title); len(r) > 120 {
			in.Title = string(r[:120])
		}
	}
	return slices.ContainsFunc(b.request.Inputs, func(in api.SummaryInput) bool { return in.Excerpt != "" })
}

// Keep conclusions as well as opening findings, including Markdown tables.
// Skip fenced code (matching opening fence char and length), terminal control
// characters, invalid UTF-8 and redacted lines.
func excerpt(text string) string {
	var lines []string
	var fenceChar byte
	var fenceLen, fenceDepth, maxIndent int
	for line := range strings.SplitSeq(strings.ToValidUTF8(text, ""), "\n") {
		body, depth, indent := fenceContent(line, fenceLen == 0)
		ch, n := fenceRun(body)
		if fenceLen > 0 {
			if depth == fenceDepth && indent <= maxIndent && ch == fenceChar && n >= fenceLen && strings.TrimSpace(body[n:]) == "" {
				fenceLen = 0
			}
			continue
		}
		if n >= 3 {
			fenceChar, fenceLen, fenceDepth, maxIndent = ch, n, depth, indent+3
			continue
		}
		if body == "" || strings.Contains(line, "[REDACTED:") || strings.HasPrefix(body, "$ ") {
			continue
		}
		line = strings.ReplaceAll(strings.ReplaceAll(line, "**", ""), "`", "")
		lines = append(lines, line)
	}
	s := strings.Join(strings.FieldsFunc(strings.Join(lines, " "), func(r rune) bool {
		return r == utf8.RuneError || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}), " ")
	if r := []rune(s); len(r) > api.SummaryExcerptLimit {
		const head = api.SummaryExcerptLimit * 3 / 5
		return string(r[:head]) + " … " + string(r[len(r)-(api.SummaryExcerptLimit-head-3):])
	}
	return s
}

var markdownListMarker = regexp.MustCompile(`^(?:[-+*]|[0-9]{1,9}[.)]) +`)

// Opening fences can follow list markers. Closing fences must stay within
// the same quote depth and up to three spaces of the list's content column.
// A literal blockquote or list example inside code must never end the fence.
func fenceContent(line string, opening bool) (body string, depth, indent int) {
	if opening {
		line = strings.TrimPrefix(line, "\ufeff")
	}
	line = strings.ReplaceAll(line, "\t", "    ")
	for {
		body = strings.TrimLeft(line, " ")
		if strings.HasPrefix(body, ">") {
			depth++
			indent = 0
			line = strings.TrimPrefix(body[1:], " ")
			continue
		}
		if opening {
			if marker := markdownListMarker.FindString(body); marker != "" {
				indent += len(line) - len(body) + len(marker)
				line = body[len(marker):]
				continue
			}
		} else {
			indent += len(line) - len(body)
		}
		return body, depth, indent
	}
}

func fenceRun(line string) (byte, int) {
	if len(line) < 3 || (line[0] != '`' && line[0] != '~') {
		return 0, 0
	}
	ch := line[0]
	n := 0
	for n < len(line) && line[n] == ch {
		n++
	}
	return ch, n
}

func (e *Engine) acceptSummary(n *NodeState, c *conn, result *api.SummaryResult) {
	job := c.display
	if job == nil || job.summary == nil {
		return
	}
	if n.Draining || !e.now().Before(job.until) {
		e.summaryFunnel.ExpiredOrPreempted++
		c.display = nil
		return
	}
	b := job.summary
	if result == nil || result.ID != b.request.ID || job.deliveries == 0 {
		return
	}
	c.display = nil
	rs := e.runs[job.run]
	seq := b.sources[0].seq
	if rs == nil || rs.pendingSummary() != seq {
		e.summaryFunnel.ExpiredOrPreempted++
		return
	}
	if result.Abstained && result.Text == "" && len(result.Sources) == 0 {
		if result.Malformed {
			e.summaryFunnel.Rejected++
		} else {
			e.summaryFunnel.Abstained++
		}
		rs.summarySeq, rs.dirty = seq, true
		return
	}
	if result.Abstained || !b.request.SupportsObservation(result.Text, result.Sources) {
		e.summaryFunnel.Rejected++
		return
	}
	m := api.Milestone{Kind: "insight", Text: result.Text, Node: n.ID, Model: b.request.Model}
	for _, num := range result.Sources {
		src := b.sources[num-1]
		m.Seq = max(m.Seq, src.seq)
		m.Sources = append(m.Sources, src.ref)
	}
	if m.Seq <= rs.summarySeq {
		e.summaryFunnel.Rejected++
		return
	} // every annotation needs new evidence
	m.Time = rs.events[m.Seq-1].Time
	rs.insights = append([]api.Milestone{m}, rs.insights[:min(15, len(rs.insights))]...)
	rs.summarySeq, rs.dirty = seq, true
	e.summaryFunnel.Accepted++
}
