package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Fake runs units as plain child processes, each in its own process group,
// with no caps and no sandbox. It keeps systemd's ordering: when the main
// process ends (or is stopped, or runs past RuntimeMaxSec) the rest of its
// group is terminated, then StopPost runs exactly once with SERVICE_RESULT,
// EXIT_CODE and EXIT_STATUS set as systemd sets them, and only then does
// the unit leave Active.
//
// A process that leaves the group (setsid, setpgid) escapes the fake; a
// cgroup would have caught it.
type Fake struct {
	// StopTimeout is the grace between SIGTERM and SIGKILL (TimeoutStopSec).
	StopTimeout time.Duration
	// Output receives the stdout and stderr of Argv and StopPost; nil
	// discards them. An *os.File so that Wait never blocks on a pipe held
	// open by a leftover grandchild.
	Output *os.File

	mu    sync.Mutex
	units map[string]*fakeUnit
}

type fakeUnit struct {
	cmd      *exec.Cmd
	gone     chan struct{} // closed once the main process and its group are dead
	done     chan struct{} // closed after StopPost
	stopping bool          // a stop was requested
	timedOut bool          // RuntimeMaxSec passed
	killed   bool          // the stop grace ran out
}

// NewFake returns a fake with systemd's default 10 s stop grace.
func NewFake() *Fake {
	return &Fake{StopTimeout: 10 * time.Second, units: map[string]*fakeUnit{}}
}

func (f *Fake) Launch(_ context.Context, u Unit) error {
	if err := checkUnit(u); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.units[u.Name]; ok {
		return fmt.Errorf("unit %s already exists", u.Name)
	}
	cmd := f.command(u.Argv, u.Env)
	// Like systemd-run with Type=exec: a command that cannot be exec'd fails
	// the launch and no unit (and no StopPost) exists.
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch %s: %w", u.Name, err)
	}
	fu := &fakeUnit{cmd: cmd, gone: make(chan struct{}), done: make(chan struct{})}
	f.units[u.Name] = fu
	var timer *time.Timer
	if t := u.Resources.TimeoutSeconds; t > 0 {
		timer = time.AfterFunc(time.Duration(t)*time.Second, func() { f.terminate(fu, true) })
	}
	go f.supervise(u, fu, timer)
	return nil
}

func (f *Fake) command(argv, env []string) *exec.Cmd {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if f.Output != nil {
		cmd.Stdout, cmd.Stderr = f.Output, f.Output
	}
	return cmd
}

func (f *Fake) supervise(u Unit, fu *fakeUnit, timer *time.Timer) {
	_ = fu.cmd.Wait() // the status is read from ProcessState
	if timer != nil {
		timer.Stop()
	}
	// KillMode=control-group: whatever the main process left behind goes too.
	pgid := fu.cmd.Process.Pid
	if groupAlive(pgid) {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		f.awaitGroup(fu, pgid)
	}
	close(fu.gone)
	f.mu.Lock()
	result, code, status := serviceResult(fu.cmd.ProcessState)
	if fu.timedOut || fu.killed {
		result = "timeout" // systemd reports a stop that needed SIGKILL as a timeout too
	}
	f.mu.Unlock()
	if len(u.StopPost) > 0 {
		post := f.command(u.StopPost, append(slices.Clone(u.Env),
			"SERVICE_RESULT="+result, "EXIT_CODE="+code, "EXIT_STATUS="+status))
		_ = post.Run()
	}
	f.mu.Lock()
	delete(f.units, u.Name)
	f.mu.Unlock()
	close(fu.done)
}

// awaitGroup waits for the group to empty, sending SIGKILL after the grace.
func (f *Fake) awaitGroup(fu *fakeUnit, pgid int) {
	deadline := time.Now().Add(f.StopTimeout)
	for groupAlive(pgid) {
		if time.Now().After(deadline) {
			f.mu.Lock()
			fu.killed = true
			f.mu.Unlock()
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			deadline = time.Now().Add(time.Hour)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// terminate starts a stop: SIGTERM to the group now, SIGKILL after the grace.
func (f *Fake) terminate(fu *fakeUnit, timeout bool) {
	f.mu.Lock()
	already := fu.stopping
	fu.stopping = true
	if timeout && !already {
		fu.timedOut = true // RuntimeMaxSec only counts while the unit is active
	}
	f.mu.Unlock()
	if already {
		return
	}
	pgid := fu.cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	go func() {
		select {
		case <-fu.gone:
		case <-time.After(f.StopTimeout):
			f.mu.Lock()
			fu.killed = true
			f.mu.Unlock()
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	}()
}

func (f *Fake) Stop(ctx context.Context, name string) error {
	f.mu.Lock()
	fu, ok := f.units[name]
	f.mu.Unlock()
	if !ok {
		return nil
	}
	f.terminate(fu, false)
	select {
	case <-fu.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *Fake) Active(_ context.Context, prefix string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for name := range f.units {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// Wait returns once the unit has finished, StopPost included. An unknown
// unit has finished.
func (f *Fake) Wait(ctx context.Context, name string) error {
	f.mu.Lock()
	fu, ok := f.units[name]
	f.mu.Unlock()
	if !ok {
		return nil
	}
	select {
	case <-fu.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func groupAlive(pgid int) bool {
	return !errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH)
}

// serviceResult maps a wait status to systemd's SERVICE_RESULT, EXIT_CODE
// and EXIT_STATUS. For Type=exec, death by SIGHUP, SIGINT, SIGTERM or
// SIGPIPE counts as a clean exit, which is why a stopped unit reports
// "success".
func serviceResult(ps *os.ProcessState) (result, code, status string) {
	if ps == nil {
		return "resources", "exited", "1" // could not even wait; systemd's nearest word
	}
	ws, ok := ps.Sys().(syscall.WaitStatus)
	if !ok {
		return "exit-code", "exited", strconv.Itoa(ps.ExitCode())
	}
	switch {
	case ws.Exited() && ws.ExitStatus() == 0:
		return "success", "exited", "0"
	case ws.Exited():
		return "exit-code", "exited", strconv.Itoa(ws.ExitStatus())
	case ws.Signaled():
		sig := ws.Signal()
		name := signalName(sig)
		switch {
		case ws.CoreDump():
			return "core-dump", "dumped", name
		case sig == syscall.SIGHUP || sig == syscall.SIGINT || sig == syscall.SIGTERM || sig == syscall.SIGPIPE:
			return "success", "killed", name
		default:
			return "signal", "killed", name
		}
	}
	return "exit-code", "exited", strconv.Itoa(ps.ExitCode())
}

// signalName is systemd's spelling: "TERM", "KILL", without the SIG prefix.
func signalName(s syscall.Signal) string {
	names := map[syscall.Signal]string{
		syscall.SIGHUP: "HUP", syscall.SIGINT: "INT", syscall.SIGQUIT: "QUIT", syscall.SIGILL: "ILL",
		syscall.SIGTRAP: "TRAP", syscall.SIGABRT: "ABRT", syscall.SIGBUS: "BUS", syscall.SIGFPE: "FPE",
		syscall.SIGKILL: "KILL", syscall.SIGUSR1: "USR1", syscall.SIGSEGV: "SEGV", syscall.SIGUSR2: "USR2",
		syscall.SIGPIPE: "PIPE", syscall.SIGALRM: "ALRM", syscall.SIGTERM: "TERM", syscall.SIGXCPU: "XCPU",
		syscall.SIGXFSZ: "XFSZ", syscall.SIGSYS: "SYS",
	}
	if n, ok := names[s]; ok {
		return n
	}
	return strconv.Itoa(int(s))
}
