package server

import (
	"errors"
	"fmt"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// apiError maps an error to the *api.Error a handler sends. Model sentinels
// carry their meaning; anything else is the server's fault.
func apiError(err error) error {
	if err == nil {
		return nil
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae
	}
	code := api.CodeInternal
	switch {
	case errors.Is(err, model.ErrInvalid):
		code = api.CodeInvalid
	case errors.Is(err, model.ErrUnknown):
		code = api.CodeNotFound
	case errors.Is(err, model.ErrBudget):
		code = api.CodeBudget
	case errors.Is(err, model.ErrClosed):
		code = api.CodeClosed
	case errors.Is(err, model.ErrDuplicate), errors.Is(err, model.ErrIllegal):
		code = api.CodeConflict
	}
	msg := err.Error()
	if code != api.CodeInternal {
		// The caller is told what was wrong, not which event the server
		// was about to write.
		msg = model.Reason(err)
	}
	return &api.Error{Code: code, Message: msg}
}

func notFound(format string, args ...any) error {
	return &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf(format, args...)}
}

func conflict(format string, args ...any) error {
	return &api.Error{Code: api.CodeConflict, Message: fmt.Sprintf(format, args...)}
}

func invalid(format string, args ...any) error {
	return &api.Error{Code: api.CodeInvalid, Message: fmt.Sprintf(format, args...)}
}
