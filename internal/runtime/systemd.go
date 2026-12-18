package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// Systemd runs units as transient services of the user's systemd manager.
type Systemd struct{}

// NewSystemd returns the real runtime.
func NewSystemd() *Systemd { return &Systemd{} }

// Launch runs systemd-run. Type=exec makes it return only after the main
// process has been exec'd, so a missing binary is an error here rather than
// a unit that fails later.
func (*Systemd) Launch(ctx context.Context, u Unit) error {
	if err := checkUnit(u); err != nil {
		return err
	}
	return run(ctx, "systemd-run", systemdRunArgs(u, os.Getenv("PATH")))
}

// Stop blocks until the stop job is done, which is after ExecStopPost.
func (*Systemd) Stop(ctx context.Context, name string) error {
	err := run(ctx, "systemctl", []string{"--user", "stop", "--", name})
	var exit *exec.ExitError
	// 5: "Unit … not loaded" — already gone and collected, which is what we wanted.
	if errors.As(err, &exit) && exit.ExitCode() == 5 {
		return nil
	}
	return err
}

// Active asks systemd. An error from systemctl (no user bus, for example)
// is returned, never read as "nothing is running": callers decide to start
// or stop work on this answer.
func (*Systemd) Active(ctx context.Context, prefix string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "list-units", "--all", "--plain",
		"--no-legend", "--no-pager", "--full", "--type=service", "--", prefix+"*")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("systemctl list-units: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return parseListUnits(string(out), prefix), nil
}

// parseListUnits reads `systemctl list-units --plain --no-legend` lines:
// UNIT LOAD ACTIVE SUB DESCRIPTION, possibly preceded by a "●" marker.
func parseListUnits(out, prefix string) []string {
	var names []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) > 0 && !strings.HasSuffix(f[0], unitSuffix) {
			f = f[1:] // status marker
		}
		if len(f) < 3 || !strings.HasPrefix(f[0], prefix) {
			continue
		}
		switch f[2] {
		case "active", "activating", "deactivating", "reloading", "refreshing":
			names = append(names, f[0])
		}
	}
	slices.Sort(names)
	return names
}

// systemdRunArgs is the systemd-run argv after the program name.
func systemdRunArgs(u Unit, hostPATH string) []string {
	args := []string{"--user", "--collect", "--quiet", "--service-type=exec", "--unit", u.Name}
	// The user manager's PATH is not the node's; without this the unit could
	// not find pasta, bwrap or a harness installed under the user's home.
	if hostPATH != "" && !slices.ContainsFunc(u.Env, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") }) {
		args = append(args, "--setenv=PATH="+hostPATH)
	}
	for _, kv := range u.Env {
		args = append(args, "--setenv="+kv)
	}
	for _, p := range unitProperties(u) {
		args = append(args, "--property", p)
	}
	args = append(args, "--")
	for _, a := range u.Argv {
		// systemd expands $VAR in ExecStart (systemd-run's default
		// --expand-environment=yes, the only behaviour before v254); "$$" is a
		// literal "$" on every version.
		args = append(args, strings.ReplaceAll(a, "$", "$$"))
	}
	return args
}

func unitProperties(u Unit) []string {
	r := u.Resources
	var props []string
	if r.CPU > 0 {
		props = append(props, fmt.Sprintf("CPUQuota=%d%%", max(1, int(math.Round(100*r.CPU)))))
	}
	if r.MemoryMiB > 0 {
		// No swap: a worker over its cap is OOM-killed instead of thrashing the host.
		props = append(props, fmt.Sprintf("MemoryMax=%dM", r.MemoryMiB), "MemorySwapMax=0")
	}
	if r.PIDs > 0 {
		props = append(props, fmt.Sprintf("TasksMax=%d", r.PIDs))
	}
	if r.TimeoutSeconds > 0 {
		props = append(props, fmt.Sprintf("RuntimeMaxSec=%d", r.TimeoutSeconds))
	}
	// NoNewPrivileges is deliberately not set: bwrap sets PR_SET_NO_NEW_PRIVS
	// itself before exec'ing the worker, and setting it on the unit blocks the
	// AppArmor domain transition into the bwrap/unshare profiles that Ubuntu
	// 24.04+ needs for unprivileged user namespaces.
	props = append(props, "KillMode=control-group", "TimeoutStopSec=10s")
	if len(u.StopPost) > 0 {
		props = append(props, "ExecStopPost="+execLine(u.StopPost))
	}
	return props
}

// execLine renders a command for an Exec*= property. The ":" prefix turns
// off $VAR expansion. Each word is double-quoted with C escapes, which
// systemd unquotes and unescapes. "%" is left alone: transient units get no
// specifier expansion (checked on systemd 262: "%%" arrives as "%%").
func execLine(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = strconv.Quote(a)
	}
	return ":" + strings.Join(words, " ")
}

// run executes a short host command and folds its stderr into the error.
func run(ctx context.Context, name string, args []string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return &cmdError{name: name, err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return nil
}

type cmdError struct {
	name   string
	err    error
	stderr string
}

func (e *cmdError) Error() string {
	if e.stderr == "" {
		return e.name + ": " + e.err.Error()
	}
	return e.name + ": " + e.err.Error() + ": " + e.stderr
}

func (e *cmdError) Unwrap() error { return e.err }
