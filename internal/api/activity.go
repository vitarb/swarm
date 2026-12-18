package api

import "github.com/vitarb/swarm/internal/model"

// ActivityClass is the shared presentation classification for an active
// (placed or running) task across RunSummary, currentWaits, client.Project,
// ui.Row.Status, and TUI views. Scheduler resource accounting remains separate.
type ActivityClass string

const (
	ActivityNone         ActivityClass = ""
	ActivityRunning      ActivityClass = "running"
	ActivityStarting     ActivityClass = "starting"
	ActivityQuestion     ActivityClass = "question"     // unanswered question to the Lead
	ActivityWaiting      ActivityClass = "waiting"      // socket wait or unanswered question to a live peer
	ActivityReconnecting ActivityClass = "reconnecting" // node lease expired or awaiting fresh post-reconnect poll
	ActivityLost         ActivityClass = "lost"         // attempt marked lost
)

// OpenQuestionTargets reports whether task id currently has an unanswered
// question to the Lead and, if so or otherwise, the first live peer task it is
// awaiting a reply from.
func OpenQuestionTargets(run *model.Run, id model.TaskID) (toLead bool, peer string) {
	if run == nil || run.Status == model.StatusClosed {
		return false, ""
	}
	t := run.Tasks[id]
	if t == nil || t.State.Terminal() {
		return false, ""
	}
	answered := make(map[string]bool)
	for _, m := range run.Messages {
		if m.Kind == model.MsgAnswer {
			answered[m.ReplyTo] = true
		}
	}
	for i := range run.Messages {
		m := &run.Messages[i]
		if m.Kind != model.MsgQuestion || answered[m.ID] || m.From != string(id) {
			continue
		}
		for _, to := range m.Recipients {
			if model.IsLeadActor(to) {
				toLead = true
				continue
			}
			if who := run.Tasks[model.TaskID(to)]; who != nil && !who.State.Terminal() && peer == "" {
				peer = to
			}
		}
	}
	return toLead, peer
}

// ClassifyActive classifies an active (placed or running) task using one
// shared rule across server summaries, waits, client projection, and dashboards.
func ClassifyActive(run *model.Run, t *model.Task, live map[model.AttemptID]Live) ActivityClass {
	if t == nil || (t.State != model.StateRunning && t.State != model.StatePlaced) {
		return ActivityNone
	}
	a := t.Current()
	if a == nil {
		return ActivityNone
	}
	if a.Lost != nil {
		return ActivityLost
	}
	l := live[a.ID]
	if l.Stale {
		return ActivityReconnecting
	}
	if t.Spec.Kind == model.KindAgent {
		toLead, peer := OpenQuestionTargets(run, t.Spec.ID)
		if toLead {
			return ActivityQuestion
		}
		if peer != "" || l.Waiting {
			return ActivityWaiting
		}
	} else if l.Waiting {
		return ActivityWaiting
	}
	if t.State == model.StatePlaced {
		return ActivityStarting
	}
	return ActivityRunning
}

// NormalizePhase maps harness- and node-reported activity phases onto a small,
// fixed vocabulary for timeline segmentation: preparing, thinking, tool,
// writing, waiting. Returns "" when no phase can be inferred.
func NormalizePhase(stage, phase string, waiting bool) string {
	if waiting || phase == "waiting" {
		return "waiting"
	}
	switch stage {
	case StageAccepted, StageMaterializing:
		return "preparing"
	case StageCapturing:
		return "writing"
	}
	switch phase {
	case "":
		return ""
	case "starting", "setup", "materializing", "preparing":
		return "preparing"
	case "thinking":
		return "thinking"
	case "tool", "editing", "testing":
		return "tool"
	default:
		return "writing"
	}
}
