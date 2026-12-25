package client

import (
	"context"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// WorkerSelectionError lets MCP return the actual candidates without
// requiring the lead to parse a CLI diagnostic.
type WorkerSelectionError struct {
	Worker *api.WorkerChoice `json:"worker"`
}

func (e *WorkerSelectionError) Error() string {
	return e.Worker.Problem
}

// Preflight happens before snapshotting or joining. The server still owns
// the final selection and freezes it atomically with the first declaration.
func (s *Session) workerForTasks(ctx context.Context, target runTarget, tasks []BatchTaskSpec, wait bool) (*api.WorkerChoice, error) {
	if s.attempt != nil {
		return nil, nil
	}
	spec := target.spec
	if target.view != nil {
		spec = target.view.Run.Spec
	}
	if spec.Defaults.Harness != model.AutoHarness && wait {
		return nil, nil
	}
	req := api.WorkerRequest{Spec: spec, LeadHarness: s.LeadHarness()}
	for _, t := range tasks {
		raw := model.TaskSpec{Role: t.Role, Harness: t.Harness, Model: t.Model, Placement: model.Placement{Node: model.NodeID(t.Node), Labels: t.Labels}, Resources: model.Resources{CPU: t.CPU, MemoryMiB: t.MemoryMiB}}
		if t.Role != "" {
			if _, ok := spec.Roles[t.Role]; !ok {
				return nil, unknownf("unknown role %q", t.Role)
			}
		}
		if spec.NeedsWorker(raw) {
			req.Tasks = append(req.Tasks, raw)
		}
	}
	if len(req.Tasks) == 0 {
		return nil, nil
	}
	if target.view != nil {
		req.Run = target.view.Run.ID
		req.Spec = model.RunSpec{}
	}
	deadline := time.Now().Add(startWait)
	for {
		choice, err := s.api.ResolveWorker(ctx, req)
		if err != nil {
			return nil, s.serverErr(err)
		}
		if choice.Harness != "" {
			return choice, nil
		}
		if !wait || !choice.Waiting || !time.Now().Before(deadline) {
			return nil, &WorkerSelectionError{Worker: choice}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
