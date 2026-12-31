package authz

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
)

func TestPolicy(t *testing.T) {
	action, err := Bind(Action{Operation: Dispatch}, "secret prompt")
	if err != nil {
		t.Fatal(err)
	}
	if err := (Policy)(nil).Check(t.Context(), Action{}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name     string
		decision Decision
		failure  error
	}{
		{"allow", Allow, nil}, {"deny", Deny, nil}, {"pending", Review, nil}, {"empty", 0, nil},
		{"unknown", 255, nil}, {"unavailable", Allow, errors.New("secret from policy")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := Policy(func(context.Context, Action) (Decision, error) { return tt.decision, tt.failure })
			err := p.Check(t.Context(), action)
			if (err == nil) != (tt.name == "allow") || err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestPolicyLateAllow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, err := Bind(Action{Operation: Dispatch}, "input")
		if err != nil {
			t.Fatal(err)
		}
		p := Policy(func(ctx context.Context, _ Action) (Decision, error) {
			<-ctx.Done()
			return Allow, nil
		})
		if err := p.Check(t.Context(), a); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("late approval: %v", err)
		}
	})
}
