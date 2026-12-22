package supervisor

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/runtime"
)

// command builds the sandboxed command sb describes: in the sandbox, or for
// an unconfined job as a plain child in the workspace with the supervisor's
// environment plus the sandbox's.
func (r *run) command(ctx context.Context, sb runtime.Sandbox) (*exec.Cmd, error) {
	var cmd *exec.Cmd
	if r.job.Unconfined {
		if len(sb.Argv) == 0 {
			return nil, errors.New("empty command")
		}
		cmd = exec.CommandContext(ctx, sb.Argv[0], sb.Argv[1:]...)
		cmd.Dir = sb.Workspace
		cmd.Env = os.Environ()
		for k, v := range sb.Env {
			cmd.Env = append(cmd.Env, k+"="+v) // later entries win
		}
	} else {
		var err error
		if cmd, err = sb.Command(ctx); err != nil {
			return nil, err
		}
	}
	// Told to stop, the worker gets SIGTERM first so it can flush what it
	// has (under systemd it already got one), and SIGKILL after killGrace.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = r.lim.killGrace
	return cmd, nil
}

// runCommand starts cmd, hands its stdout to readOut and its stderr to
// readErr (nil: stderr goes to readOut through the same pipe, in order),
// and returns once the command has ended and its output is read.
// terminated means ctx ended before the command did.
func (r *run) runCommand(ctx context.Context, cmd *exec.Cmd, readOut, readErr func(io.Reader)) (exit int, terminated bool, err error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return 0, false, err
	}
	defer outR.Close()
	cmd.Stdout, cmd.Stderr = outW, outW
	var errR, errW *os.File
	if readErr != nil {
		if errR, errW, err = os.Pipe(); err != nil {
			outW.Close()
			return 0, false, err
		}
		defer errR.Close()
		cmd.Stderr = errW
	}
	if r.job.Unconfined {
		err = cmd.Start()
	} else {
		err = runtime.StartOOMTarget(cmd)
	}
	// The child has its own copies; ours would keep the pipes from ever
	// reaching end of file.
	outW.Close()
	if errW != nil {
		errW.Close()
	}
	if err != nil {
		return 0, false, err
	}

	setpgid := cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid
	pid := cmd.Process.Pid

	var readers sync.WaitGroup
	readers.Go(func() { readOut(outR) })
	if readErr != nil {
		readers.Go(func() { readErr(errR) })
	}
	read := make(chan struct{})
	go func() { readers.Wait(); close(read) }()
	exited := make(chan struct{})
	if r.job.Kind == model.KindAgent {
		go r.watchInterrupts(pid, exited)
	}
	go func() {
		defer close(exited)
		if setpgid {
			// Escalate to SIGKILL on the full process group (-pid) if pasta
			// ignores SIGTERM past killGrace; os/exec's WaitDelay only kills +pid.
			waitDone := make(chan struct{})
			killDone := make(chan struct{})
			stopWatch := context.AfterFunc(ctx, func() {
				defer close(killDone)
				t := time.NewTimer(r.lim.killGrace)
				defer t.Stop()
				select {
				case <-waitDone:
				case <-t.C:
					_ = runtime.KillProcessGroup(pid, syscall.SIGKILL)
				}
			})
			defer func() {
				close(waitDone)
				if !stopWatch() {
					<-killDone
				}
			}()
		}
		_ = cmd.Wait()
		terminated = ctx.Err() != nil
		if setpgid && terminated {
			// Under Ubuntu AppArmor, pasta exiting on SIGTERM may not deliver
			// pdeath_signal to outer bwrap; tear down the process group now so
			// bwrap does not leak or hold stdout/stderr pipes open.
			_ = runtime.KillProcessGroup(pid, syscall.SIGKILL)
		}
	}()

	select {
	case <-read:
		<-exited
	case <-exited:
		select {
		case <-read:
		case <-time.After(r.lim.ioGrace):
			// Something the command started still holds its output open.
			// Closing our ends makes the blocked reads return.
			outR.Close()
			if errR != nil {
				errR.Close()
			}
			<-read
		}
	}
	return exitCode(cmd.ProcessState), terminated, nil
}

// exitCode reports death by a signal as 128+signal, the way a shell and
// bwrap do, so confined and unconfined runs read the same.
func exitCode(st *os.ProcessState) int {
	if st == nil {
		return -1
	}
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return st.ExitCode()
}
