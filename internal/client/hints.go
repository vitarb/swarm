package client

import (
	"fmt"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// Hints is the surface a session's next-step hints are written for: every
// refusal says what to do next, in the syntax the reader can type.
type Hints int

const (
	HintsCLI Hints = iota // the swarm command line: `swarm inspect a8 diff`
	HintsMCP              // the MCP tools: `inspect_agent(a8, "diff")`
)

func (h Hints) inspect(id, view string) string {
	if h == HintsMCP {
		return fmt.Sprintf("`inspect_agent(%s, %q)`", id, view)
	}
	return fmt.Sprintf("`swarm inspect %s %s`", id, view)
}

func (h Hints) spawnFrom(id string) string {
	if h == HintsMCP {
		return fmt.Sprintf("`spawn_agent(from: [%s], task: …)`", id)
	}
	return fmt.Sprintf("`swarm spawn --from %s \"…\"`", id)
}

func (h Hints) spawn() string {
	if h == HintsMCP {
		return "`spawn_agent(task: …)`"
	}
	return "`swarm spawn \"…\"`"
}

func (h Hints) apply(id, sha string) string {
	if h == HintsMCP {
		return fmt.Sprintf("`apply_patch(%s, %q)`", id, sha)
	}
	return fmt.Sprintf("`swarm apply %s %s`", id, sha)
}

func (h Hints) accept(id string) string {
	if h == HintsMCP {
		return fmt.Sprintf("`accept_agent(id: %q)`", id)
	}
	return fmt.Sprintf("`swarm accept %s`", id)
}

func (h Hints) cancel(id string) string {
	if h == HintsMCP {
		return fmt.Sprintf("`cancel_agent(%s)`", id)
	}
	return "`swarm cancel " + id + "`"
}

func (h Hints) wait(id string) string {
	if h == HintsMCP {
		return fmt.Sprintf("`wait_agents(ids: [%s])`", id)
	}
	return "`swarm wait " + id + "`"
}

func (h Hints) retryOverride(id string) string {
	if h == HintsMCP {
		return fmt.Sprintf("`retry_agent(id: %q, model: …)`", id)
	}
	return fmt.Sprintf("`swarm retry %s --model …`", id)
}

func (h Hints) release(id string, rev uint64) string {
	if h == HintsMCP {
		return fmt.Sprintf("Inspect `inspect_agent(id: %q, view: \"prompt\")` then release with `update_agent(id: %q, hold: false, expected_rev: %d)`", id, id, rev)
	}
	return fmt.Sprintf("Inspect `swarm inspect %s prompt` then release with `swarm update %s --release --expected-rev %d`", id, id, rev)
}

func (h Hints) join(run string) string {
	if h == HintsMCP {
		if run == "" {
			return "`join_run`"
		}
		return fmt.Sprintf("`join_run(run: %q)`", run)
	}
	if run == "" {
		return "`swarm join`"
	}
	return fmt.Sprintf("`swarm join %s`", run)
}

func (h Hints) leave() string {
	if h == HintsMCP {
		return "`join_run(leave: true)`"
	}
	return "`swarm leave`"
}

// recovery lists independent options for a failed input. A proposed from edge
// is not yet in the run, so its commit requirement must be checked here too.
func (h Hints) recovery(run *model.Run, t *model.Task, needCommit bool) []string {
	var options []string
	if ok, _ := run.CanRetry(t); ok {
		var cli, mcp string
		if t.State == model.StateInputConflict {
			cli, mcp = " --from-conflict ref", `, from_conflict: "ref"`
		}
		if h == HintsMCP {
			options = append(options, fmt.Sprintf("`retry_agent(id: %q%s)`", t.Spec.ID, mcp))
		} else {
			options = append(options, fmt.Sprintf("`swarm retry %s%s`", t.Spec.ID, cli))
		}
	}
	if (!needCommit || run.Deciding(t).HasCommit()) && run.CheckAcceptance(t) == nil {
		if h == HintsMCP {
			options = append(options, fmt.Sprintf("`accept_agent(id: %q)`", t.Spec.ID))
		} else {
			options = append(options, fmt.Sprintf("`swarm accept %s`", t.Spec.ID))
		}
	}
	return options
}

// list says where every agent's id is listed.
func (h Hints) list() string {
	if h == HintsMCP {
		return "`swarm_status` lists them"
	}
	return "`swarm status` lists them"
}

// replyTo names the argument that makes a message an answer.
func (h Hints) replyTo() string {
	if h == HintsMCP {
		return "reply_to"
	}
	return "--reply-to"
}

// byHand is how to apply a conflicting patch by hand, keeping conflict
// markers where it does not fit.
func (h Hints) byHand(id string) string {
	if h == HintsMCP {
		return "save the text of " + h.inspect(id, "diff") + " to a file and run `git apply -3` on it"
	}
	return "`swarm inspect " + id + " diff | git apply -3`"
}

// noRepo explains why a call needs the checkout.
func (h Hints) noRepo() error {
	if h == HintsMCP {
		return fmt.Errorf("%w: pass dir pointing to a git checkout, start with `swarm mcp --dir DIR`, or pass workspace: \"none\" for a scratch run", errNoRepo)
	}
	return fmt.Errorf("%w: run from your checkout, pass --dir, or pass --workspace none for a scratch run", errNoRepo)
}

// nothingToWaitFor is a wait's note when it had no agent to wait for.
func (h Hints) nothingToWaitFor() string {
	if h == HintsMCP {
		return "nothing to wait for: every agent this conversation started has been reported; " +
			"`wait_agents(ids: [ID])` waits for a given one, `swarm_status` lists all agents"
	}
	return "nothing to wait for: every agent started here has been reported; " +
		"`swarm status` lists them all, `swarm wait ID` waits for one"
}

// unblock explains every unsatisfied root before suggesting actions. A join
// can be the only Lead alert for a child whose own parent handles its result.
func (h Hints) unblock(run *model.Run, t *model.Task, dep model.DeadDep) string {
	id := string(t.Spec.ID)
	var causes, options []string
	for _, root := range dep.Roots {
		input := run.Tasks[root]
		causes = append(causes, fmt.Sprintf("%s ended %s", root, input.State))
		options = append(options, h.recovery(run, input, false)...)
	}
	cause := "upstream inputs " + strings.Join(causes, ", ")
	if len(causes) == 1 {
		cause = causes[0]
		if !dep.Retryable && dep.NoRetryReason != "" && dep.State != model.StateCancelled {
			cause += " (" + dep.NoRetryReason + ")"
		}
		if dep.Via != "" {
			cause = "upstream input " + cause + " (via " + string(dep.Via) + ")"
		} else {
			cause = "its input " + cause
		}
	}
	if h == HintsMCP {
		options = append(options, fmt.Sprintf("`update_agent(id: %q)` to rewire", id))
	} else {
		options = append(options, "`swarm update "+id+"`")
	}
	return fmt.Sprintf("can never start: %s; %s, or %s", cause, strings.Join(options, ", "), h.cancel(id))
}
