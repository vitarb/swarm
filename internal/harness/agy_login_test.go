package harness

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// agyLoginHost is a fake host for AgyLogin: agy, every host tool as a stub,
// a running auth service, and a systemd-creds that logs its calls and
// writes stdin to the output file.
type agyLoginHost struct {
	e        *testEnv
	p        agyPaths
	credsLog string
	runs     []AgySandboxRun
	homes    []string // whether each run's home existed is checked when it runs
	// reply answers one sandboxed run; nil means success with a model list.
	reply func(ctx context.Context, run AgySandboxRun) ([]byte, error)
}

func newAgyLoginHost(t *testing.T) *agyLoginHost {
	e, p := agyEnv(t, false)
	h := &agyLoginHost{e: e, p: p, credsLog: filepath.Join(t.TempDir(), "creds.log")}
	for _, tool := range []string{"dbus-daemon", "gnome-keyring-daemon", "gdbus", "systemctl", "systemd-run"} {
		writeFile(t, filepath.Join(e.bin, tool), "#!/bin/sh\nexit 99\n", 0o755)
	}
	writeFile(t, filepath.Join(e.bin, "systemd-creds"), `#!/bin/sh
echo "$*" >> `+h.credsLog+`
for last; do :; done
if [ "$last" = /dev/null ]; then cat >/dev/null; exit 0; fi
cat > "$last"
`, 0o755)
	liveService(t, p)
	return h
}

func (h *agyLoginHost) options(out *bytes.Buffer) AgyLoginOptions {
	return AgyLoginOptions{
		Getenv: h.e.getenv, Terminal: true, Out: out,
		Sandboxed: func(ctx context.Context, run AgySandboxRun) ([]byte, error) {
			h.runs = append(h.runs, run)
			if st, err := os.Stat(run.Home); err != nil || !st.IsDir() {
				return nil, errors.New("home does not exist")
			}
			h.homes = append(h.homes, run.Home)
			if h.reply != nil {
				return h.reply(ctx, run)
			}
			if run.Interactive {
				return nil, nil
			}
			return []byte("Available models:\ngemini-3-pro\tGemini 3 Pro\ngemini-3-flash\tGemini 3 Flash\n"), nil
		},
	}
}

