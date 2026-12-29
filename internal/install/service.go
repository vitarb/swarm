package install

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/config"
)

// The server's user service is optional: the first client call starts the
// server on its own. It is for people who want it up from login. A machine
// that joined another server has the node's service instead (`node join`).

// unit is one systemd user unit swarm writes. The first line of its file is
// marker: a file without it is the user's and is never changed.
type unit struct {
	name   string
	marker string
	by     string // the command that writes it, for "left alone" reports
	text   string // the file after the marker line
	// restart: start it again even when the file is unchanged, because what
	// it runs reads configuration that has just changed.
	restart bool
}

func serverUnit(binary string) unit {
	return unit{
		name:   config.AppName + ".service",
		marker: fmt.Sprintf("# written by `%s install`; `%s uninstall` removes it", config.AppName, config.AppName),
		by:     config.AppName + " install",
		text: fmt.Sprintf(`[Unit]
Description=%s server

[Service]
ExecStart=%s server
Restart=on-failure

[Install]
WantedBy=default.target
`, config.AppName, execPath(binary)),
	}
}

// NodeUnitName is the unit `node join` installs.
func NodeUnitName() string { return config.AppName + "-node.service" }

func nodeUnit(binary string) unit {
	return unit{
		name:   NodeUnitName(),
		marker: fmt.Sprintf("# written by `%s node join`; `%s node leave` removes it", config.AppName, config.AppName),
		by:     config.AppName + " node join",
		text: fmt.Sprintf(`[Unit]
Description=%s node

[Service]
ExecStart=%s node
Restart=always
RestartSec=5s

[Install]
WantedBy=default.target
`, config.AppName, execPath(binary)),
		restart: true,
	}
}

func execPath(binary string) string {
	exe := strings.ReplaceAll(binary, "%", "%%")
	if strings.ContainsAny(exe, " \t\"'\\") {
		exe = strconv.Quote(exe)
	}
	return exe
}

func (u unit) file() string { return u.marker + "\n" + u.text }

// UnitFile is where the user's systemd looks for a unit named name.
func UnitFile(getenv func(string) string, home, name string) string {
	base := getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(expandHome(home, base), "systemd", "user", name)
}

// NodeService installs and (re)starts the node's unit, or with remove
// stops and removes it. It reports false if that failed.
func NodeService(ctx context.Context, o Options, remove bool) bool {
	j := newJob(o, remove)
	j.Service = true
	j.unit(ctx, nodeUnit(j.Binary))
	return !j.failed
}

func (j *job) service(ctx context.Context) { j.unit(ctx, serverUnit(j.Binary)) }

func (j *job) unit(ctx context.Context, u unit) {
	if !j.Service && (!j.remove || len(j.Only) > 0) {
		return
	}
	path := UnitFile(j.Getenv, j.Home, u.name)
	old, exists, err := ReadProfile(path)
	if err != nil {
		j.fail("systemd", "service", err)
		return
	}
	ours := exists && strings.HasPrefix(string(old), u.marker+"\n")
	switch {
	case !j.Service && !ours:
		return // without --service an existing unit is left as it is
	case exists && !ours:
		j.skip("systemd", "service", fmt.Sprintf("left alone %s: not written by %s", j.short(path), u.by))
		return
	case j.remove && !exists:
		j.say("systemd", "service", "absent "+j.short(path))
		return
	}
	want := u.file()
	if !j.remove && string(old) == want && (j.DryRun || j.systemctl(ctx, false, "is-enabled", "--quiet", u.name) == nil) {
		if u.restart && !j.DryRun {
			if err := j.systemctl(ctx, true, "restart", u.name); err != nil {
				j.fail("systemd", "service", err)
				return
			}
			j.did("systemd", "service", "restarted", u.name)
			return
		}
		j.say("systemd", "service", "unchanged "+j.short(path))
		return
	}
	switch {
	case j.DryRun && j.remove:
		j.did("systemd", "service", "removed", j.short(path))
	case j.DryRun:
		j.did("systemd", "service", "enabled", j.short(path))
	case j.remove:
		// Stop it first: a unit file removed under a running service leaves
		// systemd tracking a ghost.
		if err := j.systemctl(ctx, true, "disable", "--now", u.name); err != nil {
			j.fail("systemd", "service", err)
			return
		}
		if err := os.Remove(path); err != nil {
			j.fail("systemd", "service", err)
			return
		}
		if err := j.systemctl(ctx, true, "daemon-reload"); err != nil {
			j.fail("systemd", "service", err)
			return
		}
		j.did("systemd", "service", "removed", j.short(path))
	default:
		if err := WriteProfile(path, []byte(want), 0o644); err != nil {
			j.fail("systemd", "service", err)
			return
		}
		start := [][]string{{"daemon-reload"}, {"enable", "--now", u.name}}
		if u.restart {
			// --now would leave a running node on its old configuration.
			start = [][]string{{"daemon-reload"}, {"enable", u.name}, {"restart", u.name}}
		}
		for _, args := range start {
			if err := j.systemctl(ctx, true, args...); err != nil {
				j.fail("systemd", "service", err)
				return
			}
		}
		j.did("systemd", "service", "enabled", j.short(path))
	}
}

// systemctl runs `systemctl --user ARGS`. Only a reported call's failure
// carries its output; a query's failure is just an answer.
func (j *job) systemctl(ctx context.Context, report bool, args ...string) error {
	exe, err := j.LookPath("systemctl")
	if err != nil {
		return fmt.Errorf("systemctl is not on PATH")
	}
	out, err := j.Run(ctx, Cmd{Path: exe, Args: append([]string{"--user"}, args...)})
	if err != nil && report {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, firstLine(msg))
		}
		return fmt.Errorf("systemctl --user %s: %v", strings.Join(args, " "), err)
	}
	return err
}
