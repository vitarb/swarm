package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/ui"
)

func TestV5BroadcastRecipientAndMemberHeader(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	page := &ui.Page{
		Run: ui.Head{
			ID:      "r-v5",
			Repo:    "swarm",
			Status:  "open",
			Primary: "main",
			Members: []ui.Member{
				{ID: "main", Status: "active", Primary: true},
				{ID: "metrics", Status: "planning", Focus: "metrics"},
			},
			Created: now.Add(-time.Minute),
			Totals:  ui.Totals{Agents: map[string]int{"blocked": 1}},
		},
		Agents: []ui.Row{
			{
				Agent: client.Agent{
					ID:         "met-impl",
					Run:        "r-v5",
					Title:      "Add metrics",
					Stage:      "build",
					Track:      "met",
					ProposedBy: "lead:metrics",
					State:      "blocked",
					Hold:       true,
					ReadyGate:  true,
					Applied:    true,
					AppliedIn:  []client.ApplyReceiptInfo{{Checkout: "host-a:/repo", By: "lead:main", Time: now}},
				},
				DisplayState: "gate",
				Created:      now.Add(-30 * time.Second),
			},
		},
		Messages: []ui.Message{
			{
				ID:         "m1",
				Time:       now,
				From:       "w1",
				To:         "peers",
				Recipients: []string{"w2", "w3"},
				Kind:       "note",
				Body:       "API contract updated",
			},
		},
		Now: now,
	}

	if got := formatMessageRecipient(page.Messages[0]); got != "peers (w2, w3)" {
		t.Fatalf("formatMessageRecipient = %q, want %q", got, "peers (w2, w3)")
	}
	snap := Snapshot{
		Page:      page,
		Now:       now,
		PinnedID:  "met-impl",
		View:      "message",
		MessageID: "m1",
	}
	frame := Render(snap, Options{}, 120, 30)
	if !strings.Contains(frame, "2 members") {
		t.Errorf("top bar missing member count:\n%s", frame)
	}
	if !strings.Contains(frame, "w1 to peers (w2, w3)") {
		t.Errorf("inspector missing expanded peer recipients:\n%s", frame)
	}

	var ctxLines []string
	Scrubber{}.agentContext(page.Agents[0], func(_, text string) { ctxLines = append(ctxLines, text) })
	joined := strings.Join(ctxLines, "\n")
	for _, want := range []string{"track met", "proposed by lead:metrics", "applied lead:main@host-a:/repo"} {
		if !strings.Contains(joined, want) {
			t.Errorf("agentContext missing %q:\n%s", want, joined)
		}
	}

	var byLines []string
	Scrubber{}.agentContext(ui.Row{Agent: client.Agent{ID: "alerts", By: "lead:peer-alerts", Track: "alerts"}}, func(_, text string) { byLines = append(byLines, text) })
	if got := strings.Join(byLines, "\n"); !strings.Contains(got, "by peer-alerts") {
		t.Errorf("agentContext missing peer owner attribution:\n%s", got)
	}
}

func TestScrubPeerReceipt(t *testing.T) {
	s := parallelRun(1)
	r := &s.Page.Agents[0]
	r.AppliedIn = []client.ApplyReceiptInfo{{Checkout: "private-peer:/srv/team/work", By: "lead:reviewer"}}
	s.PinnedID = r.ID
	body := strings.Join(inspectorBody(s, *r, Scrubber{Enabled: true}, 160, 30), " ")
	if strings.Contains(body, "private-peer") || strings.Contains(body, "/srv") || !strings.Contains(body, "lead:reviewer") {
		t.Fatalf("scrubbed receipt: %s", body)
	}
}

func TestFocusedGatePreview(t *testing.T) {
	r := ui.Row{Agent: client.Agent{ID: "integrate", ReadyGate: true, State: "blocked", LastAuthor: "lead:reviewer", Why: "Release revision 8"}, GatePrompt: strings.Repeat("a", 64)}
	s := Snapshot{Page: &ui.Page{Agents: []ui.Row{r}}, SelectedID: r.ID, PinnedID: r.ID, Artifact: &artifact{digest: r.GatePrompt, text: "Review the revised patch."}}
	for _, scrub := range []bool{false, true} {
		digest, _ := s.previewTarget(s.layout(Options{Scrub: scrub}, 120, 30))
		if scrub && digest != "" || !scrub && digest != r.GatePrompt {
			t.Errorf("scrub %v requested %q", scrub, digest)
		}
		got := strings.Join(inspectorBody(s, r, Scrubber{Enabled: scrub}, 100, 18), " ")
		if !strings.Contains(got, "revision 8") || strings.Contains(got, "Review the revised patch.") == scrub {
			t.Errorf("scrub %v rendered %s", scrub, got)
		}
	}
}
