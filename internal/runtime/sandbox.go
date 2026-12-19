package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// Bind is an extra mount into the sandbox.
type Bind struct {
	Source, Target string
	Writable       bool
}

// Sandbox describes one sandboxed command.
type Sandbox struct {
	Workspace, Home, Inputs, Publish, Inbox, Socket string // host directories; empty = not mounted

	SwarmBinary       string            // bound at /opt/swarm/bin/swarm and put on PATH; empty = none
	Binds             []Bind            // extra mounts (harness binaries, dependency dirs, toolchains, caches)
	Env               map[string]string // extra environment; wins over everything set here
	PathDirs          []string          // extra PATH entries inside the sandbox (after /usr/bin)
	PrependPathDirs   []string          // prioritized PATH entries after /opt/swarm/bin and before /usr/local/bin (e.g. ccache wrappers)
	CPUs              float64           // for the parallelism hints; 0 = none
	ReadOnlyWorkspace bool              // mount /workspace read-only (--ro-bind)
	Offline           bool              // empty network namespace instead of pasta
	// HostNet shares the host's network namespace instead of pasta's, for a
	// vendor sign-in: an OAuth flow may wait on localhost for the browser's
	// redirect, which pasta's namespace would never receive.
	HostNet bool
	// LoopbackPorts are host loopback TCP ports forwarded outbound from pasta's
	// namespace (-T), for local model servers. Empty keeps -T none.
	LoopbackPorts []int
	Argv          []string // what runs inside
}

// Paths inside the sandbox.
const (
	SandboxWorkspace = "/workspace"
	SandboxHome      = "/worker"
	SandboxInputs    = "/inputs"
	SandboxPublish   = "/publish"
	SandboxInbox     = "/inbox"
	SandboxSocketDir = "/run/swarm"
	SandboxSwarm     = "/opt/swarm/bin/swarm"
)

// pastaArgs give the worker the host's routes through pasta's user-mode
// NAT, with no port forwarding in either direction (-t/-u inbound, -T/-U
// outbound to host loopback) and no gateway alias for the host, so host
// loopback services stay out of reach and parallel workers never collide
// on ports. "--dns none": the worker reads its nameservers from the bound
// resolv.conf, and without it pasta prints "Couldn't get any nameserver
// address" into the worker's stderr on hosts whose resolv.conf names only
// a loopback stub (systemd-resolved), even with --quiet.
var pastaArgs = []string{"--quiet", "--config-net", "-t", "none", "-u", "none", "-T", "none", "-U", "none", "--no-map-gw", "--dns", "none"}

// pastaArgsFor returns pasta's flags with -T forwarding only the given host
// loopback ports, or -T none when ports is empty.
func pastaArgsFor(ports []int) ([]string, error) {
	if len(ports) == 0 {
		return pastaArgs, nil
	}
	uniq := slices.Clone(ports)
	slices.Sort(uniq)
	uniq = slices.Compact(uniq)
	parts := make([]string, len(uniq))
	for i, p := range uniq {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("sandbox: invalid loopback port %d", p)
		}
		parts[i] = strconv.Itoa(p)
	}
	args := slices.Clone(pastaArgs)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-T" {
			args[i+1] = strings.Join(parts, ",")
			return args, nil
		}
	}
	return args, nil
}

// hostInfo is everything Command reads from the host, so the argv can be
// built and tested without it.
type hostInfo struct {
	bwrap, pasta string
	uid, gid     int
	root         string // "/" outside tests
	resolv       string // the resolv.conf to bind; empty = none
}

