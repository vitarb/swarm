package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/install"
)

// Only the release installer owns the executable. Source builds, go install
// and enrolled nodes have separate update paths.
type installReceipt struct {
	Binary    string            `json:"binary"`
	Version   string            `json:"version"`
	SHA256    string            `json:"sha256"`
	Profile   string            `json:"profile,omitempty"`
	Roots     map[string]string `json:"roots,omitempty"`
	Harnesses map[string]bool   `json:"harnesses,omitempty"` // true when hooks are managed
}

func receiptPath(c *cli) string { return filepath.Join(config.StateDir(c.env), "install.json") }

func userBinary(c *cli) string { return filepath.Join(c.env("HOME"), ".local", "bin", "swarm") }

func readReceipt(c *cli) (*installReceipt, error) {
	p := receiptPath(c)
	if !filepath.IsAbs(p) || !filepath.IsAbs(c.env("HOME")) {
		return nil, errors.New("set HOME and the Swarm state directory to absolute paths")
	}
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("unexpected installation receipt at %s", p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var r installReceipt
	if json.Unmarshal(b, &r) != nil || r.Binary != userBinary(c) || len(r.SHA256) != 64 {
		return nil, fmt.Errorf("invalid installation receipt at %s", p)
	}
	for name := range r.Harnesses {
		if !slices.Contains(install.Harnesses, name) {
			return nil, fmt.Errorf("unknown integration %q in %s", name, p)
		}
	}
	return &r, nil
}

func (r *installReceipt) save(c *cli) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(receiptPath(c), append(b, '\n'), 0600)
}

func (r *installReceipt) verify() error {
	fi, err := os.Lstat(r.Binary)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || hashFileSHA256(r.Binary) != r.SHA256 {
		return fmt.Errorf("%s changed since installation; refusing to replace or remove it", r.Binary)
	}
	return nil
}

func managedReceipt(c *cli) (*installReceipt, error) {
	r, err := readReceipt(c)
	if err != nil {
		return nil, err
	}
	exe, err := installBinary()
	if err != nil {
		return nil, err
	}
	if r == nil || exe != r.Binary {
		return nil, fmt.Errorf("%s is not managed by the release installer; use the original installation method", exe)
	}
	if err := r.verify(); err != nil {
		return nil, err
	}
	return r, nil
}

func validateBinDir(c *cli) error {
	dir := filepath.Dir(userBinary(c))
	if !filepath.IsAbs(dir) {
		return errors.New("set HOME to an absolute path")
	}
	for _, path := range []string{filepath.Dir(dir), dir} {
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("expected a real directory at %s; use a manual installation", path)
		}
	}
	return nil
}

// Lock the destination directory, not the executable inode that gets replaced.
func lockInstallation(c *cli) (func(), error) {
	if err := validateBinDir(c); err != nil {
		return nil, err
	}
	dir := filepath.Dir(userBinary(c))

	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another installer is using %s: %w", dir, err)
	}
	return func() { f.Close() }, nil
}

// Stage on the destination filesystem, including when HOME and ~/.local/bin
// live on different mounts. Link into place without clobbering existing files.
func stageExecutable(src, dst string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	f, err := os.CreateTemp(filepath.Dir(dst), ".swarm-*")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, in)
	if err == nil {
		err = f.Chmod(0755)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func placeBinary(c *cli, src string, dry bool) (*installReceipt, error) {
	if err := validateBinDir(c); err != nil {
		return nil, err
	}
	if err := checkNotEnrolled(c); err != nil {
		return nil, err
	}
	r, err := readReceipt(c)
	if err != nil {
		return nil, err
	}
	digest, err := localFileSHA256(src)
	if err != nil {
		return nil, err
	}
	if r != nil {
		if err = r.verify(); err != nil {
			return nil, err
		}
		if r.SHA256 != digest {
			return nil, fmt.Errorf("%s already installed at %s; use swarm upgrade", r.Version, r.Binary)
		}
		return r, nil
	}
	r = &installReceipt{Binary: userBinary(c), Version: version, SHA256: digest}
	if _, err := os.Lstat(r.Binary); !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cannot install over %s; check the existing installation or use its swarm setup", r.Binary)
	}
	if dry {
		return r, nil
	}
	stage, err := stageExecutable(src, r.Binary)
	if err != nil {
		return nil, err
	}
	defer os.Remove(stage)
	if err = os.Link(stage, r.Binary); err != nil {
		return nil, err
	}
	if err = r.save(c); err != nil {
		os.Remove(r.Binary)
		return nil, err
	}
	return r, nil
}

