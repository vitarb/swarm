package supervisor

import (
	"context"
	"fmt"
	"io"

	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

// setup runs the job's setup command (deps = "setup") before its worker:
// `/bin/sh -c` in the same sandbox, workspace, unit and limits, its output in
// the output log. It is always online, with the online environment: an
// offline check is offline for its own command only, and its setup (`npm
// ci`, say) still installs. ready reports whether the worker may start; when
// it may not, exit and terminated are the setup command's.
func (r *run) setup(ctx context.Context) (ready bool, exit int, terminated bool, err error) {
	if r.job.Setup == "" {
		return true, 0, false, nil
	}
	r.prog.update(true, func(p *spool.Progress) {
		p.Phase, p.LastAction = "setup", bound(r.sc.Scrub(r.job.Setup), r.lim.actionChars)
	})
	output, err := r.outputLog()
	if err != nil {
		return false, 0, false, err
	}
	sb := r.job.Sandbox
	sb.Argv, sb.Offline, sb.ReadOnlyWorkspace = []string{"/bin/sh", "-c", r.job.Setup}, false, false
	cmd, err := r.command(ctx, sb)
	if err != nil {
		return false, 0, false, err
	}
	exit, terminated, err = r.runCommand(ctx, cmd, func(rd io.Reader) {
		r.setupTail = r.readOutput(rd, output, r.lim.tailLines)
	}, nil)
	if err != nil {
		return false, 0, false, fmt.Errorf("starting the setup command: %w", err)
	}
	return exit == 0 && !terminated, exit, terminated, nil
}

// recordSetup fills in the result of a job whose setup command did not
// succeed: the worker never ran. Terminated, systemd's verdict and the stop
// marker say what happened, as for the worker.
func (r *run) recordSetup(exit int, terminated bool) {
	r.recordCgroup()
	if terminated {
		return
	}
	msg := fmt.Sprintf("setup command failed (exit %d)", exit)
	if tail := tailText(r.setupTail); tail != "" {
		msg += ":\n" + tail
	}
	r.fail(model.FailSetup, msg)
}
