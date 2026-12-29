package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupPathProfiles(t *testing.T) {
	for _, tc := range []struct{ shell, rc string }{
		{"bash", ".bashrc"},
		{"zsh", "myzsh/.zshrc"},
		{"fish", "myconfig/fish/config.fish"},
	} {
		t.Run(tc.shell, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "test user's home")
			file := filepath.Join(home, tc.rc)
			dir := filepath.Join(home, ".local", "bin")
			for _, d := range []string{dir, filepath.Dir(file)} {
				if err := os.MkdirAll(d, 0700); err != nil {
					t.Fatal(err)
				}
			}
			env := map[string]string{"SHELL": "/bin/" + tc.shell, "HOME": home, "PATH": "/none", "ZDOTDIR": filepath.Join(home, "myzsh"), "XDG_CONFIG_HOME": filepath.Join(home, "myconfig")}
			c := &cli{env: func(key string) string { return env[key] }}
			binary := filepath.Join(dir, "swarm")
			plan := planPath(c, binary)
			if plan.File != file || plan.Problem != "" || plan.Fix == "" {
				t.Fatalf("unexpected plan %+v", plan)
			}
			const original = "# existing user content"
			if err := os.WriteFile(file, []byte(original), 0640); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := addPath(file); err != nil {
					t.Fatal(err)
				}
			}
			if p := planPath(c, binary); p.File != "" || p.Fix == "" {
				t.Fatalf("already managed profile: %+v", p)
			}
			if shell, err := exec.LookPath(tc.shell); err == nil {
				source := `. "$PROFILE"; . "$PROFILE"`
				args := []string{}
				switch tc.shell {
				case "zsh":
					args = append(args, "-f")
				case "fish":
					source = `source "$PROFILE"; source "$PROFILE"`
					args = append(args, "--no-config")
				}
				for _, script := range []string{source, plan.Fix} {
					cmd := exec.Command(shell, append(args, "-c", script+`; printf '%s' "$PATH"`)...)
					cmd.Env = []string{"HOME=" + home, "PROFILE=" + file, "PATH=/usr/bin"}
					if out, err := cmd.CombinedOutput(); err != nil || string(out) != dir+":/usr/bin" {
						t.Errorf("source %q: %q, %v", script, out, err)
					}
				}
			}
			data, err := os.ReadFile(file)
			if err != nil || strings.Count(string(data), pathMarker) != 1 {
				t.Fatalf("profile after two installs: %q, %v", data, err)
			}
			const extra = "\n# user edits\n"
			if err := os.WriteFile(file, append(data, extra...), 0600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := removePath(file); err != nil {
					t.Fatal(err)
				}
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != original+extra {
				t.Fatalf("changed user content: %q, %v", data, err)
			}
			if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0640 {
				t.Fatalf("changed mode: %v, %v", info, err)
			}
		})
	}
}

func TestSetupPathShadowing(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "bin")
	binary := filepath.Join(dir, "swarm")
	old := filepath.Join(home, "swarm")
	if err := os.WriteFile(old, nil, 0700); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home, "SHELL": "/bin/bash", "PATH": home + ":" + dir}
	c := &cli{env: func(key string) string { return env[key] }}
	if p := planPath(c, binary); !strings.Contains(p.Problem, old) || p.File != "" || p.Fix == "" {
		t.Fatalf("unexpected shadowed plan %+v", p)
	}
	env["PATH"] = dir + ":" + home
	if p := planPath(c, binary); p != (pathPlan{}) {
		t.Fatalf("staged binary will take precedence: %+v", p)
	}
}

func TestSetupPathRefusesUnmanagedEdits(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".bashrc")
	user := filepath.Join(home, "profile")
	if err := os.WriteFile(user, []byte("user"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(user, path); err != nil {
		t.Fatal(err)
	}
	if addPath(path) == nil || removePath(path) == nil {
		t.Fatal("accepted symlink")
	}
	if data, err := os.ReadFile(user); err != nil || string(data) != "user" {
		t.Fatal("modified symlink target")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := addPath(path); err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(pathBlock(path), "bin", "mybin", 1)
	if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
		t.Fatal(err)
	}
	if addPath(path) == nil || removePath(path) == nil {
		t.Fatal("accepted modified marker")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != edited {
		t.Fatal("modified user edits")
	}
}

func TestSetupPathManual(t *testing.T) {
	home := t.TempDir()
	c := &cli{env: func(k string) string {
		return map[string]string{"HOME": home, "SHELL": "/bin/sh"}[k]
	}}
	if p := planPath(c, filepath.Join(home, ".local", "bin", "swarm")); p.Fix == "" || p.File != "" {
		t.Fatalf("unsupported shell: %+v", p)
	}
	if p := planPath(c, filepath.Join(home, "go", "bin", "swarm")); !strings.Contains(p.Fix, "go/bin") || p.File != "" {
		t.Fatalf("external install: %+v", p)
	}
}

func TestSetupPathMissingProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fish", "config.fish")
	if err := addPath(path); err != nil {
		t.Fatal(err)
	}
	if err := removePath(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("created profile survived uninstall: %v", err)
	}
}
