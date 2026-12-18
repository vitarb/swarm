package runtime

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Level grades a host check.
type Level string

const (
	LevelOK   Level = "ok"
	LevelWarn Level = "warn"
	LevelFail Level = "fail"
)

// Finding is the result of one host check.
type Finding struct {
	Level  Level
	Name   string
	Detail string
}

// minGit is the first git with `merge-tree --write-tree --merge-base`.
var minGit = [2]int{2, 40}

// CheckHost reports whether this machine can run workers.
func CheckHost(ctx context.Context) []Finding {
	if goruntime.GOOS != "linux" {
		return []Finding{{LevelFail, "os", "Linux required (detected " + goruntime.GOOS + ")"}}
	}
	out := []Finding{{LevelOK, "os", "Linux"}}
	out = append(out, checkGit(ctx))
	sd := checkSystemd(ctx)
	out = append(out, sd...)
	out = append(out, checkCgroups(sd[0].Level == LevelOK)...)
	out = append(out, checkDNS())
	out = append(out, checkSandbox(ctx)...)
	return out
}

func checkGit(ctx context.Context) Finding {
	path, err := exec.LookPath("git")
	if err != nil {
		return Finding{LevelFail, "git", "missing (install package: git)"}
	}
	raw, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return Finding{LevelFail, "git", "git --version failed: " + err.Error()}
	}
	v, ok := parseGitVersion(string(raw))
	if !ok {
		return Finding{LevelWarn, "git", "could not parse " + strings.TrimSpace(string(raw))}
	}
	if slices.Compare(v[:], minGit[:]) < 0 {
		return Finding{LevelFail, "git", fmt.Sprintf("%d.%d found; %d.%d or newer is needed for merge-tree --merge-base", v[0], v[1], minGit[0], minGit[1])}
	}
	return Finding{LevelOK, "git", fmt.Sprintf("%s (%d.%d)", path, v[0], v[1])}
}

// parseGitVersion reads "git version 2.43.0" and vendor variants such as
// "git version 2.39.3 (Apple Git-145)".
func parseGitVersion(s string) ([2]int, bool) {
	f := strings.Fields(s)
	if len(f) < 3 {
		return [2]int{}, false
	}
	parts := strings.SplitN(f[2], ".", 3)
	if len(parts) < 2 {
		return [2]int{}, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return [2]int{major, minor}, err1 == nil && err2 == nil
}

// checkSystemd: the first finding is always "systemd".
func checkSystemd(ctx context.Context) []Finding {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return []Finding{{LevelFail, "systemd", "systemd-run missing"}}
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return []Finding{{LevelFail, "systemd", "systemctl missing"}}
	}
	if out, err := probe(ctx, 5*time.Second, "systemctl", "--user", "show-environment"); err != nil {
		return []Finding{{LevelFail, "systemd", "systemd --user manager unreachable (check XDG_RUNTIME_DIR / logind): " + lastLine(out, err)}}
	}
	out := []Finding{{LevelOK, "systemd", "user manager reachable"}}
	raw, err := linger(ctx)
	switch raw {
	case "yes":
		out = append(out, Finding{LevelOK, "linger", "enabled (workers survive logout)"})
	case "no":
		name := strconv.Itoa(os.Getuid())
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
		what := "disabled"
		if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
			what = "SSH session with linger disabled"
		}
		out = append(out, Finding{LevelWarn, "linger", what + ": workers stop when you log out (enable with: sudo loginctl enable-linger " + name + ")"})
	default:
		if err == nil {
			err = fmt.Errorf("unexpected answer %q", raw)
		}
		out = append(out, Finding{LevelWarn, "linger", "could not ask loginctl: " + err.Error()})
	}
	return out
}

// linger is loginctl's answer to whether this user's services outlive the
// last login session: "yes", "no", or whatever it said.
func linger(ctx context.Context) (string, error) {
	raw, err := probe(ctx, 3*time.Second, "loginctl", "show-user", strconv.Itoa(os.Getuid()), "--property=Linger", "--value")
	return strings.TrimSpace(raw), err
}

// LingerOff reports whether systemd is known to stop this user's services
// when they log out.
func LingerOff(ctx context.Context) bool {
	raw, _ := linger(ctx)
	return raw == "no"
}

