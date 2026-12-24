package ui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestProjectV5MembersReceiptsAndProposedGate(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	var evs []model.Event
	apply := func(actor string, at time.Time, body model.Body) {
		evs = append(evs, model.Event{Seq: uint64(len(evs) + 1), Time: at, Actor: actor, Body: body})
	}

	apply(model.ActorMember("main"), now.Add(-20*time.Minute), &model.RunCreated{
		Run: "r-v5",
		Spec: model.RunSpec{
			Repo:      "swarm",
			RepoKey:   "github.com/vitarb/swarm",
			Session:   "s1",
			Goal:      "shared v5 run",
			Workspace: model.Workspace{Deps: model.DepsNone},
			Defaults:  model.Defaults{Harness: "pi", Resources: res()},
			Policy:    model.Policy{MaxTasks: 64, MaxParallel: 4, MaxDepth: 2, MaxAttempts: 2, PendingTimeoutSeconds: 600},
		},
		Base: model.Base{Commit: gh("a"), Tree: gh("b")},
		Primary: &model.MemberJoined{
			ID:       "main",
			ClientID: "c-main",
			Status:   model.MemberActive,
			Focus:    "core",
			Scope:    []string{"internal/server"},
			Checkout: "host-a:/repo",
		},
	})
	apply(model.ActorMember("metrics"), now.Add(-18*time.Minute), &model.MemberJoined{
		ID:       "metrics",
		ClientID: "c-metrics",
		Status:   model.MemberPlanning,
		Focus:    "metrics",
		Scope:    []string{"internal/api"},
		Checkout: "host-a:/wt-metrics",
	})
	apply(model.ActorMember("metrics"), now.Add(-2*time.Minute), &model.TaskDeclared{
		Spec: model.TaskSpec{
			ID:        "met-impl",
			Kind:      model.KindAgent,
			Title:     "Add metrics",
			Stage:     "build",
			Track:     "met",
			Hold:      true,
			Harness:   "pi",
			Prompt:    dg("1"),
			Resources: res(),
		},
	})
	apply(model.ActorMember("metrics"), now.Add(-1*time.Minute), &model.MessagePosted{
		ID:         "m1",
		From:       model.ActorMember("metrics"),
		To:         model.AddrLeads,
		Recipients: []string{model.ActorMember("main")},
		Kind:       model.MsgNote,
		Body:       "ready for review",
	})

	run, err := model.Fold(evs)
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	v := &api.RunView{
		Run: run,
		MemberSeen: map[string]time.Time{
			"main":    now.Add(-1 * time.Minute),
			"metrics": now.Add(-20 * time.Minute), // stale > 15m
		},
		Version: uint64(len(evs)),
	}
	page := Project(v, now)
	if page.Run.Primary != "main" || len(page.Run.Members) != 2 {
		t.Fatalf("Head primary/members = %q / %+v", page.Run.Primary, page.Run.Members)
	}
	if !page.Run.Members[0].Primary || page.Run.Members[0].Stale {
		t.Errorf("main member unexpected: %+v", page.Run.Members[0])
	}
	if page.Run.Members[1].Status != "planning" || !page.Run.Members[1].Stale || !slices.Equal(page.Run.Members[1].Scope, []string{"internal/api"}) {
		t.Errorf("metrics member unexpected: %+v", page.Run.Members[1])
	}
	if len(page.Agents) != 1 || page.Agents[0].Track != "met" || page.Agents[0].ProposedBy != "lead:metrics" {
		t.Fatalf("agent projection unexpected: %+v", page.Agents)
	}
	if len(page.Attention) != 1 || page.Attention[0].Kind != AttnGate || !strings.Contains(page.Attention[0].Text, "lead:metrics") {
		t.Fatalf("attention unexpected: %+v", page.Attention)
	}
	if len(page.Messages) != 1 || page.Messages[0].To != model.AddrLeads || !slices.Equal(page.Messages[0].Recipients, []string{"lead:main"}) {
		t.Fatalf("messages unexpected: %+v", page.Messages)
	}

	// Changing member status preserves proposal attribution.
	apply(model.ActorMember("metrics"), now.Add(-30*time.Second), &model.MemberJoined{
		ID:       "metrics",
		ClientID: "cli-2",
		Status:   model.MemberActive,
		Focus:    "api metrics",
		Scope:    []string{"internal/api"},
	})
	run2, err := model.Fold(evs)
	if err != nil {
		t.Fatalf("Fold after status update: %v", err)
	}
	page2 := Project(&api.RunView{Run: run2, Version: uint64(len(evs))}, now)
	if page2.Agents[0].ProposedBy != "lead:metrics" || !strings.Contains(page2.Attention[0].Text, "proposed by lead:metrics") {
		t.Fatalf("proposal provenance lost after status update: agent=%+v attn=%+v", page2.Agents[0], page2.Attention)
	}

	spec := run2.Tasks["met-impl"].Spec
	spec.Prompt = dg("2")
	apply(model.ActorMember("main"), now, &model.TaskUpdated{Task: spec.ID, Spec: spec})
	run3, err := model.Fold(evs)
	if err != nil {
		t.Fatal(err)
	}
	edited := Project(&api.RunView{Run: run3, Version: uint64(len(evs))}, now)
	gate := edited.Agents[0]
	if gate.LastAuthor != "lead:main" || gate.ProposedBy != "lead:metrics" || gate.GatePrompt != string(spec.Prompt) ||
		gate.SpecRev != uint64(len(evs)) || !strings.Contains(edited.Attention[0].Text, "edited by lead:main") {
		t.Fatalf("wrong gate after edit: agent=%+v attn=%+v", gate, edited.Attention)
	}
}
