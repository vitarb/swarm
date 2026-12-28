package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
)

// startWait is how long a started server has to answer its health check;
// stopWait how long a stopped one has to exit, in-flight requests and its
// node included.
const (
	startWait = 10 * time.Second
	stopWait  = 30 * time.Second
)

// connect returns a client for the configured server. When the server is on
// this machine and not running, it is started: through the user's systemd
// unit if one is installed, else as a detached `swarm server`. A local server
// left over from another build of swarm is restarted, once.
func connect(ctx context.Context, cfg *config.Config, o Options) (*api.Client, *os.Process, bool, *api.Health, error) {
	addr, getenv := cfg.Client.Server, o.Getenv
	probe, err := api.New(addr, "", api.WithTimeout(5*time.Second))
	if err != nil {
		return nil, nil, false, nil, err
	}
	local, auto := loopback(addr), getenv("SWARM_NO_AUTOSTART") != "1"
	var started *os.Process
	autoStarted := false
	h, err := probe.Health(ctx)
	switch {
	case err != nil:
		if !refused(err) || !local || !auto {
			return nil, nil, false, nil, fmt.Errorf("the swarm server at %s does not answer (%v); start it with `%s server`, "+
				"or set [client] server in %s", addr, err, selfName(o.Self), config.MachineFile(getenv))
		}
		if started, h, err = startServer(ctx, cfg, getenv, o.Self, probe); err != nil {
			return nil, nil, false, nil, err
		}
		autoStarted = true
	case local && auto && !o.NoAutoRestart && stale(h, o.Version):
		was := h
		if started, h, err = restartServer(ctx, cfg, getenv, o.Self, probe, h); err != nil {
			return nil, started, false, nil, err
		}
		autoStarted = true
		fmt.Fprintf(o.Stderr, "swarm: restarted the local server (was %s, now %s)\n", describe(was, h), describe(h, was))
	}
	if h.Protocol != api.ProtocolVersion {
		return nil, started, autoStarted, h, protocolErr(addr, h, o.Version, local)
	}
	token, err := readToken(cfg, getenv)
	if err != nil {
		if !local || isWorkerEnrolled(cfg, getenv) {
			return nil, started, autoStarted, h, err
		}
		token = "" // the server admits calls from its own machine without one
	}
	c, err := api.New(addr, token, api.WithTokenRefresher(func() (string, error) {
		fresh, err := config.Load(config.Options{Env: getenv})
		if err != nil {
			return "", err
		}
		if fresh.Client.Server != addr {
			return "", fmt.Errorf("configured server changed from %s to %s; refusing to send credentials across servers", addr, fresh.Client.Server)
		}
		return readToken(fresh, getenv)
	}))
	return c, started, autoStarted, h, err
}

// stale reports a server from another build: another protocol, or another
// release. Development builds ("dev" or "-dirty") are told apart by protocol
// only, so rebuilding or invoking a binary from a dirty worktree does not
// restart a running local server on every call.
func stale(h *api.Health, version string) bool {
	return h.Protocol != api.ProtocolVersion || (release(h.Version) && release(version) && h.Version != version)
}

func release(v string) bool { return v != "" && v != "dev" && !strings.HasSuffix(v, "-dirty") }

// describe names a server's build for the restart notice, with its protocol
// when that is what differs from other.
func describe(h, other *api.Health) string {
	v := h.Version
	if v == "" {
		v = "unknown"
	}
	if h.Protocol != other.Protocol {
		v += fmt.Sprintf(" protocol %d", h.Protocol)
	}
	return v
}

func protocolErr(addr string, h *api.Health, version string, local bool) error {
	if version == "" {
		version = "unknown"
	}
	msg := fmt.Sprintf("the swarm server at %s is version %s (protocol %d) and this swarm is version %s (protocol %d); they cannot talk",
		addr, h.Version, h.Protocol, version, api.ProtocolVersion)
	if local {
		return errors.New(msg + ": stop it with `swarm server stop`, and the next call starts this version")
	}
	return errors.New(msg + ": upgrade the older side")
}

// isWorkerEnrolled reports whether this machine is currently enrolled as a
// scoped worker without an explicit operator [client] token_file override.
// <state>/node-token exists only while enrolled as a worker (including over
// same-port ssh -R loopback tunnels); in that state, <state>/token (if any)
// belongs to this machine's own local server and must never be sent.
func isWorkerEnrolled(cfg *config.Config, getenv func(string) string) bool {
	if cfg.Client.TokenFile != "" {
		return false
	}
	state := config.StateDir(getenv)
	if state == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(state, "node-token"))
	return err == nil
}

