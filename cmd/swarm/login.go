package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/runtime"
)

// stdioIsTerminal reports whether stdin and stdout are a terminal; tests
// replace it.
var stdioIsTerminal = func() bool { return isTerminal(os.Stdin) && isTerminal(os.Stdout) }

func isTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// agyLogin is harness.AgyLogin; tests replace it.
var agyLogin = harness.AgyLogin

func runLogin(c *cli, args []string) int {
	fs := c.flags("login")
	force := fs.Bool("force", false, "sign in again, replacing the stored login")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	if pos[0] != "agy" {
		msg := "claude, codex and pi use the login you already have on this machine; only agy needs `swarm login agy`."
		if !slices.Contains(harness.Names, pos[0]) {
			fmt.Fprintf(c.stderr, "swarm login: unknown harness %q; %s\n", pos[0], msg)
			return exitUsage
		}
		fmt.Fprintf(c.stdout, "%s needs no swarm login: %s\n", pos[0], msg)
		return exitOK
	}
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = agyLogin(ctx, harness.AgyLoginOptions{
		Getenv:    c.env,
		Binary:    cfg.Node.Harness.Agy.Binary,
		Model:     cfg.Defaults.Agy.Model,
		Terminal:  stdioIsTerminal(),
		Force:     *force,
		Out:       c.stdout,
		Sandboxed: runAgySandboxed,
	})
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	return exitOK
}

// agySandbox is the sandbox for one sign-in command: only a home, the
// host's network, and no resource caps (an interactive sign-in needs none).
func agySandbox(run harness.AgySandboxRun) runtime.Sandbox {
	s := runtime.Sandbox{Home: run.Home, Env: run.Env, HostNet: true, Argv: run.Argv}
	for _, b := range run.Binds {
		s.Binds = append(s.Binds, runtime.Bind{Source: b.Source, Target: b.Target, Writable: b.Writable})
	}
	return s
}

func runAgySandboxed(ctx context.Context, run harness.AgySandboxRun) ([]byte, error) {
	cmd, err := agySandbox(run).Command(ctx)
	if err != nil {
		return nil, err
	}
	if run.Interactive {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return nil, cmd.Run()
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second // do not hang on a pipe held open after a kill
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%w: %s", err, lastLine(msg))
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

// lastLine is the last line of s, which for a failed CLI is usually the
// reason.
func lastLine(s string) string {
	return s[strings.LastIndexByte(s, '\n')+1:]
}