func integrationOptions(c *cli, bin string) install.Options {
	return install.Options{Home: c.env("HOME"), Getenv: c.env, LookPath: install.PathLookup(c.env), Run: installRun, Binary: bin, SkipLink: true, Out: io.Discard}
}

// Use the new binary's embedded skill and registration arguments. A refresh
// only visits integrations selected at install time, never autodiscovery.
func (r *installReceipt) refresh() error {
	for _, name := range install.Harnesses {
		hooks, ok := r.Harnesses[name]
		if !ok {
			continue
		}
		args := []string{"_refresh", name}
		if !hooks {
			args = append(args, "--no-hooks")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, r.Binary, args...)
		cmd.Dir = "/"
		err := cmd.Run()
		cancel()
		if err != nil {
			return fmt.Errorf("refreshing %s failed: %w", name, err)
		}
	}
	return nil
}

func replaceManaged(c *cli, stage, tag string, prepareRestart func(*cli, string) (func() error, error)) error {
	unlock, err := lockInstallation(c)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := managedReceipt(c)
	if err != nil {
		return err
	}
	o := integrationOptions(c, r.Binary)
	o.HookPreferences = r.Harnesses
	integrations := install.Inspect(o)
	if err = r.checkProfiles(o.Only, integrations); err != nil {
		return err
	}
	for _, i := range integrations {
		if _, tracked := r.Harnesses[i.Harness]; !tracked {
			continue
		}
		if i.Conflict {
			return fmt.Errorf("%s: %s. Resolve the conflict before upgrading", i.Harness, i.Detail)
		}
		if !i.CurrentBinary {
			return fmt.Errorf("%s registration missing. Reconnect with swarm setup --harness %s or remove with swarm uninstall --harness %s", i.Harness, i.Harness, i.Harness)
		}
	}
	restart, err := prepareRestart(c, r.Binary)
	if err != nil {
		return err
	}
	next, err := stageExecutable(stage, r.Binary)
	if err != nil {
		return err
	}
	defer os.Remove(next)
	prev := next + ".previous"
	if err = os.Link(r.Binary, prev); err != nil {
		return err
	}
	if err = os.Rename(next, r.Binary); err != nil {
		os.Remove(prev)
		return err
	}
	r.Version = tag
	r.SHA256, err = localFileSHA256(r.Binary)
	if err == nil {
		err = restart()
	}
	if err == nil {
		err = r.refresh()
	}
	if err == nil {
		err = r.save(c)
	}
	if err == nil {
		return os.Remove(prev)
	}
	if rollback := os.Rename(prev, r.Binary); rollback != nil {
		return errors.Join(err, fmt.Errorf("restore %s manually: %w", prev, rollback))
	}
	return errors.Join(fmt.Errorf("upgrade failed, restored previous executable: %w", err), restart(), r.refresh())
}

