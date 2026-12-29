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
	Level   Level
	Name    string
	Detail  string
	Package string // Linux package that provides a missing executable, if known
}

// minGit is the first git with `merge-tree --write-tree --merge-base`.
var minGit = [2]int{2, 40}

// CheckClient checks prerequisites for creating and applying Git snapshots.
// A client sending work to a remote server needs no local worker sandbox.
func CheckClient(ctx context.Context) []Finding {
	if goruntime.GOOS != "linux" {
		return []Finding{{Level: LevelFail, Name: "os", Detail: "Linux required (detected " + goruntime.GOOS + ")"}}
	}
	out := []Finding{{Level: LevelOK, Name: "os", Detail: "Linux"}}
	return append(out, checkGit(ctx))
}

// CheckHost reports whether this machine can run workers.
func CheckHost(ctx context.Context) []Finding {
	out := CheckClient(ctx)
	if goruntime.GOOS != "linux" {
		return out
	}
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
		return Finding{Level: LevelFail, Name: "git", Detail: "missing (install package: git)", Package: "git"}
	}
	raw, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return Finding{Level: LevelFail, Name: "git", Detail: "git --version failed: " + err.Error()}
	}
	v, ok := parseGitVersion(string(raw))
	if !ok {
		return Finding{Level: LevelWarn, Name: "git", Detail: "could not parse " + strings.TrimSpace(string(raw))}
	}
	if slices.Compare(v[:], minGit[:]) < 0 {
		return Finding{Level: LevelFail, Name: "git", Detail: fmt.Sprintf("%d.%d found; %d.%d or newer is needed for merge-tree --merge-base", v[0], v[1], minGit[0], minGit[1])}
	}
	return Finding{Level: LevelOK, Name: "git", Detail: fmt.Sprintf("%s (%d.%d)", path, v[0], v[1])}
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
		return []Finding{{Level: LevelFail, Name: "systemd", Detail: "systemd-run missing"}}
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return []Finding{{Level: LevelFail, Name: "systemd", Detail: "systemctl missing"}}
	}
	if out, err := probe(ctx, 5*time.Second, "systemctl", "--user", "show", "--property=Version", "--value"); err != nil {
		return []Finding{{Level: LevelFail, Name: "systemd", Detail: "systemd --user manager unreachable. Check `systemctl --user status` in a normal login session: " + lastLine(out, err)}}
	}
	out := []Finding{{Level: LevelOK, Name: "systemd", Detail: "user manager reachable"}}
	raw, err := linger(ctx)
	switch raw {
	case "yes":
		out = append(out, Finding{Level: LevelOK, Name: "linger", Detail: "enabled (workers survive logout)"})
	case "no":
		name := strconv.Itoa(os.Getuid())
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
		what := "disabled"
		if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
			what = "SSH session with linger disabled"
		}
		out = append(out, Finding{Level: LevelWarn, Name: "linger", Detail: what + ": workers stop when you log out (enable with: sudo loginctl enable-linger " + name + ")"})
	default:
		if err == nil {
			err = fmt.Errorf("unexpected answer %q", raw)
		}
		out = append(out, Finding{Level: LevelWarn, Name: "linger", Detail: "could not ask loginctl: " + err.Error()})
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
		return []Finding{{Level: LevelFail, Name: "cgroup-v2", Detail: "unified hierarchy not found at " + cgroupMount}}
	}
	out := []Finding{{Level: LevelOK, Name: "cgroup-v2", Detail: "unified hierarchy (" + strings.TrimSpace(string(root)) + ")"}}
	uid := strconv.Itoa(os.Getuid())
	data, err := os.ReadFile(cgroupMount + "/user.slice/user-" + uid + ".slice/user@" + uid + ".service/cgroup.controllers")
	if err != nil {
		if systemdOK {
			out = append(out, Finding{Level: LevelWarn, Name: "cgroup-v2", Detail: "could not read the user manager's delegated controllers"})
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
		out = append(out, Finding{Level: LevelFail, Name: "cgroup-v2", Detail: strings.Join(missing, ", ") + " controller not delegated to the user manager: ask the administrator to delegate memory and pids to user@.service"})
	}
	if !slices.Contains(have, "cpu") {
		out = append(out, Finding{Level: LevelWarn, Name: "cgroup-v2", Detail: "cpu controller not delegated to the user manager: CPU caps are not enforced"})
	}
	return out
}

