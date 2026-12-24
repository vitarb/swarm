package supervisor

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/stream"
)

// readStream consumes an agent's stdout: events go to the stream log and
// into the progress; the tracker and outcome are kept for the result.
func (r *run) readStream(rd io.Reader, driver stream.Driver, events io.Writer) {
	c := stream.Consumer{
		Driver:       driver,
		MaxLineBytes: r.lim.maxLineBytes,
		Scrub:        r.scrubLine,
		Now:          r.lim.now,
		Hooks: stream.Hooks{
			// Drivers rebuild text from parsed fields; scrub it again.
			Transform: func(ev stream.Event) stream.Event {
				ev.Summary, ev.Text = r.sc.Scrub(ev.Summary), r.sc.Scrub(ev.Text)
				ev.File, ev.Code = r.sc.Scrub(ev.File), r.sc.Scrub(ev.Code)
				ev.Output = r.sc.Scrub(ev.Output)
				for i, p := range ev.EditPaths {
					ev.EditPaths[i] = r.sc.Scrub(p)
				}
				return ev
			},
			Observe: func(ev stream.Event, p *stream.Progress) { r.observe(ev, p, events) },
			Idle:    func(*stream.Progress) { r.prog.output(nil) },
		},
	}
	// A read error is the pipe closed after the grace: keep what was read.
	start := r.jobStarted
	if start.IsZero() {
		start = r.res.Started
	}
	r.tracker, r.outcome, _ = c.Consume(rd, stream.NewProgress(r.job.Harness, start))
}

// scrubLine scrubs a stdout line before the driver parses it, because a
// driver cuts long values for its summaries and half a secret no longer
// matches afterwards. A JSON line is scrubbed string by string and
// re-encoded: inside a JSON string a secret may be escaped and not match
// as raw text, and a pattern matched across the quoting could break the
// JSON the driver needs.
func (r *run) scrubLine(line []byte) []byte {
	var v any
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if d.Decode(&v) == nil && !d.More() {
		if out, err := json.Marshal(r.sc.Value(v)); err == nil {
			return out
		}
	}
	return []byte(r.sc.Scrub(string(line)))
}

// observe records one event in the stream log and the progress. Progress
// is written at once for the events a watcher most wants to see.
func (r *run) observe(ev stream.Event, sp *stream.Progress, events io.Writer) {
	if ev.Kind == stream.KindToolEnd && ev.IsError {
		r.toolErrors++
	}
	if ev.Kind != stream.KindUsage { // token counts go to the progress and the result
		outText := ev.Output
		if ev.Kind == stream.KindToolEnd && !ev.IsError && outText != "" {
			if lf, ok := events.(*logFile); ok && lf.NearCap(75) {
				outText = ""
			}
		}
		r.writeJSONLine(events, api.LogEvent{
			T:          r.lim.now().UTC(),
			Kind:       string(ev.Kind),
			Summary:    bound(ev.Summary, r.lim.summaryChars),
			Tool:       ev.ToolName,
			File:       bound(ev.File, 160),
			Code:       bound(ev.Code, 3600),
			Output:     bound(outText, 600),
			DurationMS: ev.DurationMS,
			Error:      ev.IsError,
		})
	}
	activeName, activeSince, activeCount := sp.ActiveTool()
	editedFiles, editCount := sp.EditedFiles()
	force := false
	switch ev.Kind {
	case stream.KindInit, stream.KindToolStart, stream.KindResult, stream.KindError:
		force = true
	}
	r.prog.update(force, func(p *spool.Progress) {
		p.Output = r.lim.now()
		p.Phase = sp.Phase
		p.LastAction = bound(sp.LastAction, r.lim.actionChars)
		p.Turns, p.ToolCalls, p.ToolErrors = sp.TurnCount, sp.ToolCalls, r.toolErrors
		p.Usage = modelUsage(sp.Usage)
		p.ActiveTool = activeName
		p.ActiveToolSince = activeSince
		p.ActiveToolCount = activeCount
		p.EditedFiles = editedFiles
		p.EditCount = editCount
	})
}