// readToken reads the operator token for the configured server.
func readToken(cfg *config.Config, getenv func(string) string) (string, error) {
	if isWorkerEnrolled(cfg, getenv) {
		return "", fmt.Errorf("this machine is enrolled as a worker for %s (using %s) and does not hold the server's operator token; "+
			"run operator commands on the server's machine, or copy its operator token and set [client] token_file in %s",
			cfg.Client.Server, filepath.Join(config.StateDir(getenv), "node-token"), config.MachineFile(getenv))
	}
	path := cfg.TokenFile()
	where := fmt.Sprintf("it is the file `token` in the server's state directory (~/.local/state/%s/token on the server's machine); "+
		"copy it to ", config.AppName)
	if path == "" {
		return "", errors.New("no token file for the server: " + where +
			"this machine and set [client] token_file in " + config.MachineFile(getenv))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading the server token: %w; %s%s, or set [client] token_file in %s",
			err, where, path, config.MachineFile(getenv))
	}
	tok := strings.TrimSpace(string(data))
	if strings.HasPrefix(tok, "swn_") {
		return "", fmt.Errorf("token file %s holds a scoped worker token, not the server's operator token; "+
			"run operator commands on the server's machine or copy its operator token", path)
	}
	return tok, nil
}

// refused reports a connection the server's address actively refused: the
// one failure that means "not running" rather than "unreachable".
func refused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)
}

func loopback(addr string) bool {
	u, err := url.Parse(addr)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func selfName(self string) string {
	if self == "" {
		return "swarm"
	}
	return self
}

// startServer starts the local server and waits for its health check.
func startServer(ctx context.Context, cfg *config.Config, getenv func(string) string, self string, probe *api.Client) (*os.Process, *api.Health, error) {
	env := childEnv(getenv)
	unit := config.AppName + ".service"
	var tried []string
	var proc *os.Process
	if hasUnit(ctx, env, unit) {
		tried = append(tried, "systemctl --user start "+unit)
		if err := systemctl(ctx, env, "start", unit); err != nil {
			return nil, nil, err
		}
	} else {
		if self == "" {
			exe, err := os.Executable()
			if err != nil {
				return nil, nil, err
			}
			self = exe
		}
		state := config.StateDir(getenv)
		if state == "" {
			return nil, nil, errors.New("cannot start the server: no state directory (set HOME or SWARM_STATE_DIR)")
		}
		logPath := filepath.Join(state, "server.log")
		tried = append(tried, self+" server (log: "+logPath+")")
		var err error
		if proc, err = spawnDetached(self, env, state, logPath); err != nil {
			return nil, nil, fmt.Errorf("starting %s server: %w", self, err)
		}
	}
	h, err := awaitHealth(ctx, probe)
	if err != nil {
		return proc, nil, fmt.Errorf("the swarm server at %s did not come up within %v after trying %s: %w; "+
			"start it by hand with `%s server` and look at its output",
			cfg.Client.Server, startWait, strings.Join(tried, ", "), err, selfName(self))
	}
	return proc, h, nil
}

// restartServer replaces the running local server h with this build. Agents
// keep running in their units; the new server's node picks them up again.
func restartServer(ctx context.Context, cfg *config.Config, getenv func(string) string, self string, probe *api.Client, h *api.Health) (*os.Process, *api.Health, error) {
	env := childEnv(getenv)
	unit := config.AppName + ".service"
	if unitActive(ctx, env, unit) {
		// Through systemd, or it would restart the old server behind our back.
		if err := systemctl(ctx, env, "restart", unit); err != nil {
			return nil, nil, err
		}
		h, err := awaitHealth(ctx, probe)
		if err != nil {
			return nil, nil, fmt.Errorf("the swarm server at %s did not come back after systemctl --user restart %s: %w; "+
				"see journalctl --user -u %s", cfg.Client.Server, unit, err, unit)
		}
		return nil, h, nil
	}
	shutdownClient := probe
	if tok, err := readToken(cfg, getenv); err == nil && tok != "" {
		if authProbe, err := api.New(cfg.Client.Server, tok, api.WithTimeout(5*time.Second)); err == nil {
			shutdownClient = authProbe
		}
	}
	if err := shutdown(ctx, shutdownClient, h); err != nil {
		return nil, nil, fmt.Errorf("replacing the local server (version %s) with this build: %w", h.Version, err)
	}
	return startServer(ctx, cfg, getenv, self, probe)
}

// StopServer stops this machine's server, the one [client] server names:
// through systemd when it runs as the user's unit, else by asking it. It
// waits until the server has exited, and reports false when none was
// running.
func StopServer(ctx context.Context, cfg *config.Config, getenv func(string) string) (bool, error) {
	addr := cfg.Client.Server
	if !loopback(addr) {
		return false, fmt.Errorf("[client] server is %s, on another machine: run `swarm server stop` there", addr)
	}
	env := childEnv(getenv)
	unit := config.AppName + ".service"
	if unitActive(ctx, env, unit) {
		return true, systemctl(ctx, env, "stop", unit)
	}
	token, _ := readToken(cfg, getenv)
	probe, err := api.New(addr, token, api.WithTimeout(5*time.Second))
	if err != nil {
		return false, err
	}
	h, err := probe.Health(ctx)
	if err != nil {
		if refused(err) {
			return false, nil
		}
		return false, fmt.Errorf("the swarm server at %s does not answer: %w", addr, err)
	}
	return true, shutdown(ctx, probe, h)
}

// ReloadServerConfig asks the configured running server to reload its
// machine-only [server.models] and [server.scheduler] policy without
// auto-starting a daemon.
func ReloadServerConfig(ctx context.Context, cfg *config.Config, getenv func(string) string) (*api.ConfigReloadResponse, error) {
	addr := cfg.Client.Server
	local := loopback(addr)
	token, err := readToken(cfg, getenv)
	if err != nil {
		if !local || isWorkerEnrolled(cfg, getenv) {
			return nil, err
		}
		token = "" // the server admits admin calls from loopback without a token unless require_auth=true
	}
	cl, err := api.New(addr, token, api.WithTimeout(10*time.Second))
	if err != nil {
		return nil, err
	}
	resp, err := cl.ReloadConfig(ctx)
	if err != nil {
		if refused(err) {
			return nil, fmt.Errorf("no swarm server is running at %s", addr)
		}
		return nil, err
	}
	return resp, nil
}

// shutdown asks a running server to exit and waits until it has: its
// process is gone and its address refuses connections, or answers from
// another process (a waiting Lead may start the next one at once), so a new
// server can take its files.
func shutdown(ctx context.Context, probe *api.Client, h *api.Health) error {
	if err := probe.Shutdown(ctx); err != nil {
		var ae *api.Error
		if errors.As(err, &ae) && (ae.Code == api.CodeNotFound || ae.Code == api.CodeInvalid) {
			return fmt.Errorf("the server (version %s) is too old to be stopped from here: end its `swarm server` process, "+
				"and the next call starts this version", h.Version)
		}
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, stopWait)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		now, err := probe.Health(ctx)
		replaced := err == nil && h.PID != 0 && now.PID != h.PID
		if (err != nil && refused(err) || replaced) && (h.PID == 0 || exited(h.PID)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the server (pid %d) is still running %v after it was asked to stop", h.PID, stopWait)
		case <-tick.C:
		}
	}
}

