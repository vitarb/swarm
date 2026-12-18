package runtime

import (
	"fmt"

	"github.com/vitarb/swarm/internal/model"
)

// Exit is what is known once a unit has ended.
type Exit struct {
	ServiceResult string // SERVICE_RESULT as ExecStopPost saw it: success, exit-code, signal, timeout, oom-kill, …
	ExitCode      string // EXIT_CODE: exited, killed, dumped
	ExitStatus    string // EXIT_STATUS: a number, or a signal name such as TERM
	StopRequested bool   // swarm asked for the stop
	OOMKilled     bool   // memory.events counted an OOM kill
	Result        *Verdict

	// The task's limits, when the caller knows them: the messages name them.
	TimeoutSeconds int
	MemoryMiB      int
}

// Verdict is the supervisor's own result (result.json); nil when it wrote none.
type Verdict struct {
	Outcome model.Outcome
	Error   *model.Failure
}

// Classify combines systemd's verdict with the supervisor's. A stop swarm
// asked for explains everything that follows it, including systemd's
// "timeout" when the worker ignored SIGTERM and had to be killed. Otherwise
// systemd's timeout and OOM kill win, because they explain why the
// supervisor saw its worker die; then the supervisor's own result. A unit
// that ended without one never got to say what happened, so it is an
// infrastructure failure and may be retried.
func Classify(e Exit) (model.Outcome, *model.Failure) {
	switch {
	case e.StopRequested:
		return model.OutcomeStopped, &model.Failure{Code: model.FailStopped, Message: "stop requested"}
	case e.ServiceResult == "timeout":
		return model.OutcomeTimedOut, &model.Failure{Code: model.FailTimeout, Message: timeoutMessage(e.TimeoutSeconds)}
	case e.ServiceResult == "oom-kill" || e.OOMKilled:
		return model.OutcomeOOM, &model.Failure{Code: model.FailOOM, Message: oomMessage(e.MemoryMiB)}
	case e.Result != nil:
		return e.Result.Outcome, e.Result.Error
	}
	msg := "the unit ended without a result"
	if e.ServiceResult != "" {
		msg += fmt.Sprintf(" (systemd: %s", e.ServiceResult)
		if e.ExitCode != "" {
			msg += fmt.Sprintf(", %s %s", e.ExitCode, e.ExitStatus)
		}
		msg += ")"
	}
	return model.OutcomeFailed, &model.Failure{Code: model.FailInfra, Message: msg, Infra: true}
}

func timeoutMessage(seconds int) string {
	limit := "its time limit"
	if seconds > 0 {
		limit += " of " + humanSeconds(seconds)
	}
	return "hit " + limit + "; if it needs longer, raise the task's timeout (timeout_seconds)"
}

func oomMessage(mib int) string {
	msg := "ran out of memory"
	if mib > 0 {
		msg += fmt.Sprintf(" (limit %d MiB)", mib)
	}
	return msg + "; if it needs more, raise the task's memory (memory_mib)"
}

// humanSeconds writes a limit the way a person would set it: 2h, 30 min, 90 s.
func humanSeconds(s int) string {
	switch {
	case s%3600 == 0:
		return fmt.Sprintf("%dh", s/3600)
	case s%60 == 0:
		return fmt.Sprintf("%d min", s/60)
	}
	return fmt.Sprintf("%d s", s)
}