func checkDNS() Finding {
	path, servers := effectiveResolvConf()
	if path == "" {
		return Finding{Level: LevelWarn, Name: "dns", Detail: "/etc/resolv.conf missing or a dangling symlink"}
	}
	if len(nonLoopback(servers)) == 0 {
		return Finding{Level: LevelWarn, Name: "dns", Detail: path + " lists only loopback nameservers, which workers cannot reach"}
	}
	return Finding{Level: LevelOK, Name: "dns", Detail: path + " (" + strings.Join(servers[:min(2, len(servers))], ", ") + ")"}
}

// checkSandbox runs real probes: bwrap alone, then the full online sandbox
// through pasta, which is what a worker gets.
func checkSandbox(ctx context.Context) []Finding {
	bwrap, _ := lookBwrap()
	pasta, _ := exec.LookPath("pasta")
	return probeSandbox(ctx, bwrap, pasta)
}

func probeSandbox(ctx context.Context, bwrap, pasta string) []Finding {
	var out []Finding
	if bwrap == "" {
		out = append(out, Finding{Level: LevelFail, Name: "bwrap", Detail: "missing (install package: bubblewrap)", Package: "bubblewrap"})
	} else {
		args := []string{"--unshare-user", "--unshare-pid", "--die-with-parent"}
		args = append(args, systemBinds("/")...)
		args = append(args, "--tmpfs", "/run")
		args = append(args, runStoreBinds("/")...)
		args = append(args, "--proc", "/proc", "--dev", "/dev", "--", "/bin/sh", "-c", "echo ok")
		if res, err := probe(ctx, 10*time.Second, bwrap, args...); err != nil || !saidOK(res) {
			out = append(out, Finding{Level: LevelFail, Name: "bwrap", Detail: "user namespace probe failed: " + lastLine(res, err) + userNSHint(res)})
		} else {
			out = append(out, Finding{Level: LevelOK, Name: "bwrap", Detail: bwrap + " (unprivileged user namespaces work)"})
		}
	}
	if pasta == "" {
		return append(out, Finding{Level: LevelFail, Name: "pasta", Detail: "missing: required for worker networking (install package: passt)", Package: "passt"})
	}
	if bwrap == "" {
		return append(out, Finding{Level: LevelWarn, Name: "pasta", Detail: "network probe deferred until bubblewrap is installed"})
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd, err := Sandbox{Argv: []string{"/bin/sh", "-c", "echo ok"}}.Command(pctx)
	if err != nil {
		return append(out, Finding{Level: LevelFail, Name: "pasta", Detail: err.Error()})
	}
	if res, err := runProbeCmd(cmd); err != nil || !saidOK(res) {
		return append(out, Finding{Level: LevelFail, Name: "pasta", Detail: "sandbox probe failed: " + lastLine(res, err) + userNSHint(res)})
	}
	return append(out, Finding{Level: LevelOK, Name: "pasta", Detail: pasta + " (private network namespace works)"})
}

// userNSHint explains the usual cause of a refused user namespace.
func userNSHint(output string) string {
	low := strings.ToLower(output)
	restricted, _ := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns")
	if strings.TrimSpace(string(restricted)) == "1" || strings.Contains(low, "operation not permitted") ||
		strings.Contains(low, "permission denied") || strings.Contains(low, "uid map") {
		return ". Check user namespace permissions. On Ubuntu 24.04+ use scoped AppArmor profiles " +
			"granting `userns` to bwrap, pasta and pasta.avx2. See https://github.com/vitarb/swarm/blob/master/docs/install.md#ubuntu-apparmor"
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
