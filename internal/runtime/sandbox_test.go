package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// fakeRoot is a host root with a merged /usr and a Nix store.
func fakeRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"usr/bin", "usr/lib", "nix/store", "run/current-system/sw/bin"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{"bin": "usr/bin", "lib": "usr/lib", "lib64": "usr/lib"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func mkdirs(t *testing.T, names ...string) map[string]string {
	t.Helper()
	base := t.TempDir()
	out := map[string]string{}
	for _, n := range names {
		p := filepath.Join(base, n)
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
		out[n] = p
	}
	return out
}

// index finds the position of a consecutive run of args, or -1.
func index(argv []string, seq ...string) int {
	for i := range argv {
		if i+len(seq) <= len(argv) && slices.Equal(argv[i:i+len(seq)], seq) {
			return i
		}
	}
	return -1
}

func setenvValue(argv []string, key string) (string, bool) {
	for i := 0; i+2 < len(argv); i++ {
		if argv[i] == "--setenv" && argv[i+1] == key {
			return argv[i+2], true
		}
	}
	return "", false
}

func TestSandboxArgvOnline(t *testing.T) {
	root := fakeRoot(t)
	d := mkdirs(t, "work", "home", "inputs", "publish", "inbox", "sock", "deps")
	bin := filepath.Join(t.TempDir(), "swarm")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := Sandbox{
		Workspace: d["work"], Home: d["home"], Inputs: d["inputs"], Publish: d["publish"], Inbox: d["inbox"], Socket: d["sock"],
		SwarmBinary: bin,
		Binds:       []Bind{{Source: d["deps"], Target: "/workspace/node_modules"}, {Source: d["deps"], Target: "/opt/cache", Writable: true}},
		Env:         map[string]string{"SWARM_ATTEMPT": "a1", "GOMAXPROCS": "7"},
		PathDirs:    []string{"/opt/toolchains/go-bin"},
		CPUs:        2.5,
		Argv:        []string{"claude", "-p", "--", "hi"},
	}
	h := hostInfo{bwrap: "/usr/bin/bwrap", pasta: "/usr/bin/pasta", uid: 1000, gid: 1001, root: root,
		resolv: "/run/systemd/resolve/resolv.conf"}
	argv, err := s.argv(h)
	if err != nil {
		t.Fatal(err)
	}

	// pasta wraps bwrap, which wraps the command.
	wantHead := append([]string{"/usr/bin/pasta"}, pastaArgs...)
	wantHead = append(wantHead, "--", "/usr/bin/bwrap", "--unshare-all", "--share-net", "--unshare-user",
		"--uid", "1000", "--gid", "1001", "--die-with-parent", "--new-session", "--clearenv")
	if !slices.Equal(argv[:len(wantHead)], wantHead) {
		t.Fatalf("head:\n got %q\nwant %q", argv[:len(wantHead)], wantHead)
	}
	if tail := argv[len(argv)-7:]; !slices.Equal(tail, []string{"--chdir", "/workspace", "--", "claude", "-p", "--", "hi"}) {
		t.Fatalf("tail %q", tail)
	}

	mustHave := [][]string{
		{"--ro-bind", filepath.Join(root, "usr"), "/usr"},
		{"--symlink", "usr/bin", "/bin"},
		{"--symlink", "usr/lib", "/lib64"},
		{"--ro-bind", filepath.Join(root, "nix/store"), "/nix/store"},
		{"--proc", "/proc"}, {"--dev", "/dev"}, {"--tmpfs", "/dev/shm"}, {"--tmpfs", "/tmp"}, {"--tmpfs", "/run"},
		{"--ro-bind", filepath.Join(root, "run/current-system/sw"), "/run/current-system/sw"},
		{"--symlink", "/tmp", "/var/tmp"},
		{"--ro-bind-try", "/etc/passwd", "/etc/passwd"},
		{"--ro-bind-try", "/etc/static", "/etc/static"},
		{"--ro-bind", "/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"},
		{"--ro-bind", bin, "/opt/swarm/bin/swarm"},
		{"--bind", d["work"], "/workspace"},
		{"--bind", d["home"], "/worker"},
		{"--ro-bind", d["inputs"], "/inputs"},
		{"--bind", d["publish"], "/publish"},
		{"--ro-bind", d["inbox"], "/inbox"},
		{"--bind", d["sock"], "/run/swarm"},
		{"--ro-bind", d["deps"], "/workspace/node_modules"},
		{"--bind", d["deps"], "/opt/cache"},
	}
	for _, seq := range mustHave {
		if index(argv, seq...) < 0 {
			t.Errorf("missing %q", seq)
		}
	}
	// Order that matters: /run's tmpfs before what lives under /run; the
	// workspace before a dependency directory mounted inside it.
	before := func(a, b []string) {
		if ia, ib := index(argv, a...), index(argv, b...); ia < 0 || ib < 0 || ia > ib {
			t.Errorf("%q must come before %q", a, b)
		}
	}
	before([]string{"--tmpfs", "/run"}, []string{"--ro-bind", filepath.Join(root, "run/current-system/sw"), "/run/current-system/sw"})
	before([]string{"--tmpfs", "/run"}, []string{"--bind", d["sock"], "/run/swarm"})
	before([]string{"--bind", d["work"], "/workspace"}, []string{"--ro-bind", d["deps"], "/workspace/node_modules"})

	for _, gone := range []string{"--cap-drop", "--remount-ro"} {
		if slices.Contains(argv, gone) {
			t.Errorf("hardening-only flag %s present", gone)
		}
	}

	env := map[string]string{
		"HOME": "/worker", "TMPDIR": "/tmp", "SWARM_ATTEMPT": "a1",
		"GOMAXPROCS":       "7", // the caller's Env wins
		"CARGO_BUILD_JOBS": "3", "MAKEFLAGS": "-j3", "RAYON_NUM_THREADS": "3", "CMAKE_BUILD_PARALLEL_LEVEL": "3",
		"PATH": "/opt/swarm/bin:/usr/local/bin:/usr/bin:/bin:/run/current-system/sw/bin:/opt/toolchains/go-bin:/workspace/node_modules/.bin:/workspace/.venv/bin",
	}
	for k, want := range env {
		if got, ok := setenvValue(argv, k); !ok || got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if _, ok := setenvValue(argv, "CARGO_NET_OFFLINE"); ok {
		t.Error("offline hints set online")
	}
}

func TestSandboxArgvOffline(t *testing.T) {
	d := mkdirs(t, "work")
	s := Sandbox{Workspace: d["work"], Offline: true, Argv: []string{"make", "test"}}
	argv, err := s.argv(hostInfo{bwrap: "/usr/bin/bwrap", uid: 1, gid: 1, root: fakeRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	if argv[0] != "/usr/bin/bwrap" || slices.Contains(argv, "--share-net") || !slices.Contains(argv, "--unshare-all") {
		t.Fatalf("offline must be bwrap alone with its own empty network namespace: %q", argv)
	}
	for k, want := range map[string]string{"CARGO_NET_OFFLINE": "true", "UV_OFFLINE": "1", "GOPROXY": "off", "npm_config_offline": "true"} {
		if got, _ := setenvValue(argv, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if _, ok := setenvValue(argv, "GOMAXPROCS"); ok {
		t.Error("parallelism hints without CPUs")
	}
	if got, _ := setenvValue(argv, "PATH"); strings.HasPrefix(got, "/opt/swarm") {
		t.Errorf("swarm on PATH without a binary: %s", got)
	}
}

// TestSandboxArgvHostNet is the AgY sign-in shape: the host's network, only
// a home, and a socket bound under /run.
func TestSandboxArgvHostNet(t *testing.T) {
	d := mkdirs(t, "home")
	sock := filepath.Join(t.TempDir(), "bus")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := Sandbox{
		Home: d["home"], HostNet: true,
		Binds: []Bind{{Source: sock, Target: "/run/swarm-agy/bus"}},
		Env:   map[string]string{"TERM": "xterm-256color"},
		Argv:  []string{"/opt/swarm-agy/agy", "acp", "--login"},
	}
	// pasta is set to prove it is not used.
	h := hostInfo{bwrap: "/usr/bin/bwrap", pasta: "/usr/bin/pasta", uid: 1000, gid: 1001, root: fakeRoot(t)}
	argv, err := s.argv(h)
	if err != nil {
		t.Fatal(err)
	}
	wantHead := []string{"/usr/bin/bwrap", "--unshare-all", "--share-net", "--unshare-user",
		"--uid", "1000", "--gid", "1001", "--die-with-parent", "--new-session", "--clearenv"}
	if !slices.Equal(argv[:len(wantHead)], wantHead) || slices.Contains(argv, "/usr/bin/pasta") {
		t.Fatalf("host network must be bwrap alone sharing the network:\n got %q\nwant head %q", argv, wantHead)
	}
	if tail := argv[len(argv)-6:]; !slices.Equal(tail, []string{"--chdir", "/worker", "--", "/opt/swarm-agy/agy", "acp", "--login"}) {
		t.Fatalf("tail %q", tail)
	}
	if index(argv, "--bind", d["home"], "/worker") < 0 || index(argv, "--bind", SandboxWorkspace) >= 0 || slices.Contains(argv, SandboxWorkspace) {
		t.Errorf("want only a home mounted: %q", argv)
	}
	if ia, ib := index(argv, "--tmpfs", "/run"), index(argv, "--ro-bind", sock, "/run/swarm-agy/bus"); ia < 0 || ib < ia {
		t.Errorf("the bus socket must be bound after /run's tmpfs: %q", argv)
	}
	if got, _ := setenvValue(argv, "TERM"); got != "xterm-256color" {
		t.Errorf("TERM = %q", got)
	}
	if _, ok := setenvValue(argv, "CARGO_NET_OFFLINE"); ok {
		t.Error("offline hints set on the host network")
	}
	if _, err := (Sandbox{HostNet: true, Offline: true, Argv: []string{"x"}}).argv(h); err == nil {
		t.Error("HostNet with Offline accepted")
	}
}

func TestSandboxArgvErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(file, nil, 0o644)
	h := hostInfo{bwrap: "bwrap", pasta: "pasta", root: fakeRoot(t)}
	for name, s := range map[string]Sandbox{
		"no command":        {},
		"workspace missing": {Workspace: "/nonexistent/work", Argv: []string{"x"}},
		"workspace a file":  {Workspace: file, Argv: []string{"x"}},
		"binary missing":    {SwarmBinary: "/nonexistent/swarm", Argv: []string{"x"}},
		"bind missing":      {Binds: []Bind{{Source: "/nonexistent", Target: "/x"}}, Argv: []string{"x"}},
		"bind relative":     {Binds: []Bind{{Source: file, Target: "x"}}, Argv: []string{"x"}},
	} {
		if _, err := s.argv(h); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParallelismHintsRoundUp(t *testing.T) {
	for cpus, want := range map[float64]string{0.25: "1", 1: "1", 1.01: "2", 4: "4"} {
		if got := (Sandbox{CPUs: cpus}).environ("/")["CARGO_BUILD_JOBS"]; got != want {
			t.Errorf("CPUs %v: %s, want %s", cpus, got, want)
		}
	}
}

func TestChooseResolvConf(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stub := write("stub", "# resolved\nnameserver 127.0.0.53\noptions edns0\n")
	real := write("real", "nameserver 192.168.1.1\nnameserver fe80::1%eth0\nnameserver bogus\n")
	upstream := write("upstream", "nameserver 10.0.0.243\nnameserver 192.168.1.1\n")
	loopUp := write("loopup", "nameserver 127.0.0.1\n")
	missing := filepath.Join(dir, "missing")
	for _, c := range []struct {
		name, etc, up, want string
		servers             []string
	}{
		{"real file kept", real, upstream, real, []string{"192.168.1.1", "fe80::1"}},
		{"stub replaced by upstream", stub, upstream, upstream, []string{"10.0.0.243", "192.168.1.1"}},
		{"stub kept when upstream is loopback too", stub, loopUp, stub, []string{"127.0.0.53"}},
		{"stub kept without upstream", stub, missing, stub, []string{"127.0.0.53"}},
		{"nothing", missing, missing, "", nil},
		{"dangling etc, upstream used", missing, upstream, upstream, []string{"10.0.0.243", "192.168.1.1"}},
	} {
		got, servers := chooseResolvConf(c.etc, c.up)
		if got != c.want || !slices.Equal(servers, c.servers) {
			t.Errorf("%s: %s %q, want %s %q", c.name, got, servers, c.want, c.servers)
		}
	}
}

func TestHostToolsMounts(t *testing.T) {
	home := t.TempDir()
	for _, d := range []string{".cargo/bin", ".cargo/registry", ".rustup/toolchains", "go/bin", "go/pkg/mod", ".cache/go-build", ".cache/uv", ".npm", ".local/bin", "bin"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	uv := filepath.Join(home, ".local/bin/swarm-test-uvlike") // a name no host has
	_ = os.WriteFile(uv, []byte("#!/bin/sh\n"), 0o755)
	// A symlinked binary is mounted from its real file.
	realTool := filepath.Join(home, "bin", "tool-1.2")
	_ = os.WriteFile(realTool, []byte("#!/bin/sh\n"), 0o755)
	_ = os.Symlink(realTool, filepath.Join(home, "bin", "tool"))

	m := HostTools{Toolchains: true, Caches: true, AllowBinaries: []string{"swarm-test-uvlike", "tool", "sh", "../evil", "absent"}}.
		mounts(home, filepath.Join(home, "bin")+":/usr/bin")
	got := map[string]Bind{}
	for _, b := range m.Binds {
		got[b.Target] = b
	}
	for target, src := range map[string]string{
		"/opt/toolchains/cargo-bin":          filepath.Join(home, ".cargo/bin"),
		"/opt/toolchains/rustup":             filepath.Join(home, ".rustup"),
		"/opt/toolchains/go-bin":             filepath.Join(home, "go/bin"),
		"/opt/allowed-bin/swarm-test-uvlike": uv, // found through ~/.local/bin, which is not on PATH
		"/opt/allowed-bin/tool":              realTool,
	} {
		if b, ok := got[target]; !ok || b.Source != src || b.Writable {
			t.Errorf("%s: %+v, want read-only from %s", target, b, src)
		}
	}
	// The caches are shared read-write.
	for target, src := range map[string]string{
		"/opt/caches/gomod":          filepath.Join(home, "go/pkg/mod"),
		"/opt/caches/gobuild":        filepath.Join(home, ".cache/go-build"),
		"/opt/caches/cargo/registry": filepath.Join(home, ".cargo/registry"),
		"/opt/caches/uv":             filepath.Join(home, ".cache/uv"),
		"/opt/caches/npm":            filepath.Join(home, ".npm"),
	} {
		if b, ok := got[target]; !ok || b.Source != src || !b.Writable {
			t.Errorf("%s: %+v, want read-write from %s", target, b, src)
		}
	}
	// Absent on the host: ~/.cargo/git and ~/.cache/pip.
	for _, target := range []string{"/opt/allowed-bin/sh", "/opt/allowed-bin/../evil", "/opt/allowed-bin/absent", "/opt/caches/cargo/git", "/opt/caches/pip"} {
		if _, ok := got[target]; ok {
			t.Errorf("unexpected mount %s", target)
		}
	}
	for k, v := range map[string]string{
		"RUSTUP_HOME": "/opt/toolchains/rustup", "GOMODCACHE": "/opt/caches/gomod", "GOCACHE": "/opt/caches/gobuild",
		"CARGO_HOME": "/opt/caches/cargo", "UV_CACHE_DIR": "/opt/caches/uv", "UV_LINK_MODE": "copy",
		"npm_config_cache": "/opt/caches/npm", "PIP_CACHE_DIR": "",
	} {
		if m.Env[k] != v {
			t.Errorf("%s = %q, want %q", k, m.Env[k], v)
		}
	}
	for _, p := range []string{"/opt/toolchains/cargo-bin", "/opt/toolchains/go-bin", "/opt/allowed-bin"} {
		if !slices.Contains(m.PathDirs, p) {
			t.Errorf("PATH lacks %s: %q", p, m.PathDirs)
		}
	}

	if none := (HostTools{}).mounts(home, "/usr/bin"); len(none.Binds) != 0 || len(none.PathDirs) != 0 || none.Env != nil {
		t.Errorf("nothing offered, got %+v", none)
	}

	s := Sandbox{Env: map[string]string{"UV_CACHE_DIR": "/mine"}}
	m.Apply(&s)
	if s.Env["UV_CACHE_DIR"] != "/mine" || s.Env["GOMODCACHE"] != "/opt/caches/gomod" || len(s.Binds) != len(m.Binds) {
		t.Errorf("Apply: %+v", s)
	}
}

func TestSandboxArgvLoopbackPorts(t *testing.T) {
	h := hostInfo{bwrap: "/usr/bin/bwrap", pasta: "/usr/bin/pasta", uid: 1000, gid: 1000, root: fakeRoot(t)}
	argv, err := (Sandbox{LoopbackPorts: []int{11434, 8008, 8008}, Argv: []string{"true"}}).argv(h)
	if err != nil {
		t.Fatal(err)
	}
	if i := index(argv, "-T", "8008,11434"); i < 0 {
		t.Fatalf("want -T 8008,11434 in pasta args: %q", argv[:18])
	}
	if index(argv, "-T", "none") >= 0 {
		t.Fatalf("unexpected -T none when LoopbackPorts set: %q", argv[:18])
	}
	if _, err := (Sandbox{LoopbackPorts: []int{0}, Argv: []string{"true"}}).argv(h); err == nil {
		t.Error("port 0 accepted")
	}
	if _, err := (Sandbox{LoopbackPorts: []int{70000}, Argv: []string{"true"}}).argv(h); err == nil {
		t.Error("port 70000 accepted")
	}
}

func TestSandboxCommandProcessGroupPolicy(t *testing.T) {
	lookOrSkip(t, "bwrap", "pasta")
	for _, tc := range []struct {
		name     string
		sb       Sandbox
		wantPGID bool
	}{
		{"online pasta", Sandbox{Argv: []string{"true"}}, true},
		{"offline bwrap", Sandbox{Offline: true, Argv: []string{"true"}}, false},
		{"hostnet interactive", Sandbox{HostNet: true, Argv: []string{"true"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := tc.sb.Command(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pdeathsig == 0 {
				t.Fatalf("missing Pdeathsig: %+v", cmd.SysProcAttr)
			}
			if cmd.SysProcAttr.Setpgid != tc.wantPGID {
				t.Errorf("Setpgid = %v, want %v", cmd.SysProcAttr.Setpgid, tc.wantPGID)
			}
			if cmd.Cancel == nil {
				t.Error("Cancel is nil, want cancellation hook")
			}
		})
	}
	if err := KillProcessGroup(0, syscall.SIGKILL); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("KillProcessGroup(0) = %v, want os.ErrProcessDone", err)
	}
}

func TestHostToolsROMounts(t *testing.T) {
	home := t.TempDir()
	cacheDir := filepath.Join(home, ".cache", "tools")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	toolFile := filepath.Join(home, "pinned-bin")
	if err := os.WriteFile(toolFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	m := HostTools{
		ROMounts: []string{
			"~/.cache/tools",
			toolFile + ":/opt/pinned-bin",
			"~/does-not-exist",
			"/definitely/missing/path:/opt/missing",
			"relative/bad",
		},
	}.mounts(home, "/usr/bin")

	got := map[string]Bind{}
	for _, b := range m.Binds {
		got[b.Target] = b
	}
	if len(got) != 2 {
		t.Fatalf("got %d mounts, want 2: %+v", len(got), got)
	}
	if b, ok := got[cacheDir]; !ok || b.Source != cacheDir || b.Writable {
		t.Errorf("cache dir mount = %+v, want read-only %s -> %s", b, cacheDir, cacheDir)
	}
	if b, ok := got["/opt/pinned-bin"]; !ok || b.Source != toolFile || b.Writable {
		t.Errorf("file mount = %+v, want read-only %s -> /opt/pinned-bin", b, toolFile)
	}
}