func checkCgroups(systemdOK bool) []Finding {
	root, err := os.ReadFile(cgroupMount + "/cgroup.controllers")
	if err != nil {
		return []Finding{{LevelFail, "cgroup-v2", "unified hierarchy not found at " + cgroupMount}}
	}
	out := []Finding{{LevelOK, "cgroup-v2", "unified hierarchy (" + strings.TrimSpace(string(root)) + ")"}}
	uid := strconv.Itoa(os.Getuid())
	data, err := os.ReadFile(cgroupMount + "/user.slice/user-" + uid + ".slice/user@" + uid + ".service/cgroup.controllers")
	if err != nil {
		if systemdOK {
			out = append(out, Finding{LevelWarn, "cgroup-v2", "could not read the user manager's delegated controllers"})
		}
		return out
	}
	have := strings.Fields(string(data))
	var missing []string
	for _, c := range []string{"memory", "pids"} {
		if !slices.Contains(have, c) {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		out = append(out, Finding{LevelFail, "cgroup-v2", strings.Join(missing, ", ") + " controller not delegated to the user manager: caps would not be enforced"})
	}
	if !slices.Contains(have, "cpu") {
		out = append(out, Finding{LevelWarn, "cgroup-v2", "cpu controller not delegated to the user manager: CPU caps are not enforced"})
	}
	return out
}

func checkDNS() Finding {
	path, servers := effectiveResolvConf()
	if path == "" {
		return Finding{LevelWarn, "dns", "/etc/resolv.conf missing or a dangling symlink"}
	}
	if len(nonLoopback(servers)) == 0 {
		return Finding{LevelWarn, "dns", path + " lists only loopback nameservers, which workers cannot reach"}
	}
	return Finding{LevelOK, "dns", path + " (" + strings.Join(servers[:min(2, len(servers))], ", ") + ")"}
}

// checkSandbox runs real probes: bwrap alone, then the full online sandbox
// through pasta, which is what a worker gets.
func checkSandbox(ctx context.Context) []Finding {
	bwrap, err := lookBwrap()
	if err != nil {
		return []Finding{{LevelFail, "bwrap", "missing (install package: bubblewrap)"}}
	}
	var out []Finding
	args := []string{"--unshare-user", "--unshare-pid", "--die-with-parent"}
	args = append(args, systemBinds("/")...)
	args = append(args, "--tmpfs", "/run")
	args = append(args, runStoreBinds("/")...)
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--", "/bin/sh", "-c", "echo ok")
	if res, err := probe(ctx, 10*time.Second, bwrap, args...); err != nil || !saidOK(res) {
		out = append(out, Finding{LevelFail, "bwrap", "user namespace probe failed: " + lastLine(res, err) + userNSHint(res)})
	} else {
		out = append(out, Finding{LevelOK, "bwrap", bwrap + " (unprivileged user namespaces work)"})
	}

	pasta, err := exec.LookPath("pasta")
	if err != nil {
		return append(out, Finding{LevelFail, "pasta", "missing: required for worker networking (install package: passt)"})
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd, err := Sandbox{Argv: []string{"/bin/sh", "-c", "echo ok"}}.Command(pctx)
	if err != nil {
		return append(out, Finding{LevelFail, "pasta", err.Error()})
	}
	if res, err := runProbeCmd(cmd); err != nil || !saidOK(res) {
		return append(out, Finding{LevelFail, "pasta", "sandbox probe failed: " + lastLine(res, err) + userNSHint(res)})
	}
	return append(out, Finding{LevelOK, "pasta", pasta + " (private network namespace works)"})
}

// userNSHint explains the usual cause of a refused user namespace.
func userNSHint(output string) string {
	low := strings.ToLower(output)
	restricted, _ := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns")
	if strings.TrimSpace(string(restricted)) == "1" || strings.Contains(low, "operation not permitted") ||
		strings.Contains(low, "permission denied") || strings.Contains(low, "uid map") {
		return " — on Ubuntu 24.04+ AppArmor restricts unprivileged user namespaces: add an AppArmor profile " +
			"granting `userns` to /usr/bin/bwrap and /usr/bin/pasta (or set kernel.apparmor_restrict_unprivileged_userns=0)"
	}
	return ""
}

func probe(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return runProbeCmd(exec.CommandContext(pctx, name, args...))
}

// runProbeCmd runs a prepared command and returns stdout and stderr together,
// preserving SysProcAttr and any process-group Cancel handler.
func runProbeCmd(cmd *exec.Cmd) (string, error) {
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return buf.String(), err
}

// saidOK: the probe's last line is "ok"; a warning before it is not a failure.
func saidOK(out string) bool {
	return strings.HasSuffix("\n"+strings.TrimSpace(out), "\nok")
}

func lastLine(out string, err error) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if l := strings.TrimSpace(lines[len(lines)-1]); l != "" {
		return l
	}
	if err != nil {
		return err.Error()
	}
	return "unexpected output"
}
