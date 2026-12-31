// Package authz describes the information a trusted, in-process policy may
// see. It has no transport, configuration or harness-specific vocabulary.
package authz

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

type Operation string

const (
	Dispatch Operation = "dispatch"
	Update   Operation = "update"
	Release  Operation = "release"
	Retry    Operation = "retry"
	Accept   Operation = "accept"
	Apply    Operation = "apply"
)

// Action is passed by value. Never include prompts, commands, paths, artifact
// contents, caller credentials or the worker environment.
type Action struct {
	Operation       Operation
	Run             model.RunID
	Task, Parent    model.TaskID
	Attempt         model.AttemptID
	Node            model.NodeID
	Kind            model.TaskKind
	Harness, Cause  string
	ReadOnly, Force bool
	EditsSpec       bool
	Patch           model.Digest
	Binding         [sha256.Size]byte
}

// Bind commits to the full private inputs as well as the visible action.
// The digest is for local equality checks, never a bearer credential.
func Bind(a Action, private any) (Action, error) {
	a.Binding = [sha256.Size]byte{}
	data, err := json.Marshal([]any{a, private})
	if err != nil {
		return Action{}, errors.New("cannot bind authorization inputs")
	}
	a.Binding = sha256.Sum256(data)
	return a, nil
}

type Decision uint8

const (
	Allow Decision = iota + 1
	Deny
	Review
)

// Policy must respect cancellation. Only an explicit allow on this call
// permits the action. A pending human review cannot authorize execution.
type Policy func(context.Context, Action) (Decision, error)

func (p Policy) Check(ctx context.Context, a Action) error {
	if p == nil {
		return nil
	}
	if a.Binding == [sha256.Size]byte{} {
		return errors.New("unbound authorization request")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	decision, err := p(ctx, a)
	if cause := ctx.Err(); cause != nil {
		return cause
	}
	if err != nil {
		return errors.New("authorization unavailable")
	}
	switch decision {
	case Allow:
		return nil
	case Deny:
		return errors.New("authorization denied")
	case Review:
		return errors.New("authorization requires review")
	default:
		return errors.New("invalid authorization decision")
	}
}
