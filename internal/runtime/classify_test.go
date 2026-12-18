package runtime

import (
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// TestLimitMessages: a unit stopped at its time or memory limit says so in
// plain words, names the limit when it is known and says what to raise.
func TestLimitMessages(t *testing.T) {
	for _, c := range []struct {
		name string
		in   Exit
		code string
		want string
	}{
		{"timeout with limit", Exit{ServiceResult: "timeout", TimeoutSeconds: 1800}, model.FailTimeout,
			"hit its time limit of 30 min; if it needs longer, raise the task's timeout (timeout_seconds)"},
		{"timeout in hours", Exit{ServiceResult: "timeout", TimeoutSeconds: 7200}, model.FailTimeout,
			"hit its time limit of 2h; if it needs longer, raise the task's timeout (timeout_seconds)"},
		{"timeout, limit unknown", Exit{ServiceResult: "timeout"}, model.FailTimeout,
			"hit its time limit; if it needs longer, raise the task's timeout (timeout_seconds)"},
		{"oom with limit", Exit{ServiceResult: "oom-kill", MemoryMiB: 2048}, model.FailOOM,
			"ran out of memory (limit 2048 MiB); if it needs more, raise the task's memory (memory_mib)"},
		{"oom, limit unknown", Exit{OOMKilled: true}, model.FailOOM,
			"ran out of memory; if it needs more, raise the task's memory (memory_mib)"},
	} {
		_, f := Classify(c.in)
		if f == nil || f.Code != c.code || f.Message != c.want {
			t.Errorf("%s: %+v, want code %s and %q", c.name, f, c.code, c.want)
		}
	}
}
