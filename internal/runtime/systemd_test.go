package runtime

import (
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

func TestUnitName(t *testing.T) {
	name := UnitName("ab12", "r-261208-101500-x7k2-3")
	if name != "swarm-ab12-r-261208-101500-x7k2-3.service" {
		t.Fatalf("UnitName = %q", name)
	}
}

func TestCheckUnit(t *testing.T) {
	good := Unit{Name: "swarm-t-a1.service", Argv: []string{"/bin/true"}, Env: []string{"A=b=c", "E="}}
	if err := checkUnit(good); err != nil {
		t.Fatal(err)
	}
	for _, u := range []Unit{
		{Name: "swarm-t-a1", Argv: []string{"x"}},
		{Name: "swarm t.service", Argv: []string{"x"}},
		{Name: "swarm-t/a.service", Argv: []string{"x"}},
		{Name: "swarm-t-a1.service"},
		{Name: "swarm-t-a1.service", Argv: []string{"x"}, Env: []string{"NOEQUALS"}},
		{Name: "swarm-t-a1.service", Argv: []string{"x"}, Env: []string{"=v"}},
	} {
		if checkUnit(u) == nil {
			t.Errorf("checkUnit(%+v) accepted", u)
		}
	}
}

func TestSystemdRunArgs(t *testing.T) {
	u := Unit{
		Name:      "swarm-t-a1.service",
		Argv:      []string{"/opt/swarm", "_supervise", "/state/a1", "cost $5 at 100%"},
		StopPost:  []string{"/opt/swarm", "_finish", "/state/with space/a1", `q"uote`, `back\slash`, "50%", "$HOME", "tab\there", ";"},
		Env:       []string{"SWARM_X=1"},
		Resources: model.Resources{CPU: 1.5, MemoryMiB: 2048, PIDs: 256, TimeoutSeconds: 3600},
	}
	got := systemdRunArgs(u, "/usr/bin:/bin")
	want := []string{
		"--user", "--collect", "--quiet", "--service-type=exec", "--unit", "swarm-t-a1.service",
		"--setenv=PATH=/usr/bin:/bin", "--setenv=SWARM_X=1",
		"--property", "CPUQuota=150%",
		"--property", "MemoryMax=2048M",
		"--property", "MemorySwapMax=0",
		"--property", "TasksMax=256",
		"--property", "RuntimeMaxSec=3600",
		"--property", "KillMode=control-group",
		"--property", "TimeoutStopSec=10s",
		"--property", `ExecStopPost=:"/opt/swarm" "_finish" "/state/with space/a1" "q\"uote" "back\\slash" "50%" "$HOME" "tab\there" ";"`,
		"--", "/opt/swarm", "_supervise", "/state/a1", "cost $$5 at 100%",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("systemd-run args:\n got %q\nwant %q", got, want)
	}
	for _, a := range got {
		if strings.Contains(a, "NoNewPrivileges") || strings.Contains(a, "UMask") {
			t.Errorf("must not set %s", a)
		}
	}
}

func TestSystemdRunArgsMinimal(t *testing.T) {
	// Tiny CPU never rounds to a zero quota; an explicit PATH is kept; zero
	// resources set no caps.
	u := Unit{Name: "swarm-t-a.service", Argv: []string{"x"}, Env: []string{"PATH=/custom"}, Resources: model.Resources{CPU: 0.001}}
	got := systemdRunArgs(u, "/usr/bin")
	if slices.Contains(got, "--setenv=PATH=/usr/bin") || !slices.Contains(got, "--setenv=PATH=/custom") {
		t.Errorf("PATH handling: %q", got)
	}
	if !slices.Contains(got, "CPUQuota=1%") {
		t.Errorf("CPUQuota floor: %q", got)
	}
	for _, p := range []string{"MemoryMax", "TasksMax", "RuntimeMaxSec", "ExecStopPost"} {
		if slices.ContainsFunc(got, func(a string) bool { return strings.HasPrefix(a, p) }) {
			t.Errorf("%s set without a value: %q", p, got)
		}
	}
}

func TestParseListUnits(t *testing.T) {
	out := `swarm-t-a1.service loaded active running [systemd-run] /opt/swarm _supervise
swarm-t-a2.service loaded deactivating stop-post [systemd-run] x
● swarm-t-a3.service loaded failed failed [systemd-run] x
swarm-t-a4.service loaded inactive dead [systemd-run] x
swarm-t-a5.service loaded activating start [systemd-run] x
swarm-other-b.service loaded active running x
`
	got := parseListUnits(out, "swarm-t-")
	want := []string{"swarm-t-a1.service", "swarm-t-a2.service", "swarm-t-a5.service"}
	if !slices.Equal(got, want) {
		t.Fatalf("parseListUnits = %q, want %q", got, want)
	}
	if got := parseListUnits("", "swarm-t-"); len(got) != 0 {
		t.Fatalf("empty output: %q", got)
	}
}

func TestClassify(t *testing.T) {
	done := &Verdict{Outcome: model.OutcomeDone}
	failed := &Verdict{Outcome: model.OutcomeFailed, Error: &model.Failure{Code: "exit", Message: "exit 1"}}
	conflict := &Verdict{Outcome: model.OutcomeInputConflict, Error: &model.Failure{Code: "conflict"}}
	for _, c := range []struct {
		name  string
		in    Exit
		want  model.Outcome
		code  string
		infra bool
	}{
		{"clean done", Exit{ServiceResult: "success", ExitCode: "exited", ExitStatus: "0", Result: done}, model.OutcomeDone, "", false},
		{"supervisor failure", Exit{ServiceResult: "success", Result: failed}, model.OutcomeFailed, "exit", false},
		{"input conflict", Exit{ServiceResult: "success", Result: conflict}, model.OutcomeInputConflict, "conflict", false},
		{"timeout beats result", Exit{ServiceResult: "timeout", ExitCode: "killed", ExitStatus: "TERM", Result: failed}, model.OutcomeTimedOut, "timeout", false},
		{"stop beats timeout", Exit{ServiceResult: "timeout", StopRequested: true}, model.OutcomeStopped, "stopped", false},
		{"oom-kill result", Exit{ServiceResult: "oom-kill", Result: failed}, model.OutcomeOOM, "oom", false},
		{"oom from memory.events", Exit{ServiceResult: "success", OOMKilled: true, Result: done}, model.OutcomeOOM, "oom", false},
		{"stop beats oom", Exit{ServiceResult: "success", OOMKilled: true, StopRequested: true}, model.OutcomeStopped, "stopped", false},
		{"stop beats result", Exit{ServiceResult: "success", ExitCode: "killed", ExitStatus: "TERM", StopRequested: true, Result: done}, model.OutcomeStopped, "stopped", false},
		{"stop without result", Exit{ServiceResult: "success", StopRequested: true}, model.OutcomeStopped, "stopped", false},
		{"no result, clean exit", Exit{ServiceResult: "success", ExitCode: "exited", ExitStatus: "0"}, model.OutcomeFailed, model.FailInfra, true},
		{"no result, crash", Exit{ServiceResult: "signal", ExitCode: "killed", ExitStatus: "SEGV"}, model.OutcomeFailed, model.FailInfra, true},
		{"no result, nothing known", Exit{}, model.OutcomeFailed, model.FailInfra, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, f := Classify(c.in)
			if got != c.want {
				t.Fatalf("outcome %s, want %s", got, c.want)
			}
			switch {
			case c.code == "" && f != nil:
				t.Fatalf("failure %+v, want none", f)
			case c.code != "" && (f == nil || f.Code != c.code || f.Infra != c.infra):
				t.Fatalf("failure %+v, want code %s infra %v", f, c.code, c.infra)
			}
		})
	}
	_, f := Classify(Exit{ServiceResult: "signal", ExitCode: "killed", ExitStatus: "SEGV"})
	if !strings.Contains(f.Message, "signal, killed SEGV") {
		t.Errorf("infra message lacks systemd's verdict: %q", f.Message)
	}
}
