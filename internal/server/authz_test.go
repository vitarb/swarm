package server

import (
	"slices"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestAuthorize(t *testing.T) {
	// m declared c1 and c2; c1 declared g. o is another root task.
	b := newRB(t, testSpec())
	b.child("m", "", 2).child("c1", "m", 1).child("g", "c1", 0).child("c2", "m", 0).agent("o")
	run := b.run
	tests := []struct {
		caller model.TaskID
		act    Action
		target model.TaskID
		ok     bool
	}{
		// The Lead may do anything.
		{"", ActCreateRun, "", true},
		{"", ActApplied, "", true},
		{"", ActNode, "", true},
		{"", ActUpload, "", true},
		{"", ActCancel, "o", true},
		{"", ActRetry, "m", true},
		// A task reads, declares and posts.
		{"m", ActRead, "", true},
		{"m", ActDeclare, "", true},
		{"m", ActPost, "", true},
		// It cancels and retries its own descendants only.
		{"m", ActCancel, "c1", true},
		{"m", ActCancel, "g", true},
		{"m", ActRetry, "c2", true},
		{"m", ActCancel, "m", false},
		{"m", ActCancel, "o", false},
		{"c1", ActCancel, "c2", false},
		{"g", ActRetry, "c1", false},
		{"m", ActCancel, "nope", false},
		// Never delegated.
		{"m", ActCreateRun, "", false},
		{"m", ActJoin, "", false},
		{"m", ActCloseRun, "", false},
		{"m", ActApplied, "", false},
		{"m", ActNode, "", false},
		{"m", ActUpload, "", false},
	}
	for _, tt := range tests {
		err := Authorize(run, tt.caller, tt.act, tt.target)
		if (err == nil) != tt.ok {
			t.Errorf("Authorize(%q, %s, %q) = %v, want allowed %v", tt.caller, tt.act, tt.target, err, tt.ok)
		}
		if err != nil && errCode(err) != api.CodeForbidden {
			t.Errorf("Authorize(%q, %s, %q): code %s, want forbidden", tt.caller, tt.act, tt.target, errCode(err))
		}
	}
	if err := Authorize(nil, "m", ActCancel, "c1"); err == nil {
		t.Error("cancel without a run must be refused")
	}
}

func TestRecipients(t *testing.T) {
	b := newRB(t, withCheck(testSpec(), "test", true))
	b.child("m", "", 2).child("c1", "m", 0).child("c2", "m", 0).agent("o").done("o")
	b.declare(model.ResolveTask(&b.run.Spec, model.TaskSpec{ID: "check.test.o", Kind: model.KindCheck,
		Check: "test", From: []model.TaskID{"o"}}))
	tests := []struct {
		from, to string
		want     []string
		code     string
	}{
		{"lead", "children", []string{"m", "o"}, ""},
		{"lead", "c1", []string{"c1"}, ""},
		{"lead", "lead", nil, api.CodeInvalid},
		{"lead", "parent", nil, api.CodeInvalid},
		{"lead", "ghost", nil, api.CodeNotFound},
		{"c1", "lead", []string{"lead"}, ""},
		{"c1", "parent", []string{"m"}, ""},
		{"m", "parent", []string{"lead"}, ""},
		{"m", "children", []string{"c1", "c2"}, ""},
		{"c1", "children", nil, api.CodeConflict},
		{"c1", "o", []string{"o"}, ""},
		{"c1", "c1", nil, api.CodeInvalid},
		{"c1", "peers", []string{"c2"}, ""},
		{"lead", "peers", nil, api.CodeInvalid},
	}
	for _, tt := range tests {
		got, err := recipients(b.run, tt.from, tt.to, model.MsgNote)
		if errCode(err) != tt.code || !slices.Equal(got, tt.want) {
			t.Errorf("recipients(%s -> %s) = %v, %v; want %v, %q", tt.from, tt.to, got, err, tt.want, tt.code)
		}
	}
	// Blocking questions are rejected on broadcast addresses and from leads.
	for _, tc := range [][2]string{{"c1", "peers"}, {"m", "children"}, {"c1", "leads"}, {"lead", "c1"}} {
		if _, err := recipients(b.run, tc[0], tc[1], model.MsgQuestion); errCode(err) != api.CodeInvalid {
			t.Errorf("recipients(%s -> %s, question) err = %v, want invalid", tc[0], tc[1], err)
		}
	}
}
