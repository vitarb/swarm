package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
)

// Finish records systemd's verdict: `swarm _finish <dir>`, run as ExecStopPost.
//
// It runs after every process of the unit is gone, also when the supervisor
// was killed or never started, so it depends on nothing the supervisor
// wrote, and it is quick: systemd waits for it before the unit is gone.
// It always exits 0; a failing ExecStopPost would only muddy the unit's
// own result.
func Finish(dir spool.Dir, getenv func(string) string) int {
	f := spool.Final{
		ServiceResult: getenv("SERVICE_RESULT"),
		ExitCode:      getenv("EXIT_CODE"),
		ExitStatus:    getenv("EXIT_STATUS"),
	}
	if cg := finishCgroup(dir); cg != "" {
		s := runtime.ReadSample(cg)
		f.CPUSeconds = float64(s.CPUUsec) / 1e6
		f.PeakMemoryMiB = int(s.PeakBytes >> 20)
		f.OOM = runtime.OOMKilled(cg)
	}
	if err := os.MkdirAll(dir.Spool(), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "swarm _finish:", err)
		return 0
	}
	if err := spool.WriteJSON(dir.Final(), f); err != nil {
		fmt.Fprintln(os.Stderr, "swarm _finish:", err)
	}
	return 0
}

// finishCgroup is the unit's cgroup, or "" when there is none worth reading:
// an unconfined job runs in its parent's cgroup, whose figures and OOM
// count are not the attempt's. Without a readable job, only a cgroup that
// is evidently an attempt's unit is trusted.
func finishCgroup(dir spool.Dir) string {
	var job spool.Job
	jobErr := spool.ReadJSON(dir.Job(), &job)
	if jobErr == nil && job.Unconfined {
		return ""
	}
	cg, err := runtime.SelfCgroupDir()
	if err != nil {
		return ""
	}
	if base := filepath.Base(cg); jobErr != nil && !(strings.HasPrefix(base, "swarm-") && strings.HasSuffix(base, ".service")) {
		return ""
	}
	return cg
}
