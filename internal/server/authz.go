package server

import (
	"fmt"
	"slices"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Action is something a caller asks the server to do.
type Action string

const (
	ActRead      Action = "read"          // the run, its events, artifacts, logs, git objects
	ActDeclare   Action = "declare tasks" // parent forced to the caller; budgets apply
	ActUpdate    Action = "update"
	ActAccept    Action = "accept"
	ActCancel    Action = "cancel"
	ActInterrupt Action = "interrupt"
	ActRetry     Action = "retry"
	ActPost      Action = "post a message"
	ActJoin      Action = "manage run membership"
	ActCreateRun Action = "create a run"
	ActCloseRun  Action = "close a run"
	ActApplied   Action = "record an applied integration"
	ActNode      Action = "use a node route"
	ActUpload    Action = "upload git bundles"
)

// Authorize decides whether a caller may act, per the table for calls scoped
// to an attempt. caller is the attempt's task, or empty for the Lead, who may
// do anything. target is the task acted on, for cancel and retry. run may be
// nil for actions outside a run.
func Authorize(run *model.Run, caller model.TaskID, act Action, target model.TaskID) error {
	if caller == "" {
		return nil
	}
	switch act {
	case ActRead, ActDeclare, ActPost:
		return nil
	case ActCancel, ActInterrupt, ActRetry, ActUpdate, ActAccept:
		if run != nil && slices.Contains(run.Descendants(caller), target) {
			return nil
		}
		return forbidden("task %s may %s only its own descendants, and %s is not one", caller, act, target)
	}
	return forbidden("a task may not %s", act)
}

func forbidden(format string, args ...any) error {
	return &api.Error{Code: api.CodeForbidden, Message: fmt.Sprintf(format, args...)}
}
