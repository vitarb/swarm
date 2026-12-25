package harness

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// agyEnv is a fake host with the agy binary and, optionally, an enrollment.
func agyEnv(t *testing.T, enrolled bool) (*testEnv, agyPaths) {
	e := newTestEnv(t)
	elf(t, filepath.Join(e.bin, "agy"))
	p := agyPathsFor(e.getenv)
	if !strings.HasPrefix(p.state, e.vars["XDG_STATE_HOME"]) || !strings.HasPrefix(p.runtime, e.vars["XDG_RUNTIME_DIR"]) {
		t.Fatalf("AgY paths escape the fake environment: %+v", p)
	}
	if enrolled {
		writeFile(t, p.enrolled(), "", 0o600)
	}
	return e, p
}

// liveService simulates a running auth service: ready marker plus a
// listening bus socket.
func liveService(t *testing.T, p agyPaths) {
	t.Helper()
	l, err := fakeService(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
}

func fakeService(p agyPaths) (net.Listener, error) {
	if err := os.MkdirAll(p.runtime, 0o700); err != nil {
		return nil, err
	}
	l, err := net.Listen("unix", p.bus())
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return l, os.WriteFile(p.ready(), nil, 0o600)
}

func TestAgyPaths(t *testing.T) {
	p := agyPathsFor(func(k string) string {
		return map[string]string{"HOME": "/h", "XDG_RUNTIME_DIR": "/run/user/1"}[k]
	})
	if p.state != "/h/.local/state/swarm/auth/agy" || p.bus() != "/run/user/1/swarm-agy/bus" || p.ready() != "/run/user/1/swarm-agy/ready" {
		t.Errorf("paths = %+v", p)
	}
}

func TestAgyProbe(t *testing.T) {
	e, _ := agyEnv(t, false)
	if st := (agy{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); !st.Installed || st.Ready || !strings.Contains(st.Detail, "swarm login agy") {
		t.Errorf("not enrolled: %+v", st)
	}
	e, _ = agyEnv(t, true)
	if st := (agy{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv}); !st.Installed || !st.Ready {
		t.Errorf("enrolled: %+v", st)
	}
	if st := (agy{}).Probe(context.Background(), ProbeOptions{Getenv: newTestEnv(t).getenv}); st.Installed {
		t.Errorf("not installed: %+v", st)
	}
}

func TestAgyProbeVersion(t *testing.T) {
	e := newTestEnv(t)
	writeFile(t, filepath.Join(e.bin, "agy"), "#!/bin/sh\necho 1.5.27\n", 0o755)
	writeFile(t, agyPathsFor(e.getenv).enrolled(), "", 0o600)

	st := (agy{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
	if !st.Installed || !st.Ready || st.Version != "1.5.27" {
		t.Fatalf("probe = %+v, want installed ready version 1.5.27", st)
	}
	// Replacing the binary changes its size/mtime and invalidates the cache.
	writeFile(t, filepath.Join(e.bin, "agy"), "#!/bin/sh\necho 1.6.0-next\n", 0o755)
	st = (agy{}).Probe(context.Background(), ProbeOptions{Getenv: e.getenv})
	if st.Version != "1.6.0-next" {
		t.Fatalf("after binary update version = %q, want 1.6.0-next", st.Version)
	}
}

func TestAgyPrepareNotEnrolled(t *testing.T) {
	e, _ := agyEnv(t, false)
	_, err := agy{}.Prepare(context.Background(), e.request("", "", time.Hour))
	mustErr(t, err, "run `swarm login agy`")
}

func TestAgyPrepareReusesLiveService(t *testing.T) {
	e, p := agyEnv(t, true)
	liveService(t, p)
	// No systemctl or systemd-run on PATH: reaching them would fail the test.
	r := e.request("gemini-fake", "high", time.Hour)
	writeFile(t, r.Prompt, "line one\n<b>& \"quoted\"\n", 0o600)
	plan, err := agy{}.Prepare(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	a := plan.Argv
	if a[0] != "/opt/swarm-agy/agy" || after(a, "--model") != "gemini-fake" || after(a, "--effort") != "high" ||
		after(a, "--input-format") != "stream-json" || after(a, "--output-format") != "stream-json" ||
		after(a, "--mode") != "accept-edits" || after(a, "--log-file") != "/dev/null" || !has(a, "--disable-slash-commands") {
		t.Errorf("argv = %q", a)
	}
	if plan.Env["DBUS_SESSION_BUS_ADDRESS"] != "unix:path=/run/swarm-agy/bus" {
		t.Errorf("env = %v", plan.Env)
	}
	wantBinds := []Bind{{Source: filepath.Join(e.bin, "agy"), Target: "/opt/swarm-agy/agy"}, {Source: p.bus(), Target: "/run/swarm-agy/bus"}}
	if len(plan.Binds) != 2 || plan.Binds[0] != wantBinds[0] || plan.Binds[1] != wantBinds[1] {
		t.Errorf("binds = %v", plan.Binds)
	}
	if plan.Stdin != filepath.Join(r.Dir, "agy-stdin.jsonl") || plan.Timeout != time.Hour || len(plan.Secrets) != 0 {
		t.Errorf("stdin %q timeout %s secrets %q", plan.Stdin, plan.Timeout, plan.Secrets)
	}
	hooksData, err := os.ReadFile(filepath.Join(r.Home, ".gemini", "config", "hooks.json"))
	if err != nil {
		t.Fatalf("missing staged worker hooks.json: %v", err)
	}
	if !strings.Contains(string(hooksData), "/opt/swarm/bin/swarm _worker-hook agy pre-invocation") || !strings.Contains(string(hooksData), "PreInvocation") {
		t.Fatalf("unexpected worker hooks.json:\n%s", hooksData)
	}
	b, err := os.ReadFile(plan.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), "\n") != 1 || !strings.HasSuffix(string(b), "\n") {
		t.Errorf("stdin is not one line: %q", b)
	}
	var line struct {
		Event   string
		Message struct{ Content string }
	}
	if err := json.Unmarshal(b, &line); err != nil || line.Event != "user" || line.Message.Content != "line one\n<b>& \"quoted\"\n" {
		t.Errorf("stdin line = %q (%v)", b, err)
	}

	var settings struct {
		UseG1Credits          bool
		EnableTerminalSandbox bool
		ToolPermission        string
		Permissions           struct{ Allow, Deny []string }
	}
	if err := json.Unmarshal([]byte(after(a, "--settings")), &settings); err != nil {
		t.Fatal(err)
	}
	if settings.UseG1Credits || settings.EnableTerminalSandbox || settings.ToolPermission != "always-proceed" {
		t.Errorf("settings = %+v", settings)
	}
	for _, rule := range []string{"read_file(/inputs)", "grep_search(/inbox)", "write_file(/publish)", "command(*)"} {
		if !has(settings.Permissions.Allow, rule) {
			t.Errorf("allow lacks %s: %q", rule, settings.Permissions.Allow)
		}
	}
	if strings.Join(settings.Permissions.Deny, ",") != "mcp(*)" {
		t.Errorf("deny = %q", settings.Permissions.Deny)
	}

	r.Model, r.Effort = "", ""
	r.ReadPaths = []string{"/opt/toolchain", "/workspace/.venv"}
	bare, err := agy{}.Prepare(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if has(bare.Argv, "--model") || has(bare.Argv, "--effort") {
		t.Errorf("empty model/effort still passed: %q", bare.Argv)
	}
	if err := json.Unmarshal([]byte(after(bare.Argv, "--settings")), &settings); err != nil {
		t.Fatal(err)
	}
	if !has(settings.Permissions.Allow, "read_file(/opt/toolchain)") || has(settings.Permissions.Allow, "read_file(/workspace/.venv)") {
		t.Errorf("allow = %q", settings.Permissions.Allow)
	}
}

func TestAgyServiceNotReady(t *testing.T) {
	t.Run("stale marker without a listener", func(t *testing.T) {
		_, p := agyEnv(t, true)
		writeFile(t, p.ready(), "", 0o600)
		if p.serviceReady() {
			t.Error("a marker without a live socket counted as ready")
		}
	})
	t.Run("host tools missing", func(t *testing.T) {
		e, _ := agyEnv(t, true)
		_, err := agy{}.Prepare(context.Background(), e.request("", "", time.Hour))
		mustErr(t, err, "dbus-daemon", "gnome-keyring-daemon", "systemd-run")
	})
}

// TestAgyServiceStart runs the start path against stub systemctl and
// systemd-run on a fake PATH; the "service" comes up when the test sees the
// stub was called.
func TestAgyServiceStart(t *testing.T) {
	e, p := agyEnv(t, true)
	for _, tool := range []string{"dbus-daemon", "gnome-keyring-daemon", "gdbus", "systemd-creds"} {
		writeFile(t, filepath.Join(e.bin, tool), "#!/bin/sh\nexit 99\n", 0o755)
	}
	record := filepath.Join(t.TempDir(), "systemd-run.args")
	writeFile(t, filepath.Join(e.bin, "systemctl"), "#!/bin/sh\nexit 3\n", 0o755) // inactive
	writeFile(t, filepath.Join(e.bin, "systemd-run"), "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > "+record+"\n", 0o755)
	agyServeCommand = func() (string, error) { return "/fake/swarm", nil }
	defer func() { agyServeCommand = func() (string, error) { return os.Executable() } }()

	// The "unit" comes up once systemd-run was called.
	started := make(chan net.Listener, 1)
	go func() {
		defer close(started)
		for range 200 {
			if _, err := os.Stat(record); err == nil {
				time.Sleep(50 * time.Millisecond) // let the stub finish writing
				if l, err := fakeService(p); err == nil {
					started <- l
				}
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	defer func() {
		if l, ok := <-started; ok {
			l.Close()
		}
	}()
	if err := ensureAgyService(context.Background(), e.getenv); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(b)), "\n")
	for _, want := range []string{"--user", "--unit=swarm-agy-auth.service", "--collect", "--property=Type=exec",
		"--property=RuntimeDirectory=swarm-agy", "--property=MemoryMax=128M", "--property=TasksMax=32", "--setenv=GOMAXPROCS=2",
		"--setenv=XDG_STATE_HOME=" + e.vars["XDG_STATE_HOME"], "--setenv=XDG_RUNTIME_DIR=" + e.vars["XDG_RUNTIME_DIR"],
		"--setenv=PATH=" + e.vars["PATH"]} {
		if !has(args, want) {
			t.Errorf("systemd-run args lack %s: %q", want, args)
		}
	}
	if args[len(args)-2] != "/fake/swarm" || args[len(args)-1] != "_agy-serve" {
		t.Errorf("command = %q", args[len(args)-2:])
	}
	for _, a := range args {
		if strings.Contains(a, "NoNewPrivileges") || strings.Contains(a, "RestrictAddressFamilies") || strings.Contains(a, "PrivateTmp") {
			t.Errorf("hardening property kept: %s", a)
		}
	}
	if _, err := os.Stat(filepath.Join(p.state, "start.lock")); err != nil {
		t.Errorf("start lock not in the shared place: %v", err)
	}
}

func TestAgyBusConfig(t *testing.T) {
	conf := agyBusConfig("unix:path=/run/user/1/swarm-agy/bus&<x>")
	var parsed struct {
		Type   string `xml:"type"`
		Listen string `xml:"listen"`
		Auth   string `xml:"auth"`
		Policy struct {
			Context string `xml:"context,attr"`
			Allow   []struct {
				Own             string `xml:"own,attr"`
				SendDestination string `xml:"send_destination,attr"`
			} `xml:"allow"`
		} `xml:"policy"`
	}
	if err := xml.Unmarshal([]byte(conf), &parsed); err != nil {
		t.Fatalf("bus config is not XML: %v\n%s", err, conf)
	}
	if parsed.Type != "session" || parsed.Listen != "unix:path=/run/user/1/swarm-agy/bus&<x>" || parsed.Auth != "EXTERNAL" || parsed.Policy.Context != "default" {
		t.Errorf("parsed = %+v", parsed)
	}
	owns := []string{}
	for _, a := range parsed.Policy.Allow {
		if a.Own != "" {
			owns = append(owns, a.Own)
		}
	}
	if strings.Join(owns, ",") != "org.freedesktop.secrets" {
		t.Errorf("ownable names = %q", owns)
	}
}

func TestAgySingleTurn(t *testing.T) {
	e, p := agyEnv(t, true)
	r := e.request("gemini-fake", "", time.Minute)
	r.SingleTurn = true
	if _, err := (agy{}).Prepare(t.Context(), r); err == nil {
		t.Fatal("expected missing login service")
	}
	liveService(t, p)
	plan, err := agy{}.Prepare(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Permissions struct{ Allow, Deny []string }
	}
	if err := json.Unmarshal([]byte(after(plan.Argv, "--settings")), &settings); err != nil {
		t.Fatal(err)
	}
	if !has(plan.Argv, "--no-server") || len(settings.Permissions.Allow) != 0 || !has(settings.Permissions.Deny, "invoke_subagent(*)") || !has(settings.Permissions.Deny, "command(*)") {
		t.Fatalf("unexpected turn settings %q", plan.Argv)
	}
	if isFile(filepath.Join(r.Home, ".gemini", "config", "hooks.json")) {
		t.Fatal("unexpected context hooks")
	}
}