func uninstallAll(c *cli, dry bool) error {
	if !dry {
		unlock, err := lockInstallation(c)
		if err != nil {
			return err
		}
		defer unlock()
	}
	r, err := managedReceipt(c)
	if err != nil {
		return err
	}
	if err = checkNotEnrolled(c); err != nil {
		return err
	}
	o := integrationOptions(c, r.Binary)
	o.HookPreferences = r.Harnesses
	integrations := install.Inspect(o)
	if err = r.checkProfiles(o.Only, integrations); err != nil {
		return err
	}
	for _, i := range integrations {
		if _, tracked := r.Harnesses[i.Harness]; tracked {
			if i.Conflict {
				return fmt.Errorf("%s: %s. Resolve the conflict before uninstalling", i.Harness, i.Detail)
			}
			o.Only = append(o.Only, i.Harness)
		} else if i.CurrentBinary {
			return fmt.Errorf("%s still points to %s. Disconnect with swarm uninstall --harness %s", i.Harness, r.Binary, i.Harness)
		}
	}
	o.SkipHarnesses = len(o.Only) == 0
	o.Service = true
	o.DryRun = dry
	o.RequireAll = true
	o.Out = c.stdout
	if !dry {
		if err = stopManaged(c); err != nil {
			return err
		}
	}
	if !install.Uninstall(context.Background(), o) {
		return errors.New("could not disconnect every assistant; keeping the executable")
	}
	if dry {
		if r.Profile != "" {
			fmt.Fprintln(c.stdout, "Would remove Swarm PATH entry from", r.Profile)
		}
		fmt.Fprintln(c.stdout, "Would remove", r.Binary, "and", receiptPath(c))
		return nil
	}
	for _, i := range install.Inspect(o) {
		if i.CurrentBinary {
			return fmt.Errorf("%s still points at this binary; repair its integration before removing Swarm", i.Harness)
		}
	}
	if r.Profile != "" {
		if err = removePath(r.Profile); err != nil {
			return err
		}
	}
	if err = os.Remove(r.Binary); err != nil {
		return err
	}
	if err = os.Remove(receiptPath(c)); err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, "Removed Swarm. Configuration, credentials and run history were preserved.")
	return nil
}

// Profiles may move between sessions, especially with CODEX_HOME. Do not
// silently redirect a previously approved write to a different directory.
func (r *installReceipt) checkProfiles(only []string, integrations []install.Integration) error {
	if r == nil {
		return nil
	}
	for _, i := range integrations {
		if len(only) > 0 && !slices.Contains(only, i.Harness) {
			continue
		}
		if _, ok := r.Harnesses[i.Harness]; !ok {
			continue
		}
		if root := r.Roots[i.Harness]; root != "" && root != i.Root {
			return fmt.Errorf("%s profile changed to %s; run again with the original profile %s", i.Harness, i.Root, root)
		}
		if i.ManagedMCP && !i.CurrentBinary {
			return fmt.Errorf("%s now points to a different Swarm executable; check its MCP registration", i.Harness)
		}
	}
	return nil
}

// Persist even partial success. Failed writes may leave a valid registration
// to clean up on a later uninstall.
func (r *installReceipt) record(c *cli, o install.Options, removing bool) error {
	if r == nil || o.DryRun {
		return nil
	}
	if r.Harnesses == nil {
		r.Harnesses = map[string]bool{}
	}
	if r.Roots == nil {
		r.Roots = map[string]string{}
	}
	for _, i := range install.Inspect(o) {
		if len(o.Only) > 0 && !slices.Contains(o.Only, i.Harness) {
			continue
		}
		if i.CurrentBinary {
			r.Harnesses[i.Harness] = o.WantsHooks(i.Harness) && i.Hooks
			r.Roots[i.Harness] = i.Root
		} else if removing && !i.Conflict {
			delete(r.Harnesses, i.Harness)
			delete(r.Roots, i.Harness)
		}
	}
	return r.save(c)
}

// Launched only from the upgrade transaction; the parent holds the lock and
// commits the receipt. Run the target release's own installer and verifier.
func runRefresh(c *cli, args []string) int {
	if len(args) < 1 || len(args) > 2 || !slices.Contains(install.Harnesses, args[0]) || (len(args) == 2 && args[1] != "--no-hooks") {
		return exitUsage
	}
	bin, err := installBinary()
	if err != nil {
		return c.fail(err)
	}
	o := integrationOptions(c, bin)
	o.Only = []string{args[0]}
	o.NoHooks = len(args) == 2
	o.RequireAll = true
	if !install.Install(context.Background(), o) {
		return exitError
	}
	for _, i := range install.Inspect(o) {
		if i.Harness == args[0] && i.Installed && (o.NoHooks || i.Hooks) {
			return exitOK
		}
	}
	return exitError
}