// judgeAgent decides an agent's outcome. Whatever final text there is goes
// to answer.md, also for a failed attempt: a partial answer helps whoever
// looks into the failure.
func (r *run) judgeAgent(exit int, terminated bool) {
	out := r.outcome
	r.res.Usage = modelUsage(out.Usage)
	r.res.Metrics.Turns, r.res.Metrics.ToolCalls, r.res.Metrics.ToolErrors = out.TurnCount, out.ToolCalls, r.toolErrors
	r.res.Metrics.AgentMS = r.agentMS
	r.res.Metrics.ToolMS = out.ToolMS
	r.res.Metrics.ToolTimingComplete = out.ToolTimingComplete
	r.res.Metrics.FirstEventMS = out.FirstEventMS
	if !terminated || (out.BoardRead != nil && *out.BoardRead) {
		r.res.Metrics.BoardRead = out.BoardRead
	}
	if out.FinalText != "" {
		r.res.Answer = r.writeAnswer(out.FinalText)
	}
	if terminated {
		return
	}
	_, invalid := r.tracker.Validate("the stream log")
	switch {
	case exit != 0:
		msg := fmt.Sprintf("%s exited with status %d", r.job.Harness, exit)
		detail := cmp.Or(out.LastErrorDetail, r.exitDetail())
		if d := r.exitDetail(); d != "" {
			msg += ": " + d
		}
		if isProviderRefusal(detail) {
			r.fail(model.FailRefusal, msg)
		} else {
			r.fail(model.FailExit, msg)
		}
	case out.ResultIsError:
		msg := cmp.Or(out.LastErrorMsg, r.job.Harness+" reported an error result")
		detail := cmp.Or(out.LastErrorDetail, out.LastErrorMsg)
		switch {
		case isProviderRefusal(detail):
			r.fail(model.FailRefusal, msg)
		case out.ToolCalls == 0 && strings.TrimSpace(out.FinalText) == "" && isTransientConnReset(msg):
			r.res.Outcome = model.OutcomeFailed
			r.res.Error = &model.Failure{Code: model.FailResultError, Message: r.message(msg), Infra: true}
		default:
			r.fail(model.FailResultError, msg)
		}
	case errors.Is(invalid, stream.ErrIncomplete):
		r.fail(model.FailIncomplete, invalid.Error())
	case invalid != nil:
		r.fail(model.FailNoOutput, invalid.Error())
	default:
		r.res.Outcome = model.OutcomeDone
	}
}

// isProviderRefusal matches confirmed terminal provider safety/policy classifier
// refusals (e.g. OpenAI/Codex Daybreak usage-policy blocks, Gemini safety
// blocks, Anthropic content-filtering refusals). Checked strictly on terminal
// harness error detail — never on model prose, tool output, recovered errors,
// or HTTP auth/quota/rate-limit errors.
func isProviderRefusal(detail string) bool {
	low := strings.ToLower(strings.TrimSpace(detail))
	if low == "" {
		return false
	}
	for _, reject := range []string{
		"http 401", "http 403", "status 401", "status 403",
		"unauthorized", "invalid api key", "authentication",
		"rate limit", "too many requests", "insufficient_quota", "billing",
	} {
		if strings.Contains(low, reject) {
			return false
		}
	}
	for _, pat := range []string{
		"violating our usage policy",
		"flagged as potentially violating",
		"content_policy_violation",
		"usage_policy_violation",
		"blocked by safety",
		"safety_policy",
		"prohibited_content",
		"content filtering policy",
		"output blocked by content filtering",
		"invalid_prompt",
	} {
		if strings.Contains(low, pat) {
			return true
		}
	}
	return false
}

// isTransientConnReset matches confirmed socket/gateway disconnects before an
// agent produced any tool calls or output so the server can auto-retry them.
func isTransientConnReset(msg string) bool {
	low := strings.ToLower(msg)
	for _, pat := range []string{
		"econnreset",
		"econnrefused",
		"socket hang up",
		"connection reset by peer",
		"http 502",
		"http 503",
		"http 504",
		"status 502",
		"status 503",
		"status 504",
		"502 bad gateway",
		"503 service unavailable",
		"504 gateway timeout",
	} {
		if strings.Contains(low, pat) {
			return true
		}
	}
	return false
}

// exitDetail explains a non-zero exit: the harness's last error, else the
// end of its stderr.
func (r *run) exitDetail() string {
	if r.outcome.LastErrorMsg != "" {
		return r.outcome.LastErrorMsg
	}
	if r.stderr == nil {
		return ""
	}
	return tailText(r.stderr.tail)
}

// tailText is the last lines of some output as a failure message cites them.
func tailText(lines []string) string {
	tail := strings.TrimSpace(strings.Join(lines, "\n"))
	if n := utf8.RuneCountInString(tail); n > 1000 {
		tail = "…" + string([]rune(tail)[n-1000:])
	}
	return tail
}

// answerMarker ends an answer cut at the cap.
const answerMarker = "\n\n[swarm: answer truncated]"

// writeAnswer writes the final text, scrubbed and capped, and reports
// whether answer.md now holds it.
func (r *run) writeAnswer(text string) bool {
	b := []byte(r.sc.Scrub(text))
	if n := r.lim.answerBytes; len(b) > n {
		for n > 0 && !utf8.RuneStart(b[n]) {
			n-- // do not split a character
		}
		b = append(b[:n:n], answerMarker...)
	}
	return spool.WriteFile(r.dir.Answer(), append(b, '\n')) == nil
}

func (r *run) writeJSONLine(w io.Writer, v any) {
	b, err := json.Marshal(v)
	if err == nil {
		_, _ = w.Write(append(b, '\n'))
	}
}
