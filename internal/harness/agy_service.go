package harness

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The AgY login lives in a dedicated Secret Service: a private dbus-daemon
// plus gnome-keyring-daemon, run as a systemd user unit. Names and paths
// are kept stable across versions so an existing sign-in keeps working and
// every installed version shares one running service.
const (
	agyUnit        = "swarm-agy-auth.service"
	agyRuntimeName = "swarm-agy"
	agyCredName    = "swarm-agy-keyring"
)

type agyPaths struct{ state, runtime string }

func agyPathsFor(getenv func(string) string) agyPaths {
	root := getenv("XDG_RUNTIME_DIR")
	if root == "" {
		root = filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
	}
	return agyPaths{
		state:   filepath.Join(xdgStateHome(getenv), "swarm", "auth", "agy"),
		runtime: filepath.Join(root, agyRuntimeName),
	}
}

func (p agyPaths) enrolled() string { return filepath.Join(p.state, "enrolled") }
func (p agyPaths) bus() string      { return filepath.Join(p.runtime, "bus") }
func (p agyPaths) ready() string    { return filepath.Join(p.runtime, "ready") }

// ready reports a running service: the ready marker exists and the bus
// socket accepts a connection.
func (p agyPaths) serviceReady() bool {
	if !isFile(p.ready()) {
		return false
	}
	c, err := net.DialTimeout("unix", p.bus(), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// agyServeCommand is how the unit runs the service; tests replace the
// executable so nothing depends on the test binary.
var agyServeCommand = func() (string, error) { return os.Executable() }

// agyStartWait bounds how long Prepare waits for a started service.
var agyStartWait = 8 * time.Second

// ensureAgyService reuses a running service, whoever started it, and
// otherwise starts one. It never stops or restarts a service.
func ensureAgyService(ctx context.Context, getenv func(string) string) error {
	p := agyPathsFor(getenv)
	if p.serviceReady() {
		return nil
	}
	tools, err := agyHostTools(getenv)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(p.state, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(p.state, "start.lock"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := flockContext(ctx, lock); err != nil {
		return err
	}
	if p.serviceReady() {
		return nil
	}
	// An active unit that is not ready yet is still starting: wait for it.
	active := exec.CommandContext(ctx, tools["systemctl"], "--user", "is-active", "--quiet", "--", agyUnit).Run() == nil
	if !active {
		self, err := agyServeCommand()
		if err != nil {
			return fmt.Errorf("cannot find the swarm binary to run AgY's login service: %w", err)
		}
		out, err := exec.CommandContext(ctx, tools["systemd-run"], agyUnitArgs(getenv, self)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("could not start AgY's login service: %s", strings.TrimSpace(string(out)))
		}
	}
	deadline := time.Now().Add(agyStartWait)
	for time.Now().Before(deadline) {
		if p.serviceReady() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("AgY's login service did not start in %s; see `journalctl --user -u %s -n 20`", p.runtime, agyUnit)
}

// agyHostTools finds the host programs the login service runs, by name.
func agyHostTools(getenv func(string) string) (map[string]string, error) {
	path := getenv("PATH")
	tools := map[string]string{}
	var missing []string
	for _, t := range []string{"dbus-daemon", "gnome-keyring-daemon", "gdbus", "systemd-creds", "systemctl", "systemd-run"} {
		if found, ok := lookPath(t, path); ok {
			tools[t] = found
		} else {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("AgY's login service needs %s on the host; install dbus, gnome-keyring, glib2 (gdbus) and systemd",
			strings.Join(missing, ", "))
	}
	return tools, nil
}

// agyUnitArgs is the systemd-run command line for the service unit.
func agyUnitArgs(getenv func(string) string, self string) []string {
	args := []string{
		"--user", "--unit=" + agyUnit, "--collect",
		"--property=Type=exec",
		"--property=RuntimeDirectory=" + agyRuntimeName,
		"--property=MemoryMax=128M",
		"--property=TasksMax=32",
		"--setenv=GOMAXPROCS=2",
	}
	for _, k := range []string{"XDG_STATE_HOME", "XDG_RUNTIME_DIR", "PATH"} {
		if v := getenv(k); v != "" && !strings.ContainsAny(v, "\r\n") {
			args = append(args, "--setenv="+k+"="+v)
		}
	}
	return append(args, self, "_agy-serve")
}

// agyBusConfig is the private bus: session type, EXTERNAL auth (same uid
// only), and only the Secret Service name may be owned.
func agyBusConfig(address string) string {
	var esc bytes.Buffer
	_ = xml.EscapeText(&esc, []byte(address))
	return `<busconfig>
  <type>session</type>
  <listen>` + esc.String() + `</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow send_destination="org.freedesktop.DBus"/>
    <allow send_destination="org.freedesktop.secrets"/>
    <allow own="org.freedesktop.secrets"/>
    <allow send_type="method_return"/>
    <allow send_type="error"/>
    <allow send_type="signal"/>
    <allow receive_sender="*"/>
  </policy>
</busconfig>
`
}

// daemon is a started child whose exit can be awaited without blocking.
type daemon struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func startDaemon(cmd *exec.Cmd) (*daemon, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	d := &daemon{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(d.done) }()
	return d, nil
}

func (d *daemon) exited() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

// stop sends SIGTERM and kills after 5 s.
func (d *daemon) stop() {
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-d.done:
	case <-time.After(5 * time.Second):
		_ = d.cmd.Process.Kill()
		<-d.done
	}
}

// ServeAgyAuth runs AgY's private Secret Service until either daemon dies
// or ctx ends. It is the body of the hidden `swarm _agy-serve` subcommand
// that the swarm-agy-auth.service unit runs; the environment
// (XDG_STATE_HOME, XDG_RUNTIME_DIR, PATH) comes from the unit.
func ServeAgyAuth(ctx context.Context) error {
	p := agyPathsFor(os.Getenv)
	for _, d := range []string{p.runtime, filepath.Join(p.state, "data"), filepath.Join(p.runtime, "config"), filepath.Join(p.runtime, "cache")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	address := "unix:path=" + p.bus()
	conf := filepath.Join(p.runtime, "bus.conf")
	if err := os.WriteFile(conf, []byte(agyBusConfig(address)), 0o600); err != nil {
		return err
	}
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/bin:/bin"
	}
	// The daemons see only this private bus and their own directories,
	// never the desktop session.
	env := []string{
		"PATH=" + path,
		"HOME=" + p.state,
		"XDG_DATA_HOME=" + filepath.Join(p.state, "data"),
		"XDG_CONFIG_HOME=" + filepath.Join(p.runtime, "config"),
		"XDG_CACHE_HOME=" + filepath.Join(p.runtime, "cache"),
		"XDG_RUNTIME_DIR=" + p.runtime,
		"DBUS_SESSION_BUS_ADDRESS=" + address,
	}

	busCmd := exec.Command("dbus-daemon", "--nofork", "--config-file="+conf)
	busCmd.Env = env
	bus, err := startDaemon(busCmd)
	if err != nil {
		return fmt.Errorf("cannot start AgY's D-Bus daemon: %w", err)
	}
	defer bus.stop()
	for i := 0; ; i++ {
		if st, err := os.Stat(p.bus()); err == nil && st.Mode()&os.ModeSocket != 0 {
			break
		}
		if bus.exited() {
			return errors.New("AgY's D-Bus daemon exited during startup")
		}
		if i == 50 {
			return errors.New("AgY's D-Bus daemon did not create its socket")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The keyring's passphrase is a systemd user credential; it goes from
	// systemd-creds straight into gnome-keyring-daemon's stdin.
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	keyCmd := exec.Command("gnome-keyring-daemon", "--foreground", "--unlock", "--components=secrets",
		"--control-directory", filepath.Join(p.runtime, "control"))
	keyCmd.Env, keyCmd.Stdin = env, r
	var decryptErr bytes.Buffer
	decryptCmd := exec.Command("systemd-creds", "decrypt", "--user", "--name="+agyCredName,
		filepath.Join(p.state, "keyring.cred"), "-")
	decryptCmd.Stdout, decryptCmd.Stderr = w, &decryptErr
	keyring, err := startDaemon(keyCmd)
	if err != nil {
		r.Close()
		w.Close()
		return fmt.Errorf("cannot start AgY's keyring daemon: %w", err)
	}
	defer func() {
		_ = os.Remove(p.ready())
		keyring.stop()
	}()
	decrypt, err := startDaemon(decryptCmd)
	r.Close()
	w.Close()
	if err != nil {
		return fmt.Errorf("cannot run systemd-creds to unlock AgY's keyring: %w", err)
	}
	select {
	case <-decrypt.done:
		if !decrypt.cmd.ProcessState.Success() {
			return fmt.Errorf("could not unlock AgY's keyring: %s", strings.TrimSpace(decryptErr.String()))
		}
	case <-time.After(5 * time.Second):
		decrypt.stop()
		return errors.New("systemd-creds did not decrypt AgY's keyring passphrase in 5 s")
	}

	for i := 0; ; i++ {
		if keyring.exited() {
			return errors.New("AgY's keyring daemon exited during startup")
		}
		if secretServiceOwned(ctx, env) {
			break
		}
		if i == 50 {
			return errors.New("AgY's keyring did not register the Secret Service")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := os.WriteFile(p.ready(), nil, 0o600); err != nil {
		return err
	}
	select {
	case <-bus.done:
		return errors.New("AgY's D-Bus daemon exited")
	case <-keyring.done:
		return errors.New("AgY's keyring daemon exited")
	case <-ctx.Done():
		return nil
	}
}

// secretServiceOwned asks the private bus whether org.freedesktop.secrets
// has an owner.
func secretServiceOwned(ctx context.Context, env []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gdbus", "call", "--session",
		"--dest", "org.freedesktop.DBus", "--object-path", "/org/freedesktop/DBus",
		"--method", "org.freedesktop.DBus.NameHasOwner", "org.freedesktop.secrets")
	cmd.Env = env
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "(true,)"
}
