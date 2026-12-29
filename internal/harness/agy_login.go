package harness

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// AgySandboxRun is one command for AgyLoginOptions.Sandboxed.
type AgySandboxRun struct {
	Home        string // fresh host directory to mount as the sandbox's home
	Argv        []string
	Binds       []Bind
	Env         map[string]string
	Interactive bool // attach the terminal; otherwise stdin is empty and stdout is returned
}

// AgyLoginOptions is what `swarm login agy` knows.
type AgyLoginOptions struct {
	Getenv   func(string) string // host environment; nil means os.Getenv
	Binary   string              // node.harness.agy.binary; empty = discover
	Model    string              // model the login must offer; empty = any
	Terminal bool                // stdin and stdout are a terminal
	Force    bool                // sign in again even if already signed in
	Out      io.Writer           // progress lines for the person
	// Sandboxed runs a command in a fresh sandbox on the host's network: the
	// vendor's sign-in needs the browser callback and Google's servers, and
	// nothing else runs alongside it. The sandbox layer lives outside this
	// package, so the caller supplies it.
	Sandboxed func(ctx context.Context, run AgySandboxRun) ([]byte, error)
}

// agyModelsTimeout bounds the `agy models` check.
var agyModelsTimeout = 25 * time.Second

// AgyLogin signs AgY in once for sandboxed use. The login is stored in the
// private keyring service (agy_service.go), not in the person's own AgY
// profile, so workers never touch the desktop keyring.
func AgyLogin(ctx context.Context, o AgyLoginOptions) error {
	getenv := envOrOS(o.Getenv)
	p := agyPathsFor(getenv)
	// The state is shared with a setup that may be serving workers right
	// now; replacing its login takes an explicit --force.
	if isFile(p.enrolled()) && !o.Force {
		fmt.Fprintln(o.Out, "AgY is already signed in for swarm. Run `swarm login agy --force` to sign in again and replace the stored login.")
		return nil
	}
	if !o.Terminal {
		return errors.New("signing AgY in is interactive; run `swarm login agy` from a terminal")
	}
	exe, err := resolveBinary("agy", o.Binary, getenv)
	if err != nil {
		return err
	}
	creds, err := AgyCredentialTool(ctx, getenv)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(p.state, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(p.state, "enrollment.lock"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := flockContext(ctx, lock); err != nil {
		return err
	}
	if err := ensureKeyringCred(ctx, p.state, creds); err != nil {
		return err
	}
	if err := ensureAgyService(ctx, getenv); err != nil {
		return err
	}

	binds := []Bind{
		{Source: exe, Target: agyWorkerBinary},
		{Source: p.bus(), Target: agyWorkerBus},
	}
	env := map[string]string{
		"DBUS_SESSION_BUS_ADDRESS": "unix:path=" + agyWorkerBus,
		"TERM":                     "xterm-256color",
	}
	// Each run gets its own throwaway home, so the check below proves the
	// login lives in the keyring and not in files the sign-in left behind.
	run := func(ctx context.Context, argv []string, interactive bool) ([]byte, error) {
		home, err := os.MkdirTemp(p.state, "home-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(home)
		return o.Sandboxed(ctx, AgySandboxRun{Home: home, Argv: argv, Binds: binds, Env: env, Interactive: interactive})
	}

	fmt.Fprintln(o.Out, "Use your existing Google account in the official AgY sign-in flow.")
	if _, err := run(ctx, []string{agyWorkerBinary, "acp", "--login", "--disable-telemetry", "--log-file", "/dev/null"}, true); err != nil {
		return fmt.Errorf("the AgY sign-in did not complete (%v); run `swarm login agy` to try again", err)
	}

	fmt.Fprintln(o.Out, "Checking that AgY's models are available from a fresh home.")
	cctx, cancel := context.WithTimeout(ctx, agyModelsTimeout)
	defer cancel()
	out, err := run(cctx, []string{agyWorkerBinary, "models"}, false)
	if err != nil {
		if cctx.Err() != nil && ctx.Err() == nil {
			return fmt.Errorf("`agy models` did not answer within %s after the sign-in; check the network and run `swarm login agy` again", agyModelsTimeout)
		}
		return fmt.Errorf("AgY signed in, but `agy models` failed from a fresh home (%v); run `swarm login agy` again", err)
	}
	models := agyModels(out)
	if len(models) == 0 {
		return errors.New("AgY signed in, but lists no models for this account; check the account's AgY access and run `swarm login agy` again")
	}
	if o.Model != "" && !slices.Contains(models, o.Model) {
		return fmt.Errorf("AgY signed in, but the configured model %q (defaults.agy.model) is not available to this account; it offers %s. Change defaults.agy.model or sign in with another account",
			o.Model, strings.Join(models, ", "))
	}
	if err := os.WriteFile(p.enrolled(), nil, 0o600); err != nil {
		return err
	}
	fmt.Fprintln(o.Out, "AgY is ready for swarm.")
	return nil
}

// agyModels parses `agy models`: one model per line, its id before a tab.
// Lines without a tab are headings or notes.
func agyModels(out []byte) []string {
	var ids []string
	for _, line := range strings.Split(string(out), "\n") {
		if id, _, ok := strings.Cut(strings.TrimRight(line, "\r"), "\t"); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// AgyCredentialTool checks the host tools required for AgY workers and
// returns the credential helper without creating a keyring or signing in.
func AgyCredentialTool(ctx context.Context, getenv func(string) string) (string, error) {
	tools, err := agyHostTools(envOrOS(getenv))
	if err != nil {
		return "", err
	}
	creds := tools["systemd-creds"]
	if err := checkUserCreds(ctx, creds); err != nil {
		return "", err
	}
	return creds, nil
}

// checkUserCreds fails when systemd-creds has no --user mode (systemd
// before 256, e.g. Debian 12 or Ubuntu 24.04): the keyring passphrase is
// a user credential. Other failures are left for the real encrypt to report.
func checkUserCreds(ctx context.Context, creds string) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, creds, "encrypt", "--user", "--name=swarm-probe", "-", "/dev/null")
	cmd.Stdin = strings.NewReader("probe")
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(out))
	if l := strings.ToLower(msg); strings.Contains(l, "unrecognized option") || strings.Contains(l, "--user") {
		return fmt.Errorf("AgY's keyring needs `systemd-creds --user` (systemd 256 or newer); upgrade systemd. systemd-creds said: %s", msg)
	}
	return nil
}

// ensureKeyringCred creates the keyring passphrase once, encrypted as a
// systemd user credential that the service decrypts at start. An existing
// one is kept: the keyring it unlocks holds the stored login.
func ensureKeyringCred(ctx context.Context, state, creds string) error {
	dst := filepath.Join(state, "keyring.cred")
	if _, err := os.Lstat(dst); err == nil {
		return nil
	}
	dir, err := os.MkdirTemp(state, "keyring-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	secret := make([]byte, 48)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "keyring.cred")
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, creds, "encrypt", "--user", "--name="+agyCredName, "-", tmp)
	cmd.Stdin = strings.NewReader(base64.RawURLEncoding.EncodeToString(secret))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("could not encrypt AgY's keyring passphrase with systemd-creds: %s", strings.TrimSpace(stderr.String()+" "+err.Error()))
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