// Command builds the sandbox. The caller wires stdio and starts it.
//
// Online it is `pasta … -- bwrap … -- argv`: pasta creates the user and
// network namespaces and runs bwrap in them. Putting pasta in its own process
// group lets cancellation kill both pasta and outer bwrap directly (even when
// Ubuntu AppArmor confines pasta and blocks pasta -> bwrap pdeath_signal), and
// bwrap's --die-with-parent takes the inner PID namespace down with it. A
// command that dies of a signal is reported by bwrap as exit code 128+signal.
func (s Sandbox) Command(ctx context.Context) (*exec.Cmd, error) {
	h := hostInfo{uid: os.Getuid(), gid: os.Getgid(), root: "/"}
	var err error
	if h.bwrap, err = lookBwrap(); err != nil {
		return nil, err
	}
	if s.pasta() {
		if h.pasta, err = exec.LookPath("pasta"); err != nil {
			return nil, fmt.Errorf("pasta (package passt) is required for worker networking: %w", err)
		}
	}
	h.resolv, _ = effectiveResolvConf()
	argv, err := s.argv(h)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// If the supervisor dies, pasta (and through --die-with-parent everything
	// under it) dies too, even outside a unit's cgroup. Scope Setpgid to pasta
	// runs only so interactive HostNet callers (e.g. `swarm login agy`) stay in
	// the controlling terminal's foreground process group.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGKILL,
		Setpgid:   s.pasta(),
	}
	if s.pasta() {
		cmd.Cancel = func() error {
			return KillProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	return cmd, nil
}

// KillProcessGroup sends sig to the process group led by pid. ESRCH maps to
// os.ErrProcessDone so exec.Cmd.Cancel treats already-exited groups cleanly.
func KillProcessGroup(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return os.ErrProcessDone
	}
	if err := syscall.Kill(-pid, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return nil
}

// pasta reports whether the sandbox runs under pasta's network namespace.
func (s Sandbox) pasta() bool { return !s.Offline && !s.HostNet }

func lookBwrap() (string, error) {
	if p, err := exec.LookPath("bwrap"); err == nil {
		return p, nil
	}
	if st, err := os.Stat("/usr/bin/bwrap"); err == nil && !st.IsDir() {
		return "/usr/bin/bwrap", nil
	}
	return "", fmt.Errorf("bubblewrap (bwrap) is required on PATH (apt install bubblewrap / dnf install bubblewrap / pacman -S bubblewrap)")
}

func (s Sandbox) argv(h hostInfo) ([]string, error) {
	if len(s.Argv) == 0 {
		return nil, fmt.Errorf("sandbox: empty command")
	}
	if s.Offline && s.HostNet {
		return nil, fmt.Errorf("sandbox: Offline and HostNet exclude each other")
	}
	var argv []string
	if s.pasta() {
		pargs, err := pastaArgsFor(s.LoopbackPorts)
		if err != nil {
			return nil, err
		}
		argv = append(argv, h.pasta)
		argv = append(argv, pargs...)
		argv = append(argv, "--")
	}
	argv = append(argv, h.bwrap, "--unshare-all")
	if !s.Offline {
		argv = append(argv, "--share-net") // pasta's namespace, or with HostNet the host's
	}
	argv = append(argv,
		"--unshare-user",
		// pasta maps the caller to root in its namespace; map back to the real
		// ids, because harnesses refuse to run as root (Claude rejects
		// --dangerously-skip-permissions as uid 0) and files on the host keep
		// their ownership.
		"--uid", strconv.Itoa(h.uid), "--gid", strconv.Itoa(h.gid),
		"--die-with-parent", "--new-session", "--clearenv")
	env := s.environ(h.root)
	for _, k := range slices.Sorted(maps.Keys(env)) {
		argv = append(argv, "--setenv", k, env[k])
	}
	argv = append(argv, systemBinds(h.root)...)
	argv = append(argv,
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/dev/shm",
		"--tmpfs", "/tmp",
		"--tmpfs", "/run")
	argv = append(argv, runStoreBinds(h.root)...)
	argv = append(argv, "--symlink", "/tmp", "/var/tmp")
	argv = append(argv, etcBinds(h.resolv)...)

	if s.SwarmBinary != "" {
		if st, err := os.Stat(s.SwarmBinary); err != nil || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("sandbox: swarm binary %s is not a regular file", s.SwarmBinary)
		}
		argv = append(argv, "--ro-bind", s.SwarmBinary, SandboxSwarm)
	}
	for _, m := range []struct {
		src, dst string
		rw       bool
	}{
		{s.Workspace, SandboxWorkspace, !s.ReadOnlyWorkspace},
		{s.Home, SandboxHome, true},
		{s.Inputs, SandboxInputs, false},
		{s.Publish, SandboxPublish, true},
		{s.Inbox, SandboxInbox, false},
		{s.Socket, SandboxSocketDir, true}, // connecting to a socket needs write access
	} {
		if m.src == "" {
			continue
		}
		if !isDir(m.src) {
			return nil, fmt.Errorf("sandbox: %s source %s is not a directory", m.dst, m.src)
		}
		argv = append(argv, bindFlag(m.rw), m.src, m.dst)
	}
	// After the standard mounts, so a dependency directory can land inside
	// /workspace.
	for _, b := range s.Binds {
		if _, err := os.Stat(b.Source); err != nil {
			return nil, fmt.Errorf("sandbox: bind source: %w", err)
		}
		if !strings.HasPrefix(b.Target, "/") {
			return nil, fmt.Errorf("sandbox: bind target %q is not absolute", b.Target)
		}
		argv = append(argv, bindFlag(b.Writable), b.Source, b.Target)
	}
	switch {
	case s.Workspace != "":
		argv = append(argv, "--chdir", SandboxWorkspace)
	case s.Home != "":
		argv = append(argv, "--chdir", SandboxHome)
	}
	argv = append(argv, "--")
	return append(argv, s.Argv...), nil
}

