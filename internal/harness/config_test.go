package harness

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// configEnv is a fake host where every harness is ready and its binary
// lives outside PATH, at the returned configured path.
func configEnv(t *testing.T, name string) (*testEnv, string) {
	t.Helper()
	conf := filepath.Join(t.TempDir(), "custom", name)
	switch name {
	case "claude":
		e, _ := claudeEnv(t, time.Now().Add(3*time.Hour), nil)
		elf(t, conf)
		return e, conf
	case "codex":
		e, _ := codexEnv(t, time.Now().Add(3*time.Hour), nil)
		conf = filepath.Join(filepath.Dir(conf), "codex-custom")
		elf(t, conf)
		return e, conf
	case "agy":
		e, p := agyEnv(t, true)
		liveService(t, p)
		elf(t, conf)
		return e, conf
	case "pi":
		e, _ := piEnv(t)
		rt := filepath.Join(filepath.Dir(conf), "pi-rt")
		writeFile(t, filepath.Join(rt, "package.json"), `{"version":"7.0.0"}`, 0o644)
		mkdir(t, filepath.Join(rt, "node_modules"))
		writeFile(t, filepath.Join(rt, "cli.js"), "", 0o755)
		symlink(t, filepath.Join(rt, "cli.js"), conf)
		return e, conf
	}
	t.Fatalf("unknown harness %s", name)
	return nil, ""
}

func TestConfiguredBinary(t *testing.T) {
	wantBind := map[string]func(conf string) Bind{
		"claude": func(c string) Bind { return Bind{Source: c, Target: "/opt/claude"} },
		"codex":  func(c string) Bind { return Bind{Source: c, Target: "/opt/codex"} },
		"agy":    func(c string) Bind { return Bind{Source: c, Target: "/opt/swarm-agy/agy"} },
		"pi":     func(c string) Bind { return Bind{Source: filepath.Join(filepath.Dir(c), "pi-rt"), Target: "/opt/pi"} },
	}
	for _, name := range Names {
		t.Run(name, func(t *testing.T) {
			e, conf := configEnv(t, name)
			a, _ := Get(name, nil)
			r := e.request("", "", time.Hour)
			if name == "pi" {
				r.Model = "anthropic/claude-z"
			}
			r.Binary = conf
			plan, err := a.Prepare(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(plan.Binds, wantBind[name](conf)) {
				t.Errorf("binds %v lack %v", plan.Binds, wantBind[name](conf))
			}
			if st := a.Probe(context.Background(), ProbeOptions{Getenv: e.getenv, Binary: conf}); !st.Installed {
				t.Errorf("probe with configured binary: %+v", st)
			}

			r.Binary = filepath.Join(t.TempDir(), "absent")
			_, err = a.Prepare(context.Background(), r)
			mustErr(t, err, "node.harness."+name+".binary")
			st := a.Probe(context.Background(), ProbeOptions{Getenv: e.getenv, Binary: r.Binary})
			if st.Installed || !strings.Contains(st.Detail, "node.harness."+name+".binary") {
				t.Errorf("probe with a missing configured binary: %+v", st)
			}
		})
	}
}

func TestExtraArgs(t *testing.T) {
	extra := []string{"--extra-one", "x=1"}
	for _, name := range Names {
		t.Run(name, func(t *testing.T) {
			e, _ := configEnv(t, name)
			a, _ := Get(name, nil)
			r := e.request("", "low", time.Hour)
			if name == "pi" {
				r.Model = "anthropic/claude-z"
			}
			r.ExtraArgs = extra
			plan, err := a.Prepare(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			argv := plan.Argv
			i := slices.Index(argv, "--extra-one")
			if i < 0 || argv[i+1] != "x=1" {
				t.Fatalf("extra args missing: %q", argv)
			}
			// After swarm's own options, before any positional prompt argument.
			var tail []string
			switch name {
			case "codex":
				tail = []string{"-"}
			case "pi":
				tail = []string{"--", "@/worker/.swarm/prompt.md"}
			}
			if got := argv[i+2:]; !slices.Equal(got, tail) {
				t.Errorf("after extra args: %q, want %q", got, tail)
			}
			if j := slices.Index(argv, map[string]string{"claude": "--effort", "codex": `model_reasoning_effort="low"`, "agy": "--effort", "pi": "--thinking"}[name]); j < 0 || j > i {
				t.Errorf("swarm's options do not precede extra args: %q", argv)
			}
		})
	}
	t.Run("fake ignores both", func(t *testing.T) {
		plan, err := fake{}.Prepare(context.Background(), Request{Binary: "/nope", ExtraArgs: extra, Prompt: "/p"})
		if err != nil || strings.Join(plan.Argv, " ") != "/opt/swarm/bin/swarm _fake-harness" {
			t.Errorf("fake plan %v %v", plan, err)
		}
	})
}