// exited reports whether process pid has ended. A zombie has: only its
// parent's wait for it is missing.
func exited(pid int) bool {
	if stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		// The state follows the command name, which is in parentheses and
		// may contain anything.
		i := bytes.LastIndexByte(stat, ')')
		return i >= 0 && i+2 < len(stat) && stat[i+2] == 'Z'
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// systemctl runs `systemctl --user <verb> <unit>`.
func systemctl(ctx context.Context, env []string, verb, unit string) error {
	cmd := exec.CommandContext(ctx, "systemctl", "--user", verb, unit)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl --user %s %s: %v: %s", verb, unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// unitActive reports whether the server runs as the user's systemd unit.
// Any failure to ask means no.
func unitActive(ctx context.Context, env []string, unit string) bool {
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "is-active", "--quiet", unit)
	cmd.Env = env
	return cmd.Run() == nil
}

// hasUnit reports whether the user's systemd knows the unit. Any failure to
// ask (no systemd, no user bus) means no.
func hasUnit(ctx context.Context, env []string, unit string) bool {
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "cat", unit)
	cmd.Env = env
	return cmd.Run() == nil
}

// spawnDetached starts `self server` in its own session, so it outlives the
// CLI, with its output in logPath.
func spawnDetached(self string, env []string, state, logPath string) (*os.Process, error) {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	null, err := os.Open(os.DevNull)
	if err != nil {
		return nil, err
	}
	defer null.Close()
	cmd := exec.Command(self, "server")
	cmd.Env = env
	cmd.Dir = state
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Process, nil
}

// awaitHealth polls the health route until it answers. There is nothing to
// long-poll before the server listens.
func awaitHealth(ctx context.Context, probe *api.Client) (*api.Health, error) {
	ctx, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		h, err := probe.Health(ctx)
		if err == nil {
			return h, nil
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-tick.C:
		}
	}
}

// childEnv is this process's environment with the variables that locate
// swarm's files taken from getenv, so a server started for a session uses
// the same configuration, state and token as the session.
func childEnv(getenv func(string) string) []string {
	// PATH is not among them: git must stay findable whatever getenv holds.
	keys := []string{
		"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR",
		"DBUS_SESSION_BUS_ADDRESS", "SWARM_CONFIG", "SWARM_STATE_DIR", "SWARM_FAKE_HARNESS",
	}
	drop := map[string]bool{}
	for _, k := range keys {
		drop[k] = true
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			env = append(env, kv)
		}
	}
	for _, k := range keys {
		if v := getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}