func bindFlag(writable bool) string {
	if writable {
		return "--bind"
	}
	return "--ro-bind"
}

// environ is the complete environment inside the sandbox.
func (s Sandbox) environ(root string) map[string]string {
	env := map[string]string{
		"PATH":   strings.Join(s.path(root), ":"),
		"HOME":   SandboxHome,
		"TMPDIR": "/tmp",
		// Keeps .pyc files out of the workspace diff.
		"PYTHONDONTWRITEBYTECODE": "1",
	}
	if s.CPUs > 0 {
		n := strconv.Itoa(max(1, int(math.Ceil(s.CPUs))))
		// Build tools size their pools from the host's core count, not the
		// cgroup's quota; told nothing they oversubscribe the CPU cap.
		env["GOMAXPROCS"] = n
		env["CARGO_BUILD_JOBS"] = n
		env["RAYON_NUM_THREADS"] = n
		env["CMAKE_BUILD_PARALLEL_LEVEL"] = n
		env["OMP_NUM_THREADS"] = n
		env["MAKEFLAGS"] = "-j" + n
		env["PYTHON_CPU_COUNT"] = n
		env["OPENBLAS_NUM_THREADS"] = n
		env["MKL_NUM_THREADS"] = n
		env["NUMEXPR_NUM_THREADS"] = n
		env["UV_CONCURRENT_BUILDS"] = n
	}
	if s.Offline {
		// Fail fast instead of waiting on network timeouts.
		env["CARGO_NET_OFFLINE"] = "true"
		env["UV_OFFLINE"] = "1"
		env["GOPROXY"] = "off"
		env["npm_config_offline"] = "true"
	}
	maps.Copy(env, s.Env)
	return env
}

// path puts swarm first, so a host install of another swarm never shadows
// the node's own; system and toolchain directories next; project-local tool
// directories last.
func (s Sandbox) path(root string) []string {
	var dirs []string
	if s.SwarmBinary != "" {
		dirs = append(dirs, "/opt/swarm/bin")
	}
	dirs = append(dirs, s.PrependPathDirs...)
	dirs = append(dirs, "/usr/local/bin", "/usr/bin", "/bin")
	for _, d := range []string{"/run/current-system/sw/bin", "/run/current-system/profile/bin"} {
		if isDir(filepath.Join(root, d)) {
			dirs = append(dirs, d)
		}
	}
	dirs = append(dirs, s.PathDirs...)
	dirs = append(dirs, "/workspace/node_modules/.bin", "/workspace/.venv/bin")
	var out []string
	for _, d := range dirs {
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}
