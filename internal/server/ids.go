package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// CheckTaskID names the run-owned task that runs required check name on the
// result of task. When the plain form is too long for a task id it is cut and
// ends in a hash of the plain form, so it stays valid and deterministic.
func CheckTaskID(name string, task model.TaskID) model.TaskID {
	id := "check." + name + "." + string(task)
	if len(id) <= maxName {
		return model.TaskID(id)
	}
	sum := sha256.Sum256([]byte(id))
	suffix := "-" + hex.EncodeToString(sum[:])[:10]
	return model.TaskID(id[:maxName-len(suffix)] + suffix)
}

// attemptID is the id of the run's n-th attempt, counting across all tasks
// from 1, so a unit name derived from it is unique on any node and shows the
// run.
func attemptID(run model.RunID, n int) model.AttemptID {
	return model.AttemptID(fmt.Sprintf("%s-%d", run, n))
}

// skippedAttempt identifies spools whose run could not be replayed. The
// events themselves may be unreadable, so all we have is the run id.
func (e *Engine) skippedAttempt(id model.AttemptID) bool {
	i := strings.LastIndexByte(string(id), '-')
	if i < 0 || !e.skipped[model.RunID(id[:i])] {
		return false
	}
	n, err := strconv.Atoi(string(id[i+1:]))
	return err == nil && n > 0
}

// attemptCount is the number of attempts the run holds.
func attemptCount(run *model.Run) int {
	n := 0
	for _, t := range run.Tasks {
		n += len(t.Attempts)
	}
	return n
}

// messageID derives a message id from the seq of the event that posts it,
// which is unique within the run.
func messageID(seq uint64) string { return fmt.Sprintf("m%d", seq) }

const idAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// newRunID returns r-<yymmdd>-<hhmmss>-<4 random>.
func newRunID(now time.Time) model.RunID {
	var tail [4]byte
	for i := range tail {
		tail[i] = idAlphabet[rand.IntN(len(idAlphabet))]
	}
	return model.RunID("r-" + now.UTC().Format("060102-150405") + "-" + string(tail[:]))
}
