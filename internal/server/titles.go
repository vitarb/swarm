package server

import (
	"crypto/rand"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/scrub"
)

// RequestTitle asks an idle model for a shared purpose. The caller can
// select a run but cannot supply arbitrary prompts or pick a provider.
func (e *Engine) RequestTitle(id model.RunID, caller Caller) error {
	if caller.Attempt != "" {
		return forbidden("an agent cannot request a run title")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	rs := e.runs[id]
	if rs == nil {
		return notFound("no run %s", id)
	}
	now := e.now()
	if rs.title != nil || now.Before(rs.titleAfter) {
		return nil
	}
	titles := titleInputs(rs.run)
	if len(titles) < 2 {
		return nil
	}
	chosen, best := e.idleModel(now, false)
	if chosen != nil {
		chosen.display = &displayOffer{
			run: id, until: now.Add(api.TitleBudget),
			title: &api.TitleJob{ID: rand.Text(), Model: best.Model, Titles: titles},
		}
		rs.titleInputs = titles
		rs.titleAfter = now.Add(api.TitleInterval)
		chosen.notify()
	}
	return nil
}

// Implicit runs inherit the first agent's title. Leave a distinct
// operator-supplied goal alone. Check commands and prompts are never input.
func titleInputs(run *model.Run) []string {
	var sc scrub.Scrubber
	clean := func(s string) string {
		s = sc.Scrub(strings.ToValidUTF8(s, ""))
		if strings.Contains(s, "[REDACTED:") {
			return ""
		}
		return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
			return r == utf8.RuneError || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
		}), " ")
	}
	rawClean := func(s string) string {
		return strings.Join(strings.FieldsFunc(strings.ToValidUTF8(s, ""), func(r rune) bool {
			return r == utf8.RuneError || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
		}), " ")
	}
	goal := rawClean(run.Spec.Goal)
	var titles []string
	seenFirst := false
	for _, id := range run.Order {
		t := run.Tasks[id].Spec
		if t.Kind != model.KindAgent {
			continue
		}
		if !seenFirst {
			seenFirst = true
			if goal != "" && rawClean(t.Title) != goal {
				return nil
			}
		}
		title := clean(t.Title)
		if title == "" || title == string(id) {
			continue
		}
		if r := []rune(title); len(r) > 120 {
			title = string(r[:120])
		}
		if slices.Contains(titles, title) {
			continue
		}
		// An open run is reused for the same checkout. Keep its
		// original anchor and the most recent distinct task titles.
		if len(titles) == 8 {
			titles = slices.Delete(titles, 1, 2)
		}
		titles = append(titles, title)
	}
	return titles
}

func (e *Engine) acceptTitle(n *NodeState, c *conn, result *api.TitleResult) {
	job := c.display
	if job == nil || job.title == nil {
		return
	}
	if n.Draining || !e.now().Before(job.until) {
		c.display = nil
		return
	}
	if result == nil || result.ID != job.title.ID || job.deliveries == 0 {
		return
	}
	c.display = nil
	rs := e.runs[job.run]
	if rs == nil || rs.title != nil || !slices.Equal(job.title.Titles, titleInputs(rs.run)) {
		return
	}
	var sc scrub.Scrubber
	text := strings.TrimSpace(result.Text)
	if text == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > 72 ||
		strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 ||
		sc.Scrub(text) != text {
		return
	}
	rs.title = &api.RunTitle{Text: text, Model: job.title.Model, Node: n.ID}
	rs.dirty = true
}