func (h *agyLoginHost) credsCalls(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(h.credsLog)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestAgyLoginSuccess(t *testing.T) {
	h := newAgyLoginHost(t)
	var out bytes.Buffer
	if err := AgyLogin(context.Background(), h.options(&out)); err != nil {
		t.Fatal(err)
	}
	if len(h.runs) != 2 {
		t.Fatalf("runs = %+v", h.runs)
	}
	login, check := h.runs[0], h.runs[1]
	if want := []string{"/opt/swarm-agy/agy", "acp", "--login", "--disable-telemetry", "--log-file", "/dev/null"}; !slices.Equal(login.Argv, want) || !login.Interactive {
		t.Errorf("login run = %+v", login)
	}
	if want := []string{"/opt/swarm-agy/agy", "models"}; !slices.Equal(check.Argv, want) || check.Interactive {
		t.Errorf("check run = %+v", check)
	}
	wantBinds := []Bind{{Source: filepath.Join(h.e.bin, "agy"), Target: "/opt/swarm-agy/agy"}, {Source: h.p.bus(), Target: "/run/swarm-agy/bus"}}
	for _, r := range h.runs {
		if !slices.Equal(r.Binds, wantBinds) {
			t.Errorf("binds = %v, want %v", r.Binds, wantBinds)
		}
		if len(r.Env) != 2 || r.Env["DBUS_SESSION_BUS_ADDRESS"] != "unix:path=/run/swarm-agy/bus" || r.Env["TERM"] != "xterm-256color" {
			t.Errorf("env = %v", r.Env)
		}
		if filepath.Dir(r.Home) != h.p.state {
			t.Errorf("home %s is not a fresh directory in %s", r.Home, h.p.state)
		}
		if _, err := os.Stat(r.Home); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("throwaway home %s left behind", r.Home)
		}
	}
	if len(h.homes) != 2 || h.homes[0] == h.homes[1] {
		t.Errorf("the check must use its own fresh home: %q", h.homes)
	}

	assertMode(t, h.p.enrolled(), 0o600)
	cred := filepath.Join(h.p.state, "keyring.cred")
	assertMode(t, cred, 0o600)
	secret, _ := os.ReadFile(cred)
	if len(secret) != 64 { // 48 random bytes, base64url without padding
		t.Errorf("passphrase = %q", secret)
	}
	calls := h.credsCalls(t)
	if len(calls) != 2 || calls[0] != "encrypt --user --name=swarm-probe - /dev/null" ||
		!strings.HasPrefix(calls[1], "encrypt --user --name=swarm-agy-keyring - "+h.p.state+"/keyring-") {
		t.Errorf("systemd-creds calls = %q", calls)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(h.p.state, "keyring-*")); len(leftovers) != 0 {
		t.Errorf("temporary credential directory left: %q", leftovers)
	}
	if o := out.String(); !strings.Contains(o, "Use your existing Google account in the official AgY sign-in flow.") ||
		!strings.HasSuffix(o, "AgY is ready for swarm.\n") {
		t.Errorf("output = %q", o)
	}

	// Already enrolled: says so and runs nothing, even off a terminal.
	h.runs = nil
	out.Reset()
	o := h.options(&out)
	o.Terminal = false
	if err := AgyLogin(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(h.runs) != 0 || !strings.Contains(out.String(), "already signed in") || !strings.Contains(out.String(), "--force") {
		t.Errorf("already enrolled: runs %d, output %q", len(h.runs), out.String())
	}

	// --force signs in again and keeps the keyring's passphrase.
	o = h.options(&out)
	o.Force = true
	if err := AgyLogin(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(h.runs) != 2 {
		t.Errorf("forced login runs = %d", len(h.runs))
	}
	if calls := h.credsCalls(t); len(calls) != 3 || strings.Contains(calls[2], "swarm-agy-keyring") {
		t.Errorf("the credential was encrypted again: %q", calls)
	}
	if again, _ := os.ReadFile(cred); !bytes.Equal(again, secret) {
		t.Error("the keyring passphrase changed")
	}
}

func TestAgyLoginConfiguredModel(t *testing.T) {
	h := newAgyLoginHost(t)
	var out bytes.Buffer
	o := h.options(&out)
	o.Model = "gemini-3-flash"
	if err := AgyLogin(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if !isFile(h.p.enrolled()) {
		t.Error("not enrolled")
	}
}

// TestAgyLoginRefused covers every way the login stops before `enrolled`.
func TestAgyLoginRefused(t *testing.T) {
	models := func(out string) func(context.Context, AgySandboxRun) ([]byte, error) {
		return func(_ context.Context, run AgySandboxRun) ([]byte, error) {
			if run.Interactive {
				return nil, nil
			}
			return []byte(out), nil
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(h *agyLoginHost, o *AgyLoginOptions)
		want  []string
		runs  int
	}{
		{"not a terminal", func(h *agyLoginHost, o *AgyLoginOptions) { o.Terminal = false }, []string{"from a terminal"}, 0},
		{"host tools missing", func(h *agyLoginHost, o *AgyLoginOptions) {
			for _, tool := range []string{"gdbus", "systemd-creds"} {
				os.Remove(filepath.Join(h.e.bin, tool))
			}
		}, []string{"needs gdbus, systemd-creds", "install dbus, gnome-keyring, glib2 (gdbus) and systemd"}, 0},
		{"agy not installed", func(h *agyLoginHost, o *AgyLoginOptions) { os.Remove(filepath.Join(h.e.bin, "agy")) },
			[]string{"agy CLI is not installed"}, 0},
		{"systemd too old", func(h *agyLoginHost, o *AgyLoginOptions) {
			writeFile(t, filepath.Join(h.e.bin, "systemd-creds"), "#!/bin/sh\necho \"systemd-creds: unrecognized option '--user'\" >&2\nexit 1\n", 0o755)
		}, []string{"systemd-creds --user", "systemd 256", "unrecognized option"}, 0},
		{"encrypt fails", func(h *agyLoginHost, o *AgyLoginOptions) {
			writeFile(t, filepath.Join(h.e.bin, "systemd-creds"), "#!/bin/sh\nfor last; do :; done\n[ \"$last\" = /dev/null ] && exit 0\necho 'no host key' >&2\nexit 1\n", 0o755)
		}, []string{"could not encrypt", "no host key"}, 0},
		{"sign-in fails", func(h *agyLoginHost, o *AgyLoginOptions) {
			h.reply = func(context.Context, AgySandboxRun) ([]byte, error) { return nil, errors.New("exit status 1") }
		}, []string{"sign-in did not complete", "exit status 1", "swarm login agy"}, 1},
		{"models fails", func(h *agyLoginHost, o *AgyLoginOptions) {
			h.reply = func(_ context.Context, run AgySandboxRun) ([]byte, error) {
				if run.Interactive {
					return nil, nil
				}
				return nil, errors.New("exit status 2: not signed in")
			}
		}, []string{"`agy models` failed", "not signed in"}, 2},
		{"no models", func(h *agyLoginHost, o *AgyLoginOptions) { h.reply = models("Available models:\n(none)\n") },
			[]string{"lists no models"}, 2},
		{"configured model missing", func(h *agyLoginHost, o *AgyLoginOptions) {
			h.reply = models("gemini-3-pro\tGemini 3 Pro\n")
			o.Model = "gemini-9"
		}, []string{`"gemini-9"`, "defaults.agy.model", "gemini-3-pro"}, 2},
		{"models times out", func(h *agyLoginHost, o *AgyLoginOptions) {
			agyModelsTimeout = 50 * time.Millisecond
			t.Cleanup(func() { agyModelsTimeout = 25 * time.Second })
			h.reply = func(ctx context.Context, run AgySandboxRun) ([]byte, error) {
				if run.Interactive {
					return nil, nil
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, []string{"did not answer within 50ms"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAgyLoginHost(t)
			var out bytes.Buffer
			o := h.options(&out)
			tc.setup(h, &o)
			mustErr(t, AgyLogin(context.Background(), o), tc.want...)
			if len(h.runs) != tc.runs {
				t.Errorf("sandboxed runs = %d, want %d", len(h.runs), tc.runs)
			}
			if isFile(h.p.enrolled()) {
				t.Error("enrolled written after a failure")
			}
			if tc.runs == 0 && strings.Contains(out.String(), "Google account") {
				t.Errorf("sign-in announced before refusing: %q", out.String())
			}
		})
	}
}

func TestAgyModels(t *testing.T) {
	got := agyModels([]byte("Models\r\na\tA model\r\nheading without tab\nb\t\n\n"))
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("models = %q", got)
	}
}
