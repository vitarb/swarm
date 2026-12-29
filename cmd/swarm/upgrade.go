package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/install"
)

const releaseURL = "https://github.com/vitarb/swarm/releases/"

// Only the bootstrap installer owns upgrades. Standalone nodes follow their
// server instead, including when connected through a loopback SSH tunnel.
func checkNotEnrolled(c *cli) error {
	for _, path := range []string{
		filepath.Join(config.StateDir(c.env), "node-token"),
		install.UnitFile(c.env, c.env("HOME"), install.NodeUnitName()),
	} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("worker enrollment detected at %s: manage this node from its Swarm server", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// A refused connection can also mean systemd is between restarts.
func requireServiceStopped(c *cli) error {
	unit := config.AppName + ".service"
	if _, err := os.Lstat(install.UnitFile(c.env, c.env("HOME"), unit)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := installRun(ctx, install.Cmd{Path: "systemctl", Args: []string{"--user", "show", "-p", "ActiveState", "--value", unit}})
	if err != nil {
		return fmt.Errorf("cannot confirm %s is stopped: %w", unit, err)
	}
	switch state := strings.TrimSpace(string(out)); state {
	case "inactive", "failed":
		return nil
	default:
		return fmt.Errorf("%s is %q without a reachable local server; check systemctl --user status %s", unit, state, unit)
	}
}

// idleServer never autostarts or replaces a server. A stopped server returns
// nil, as does a client-only host whose remote server we must leave alone.
func idleServer(c *cli) (*config.Config, error) {
	if err := checkNotEnrolled(c); err != nil {
		return nil, err
	}
	if err := checkLocalAttempts(config.StateDir(c.env)); err != nil {
		return nil, err
	}
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		return nil, err
	}
	if !loopbackURL(cfg.Client.Server) {
		return nil, requireServiceStopped(c)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	token, _ := readToken(cfg.TokenFile())
	cl, err := api.New(cfg.Client.Server, token, api.WithTimeout(4*time.Second))
	if err != nil {
		return nil, err
	}
	h, err := cl.Health(ctx)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return nil, requireServiceStopped(c)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot verify local server health: %w", err)
	}
	exe, err := installBinary()
	if err != nil {
		return nil, err
	}
	target, err := os.Stat(exe)
	if err != nil {
		return nil, err
	}
	live, err := os.Stat(fmt.Sprintf("/proc/%d/exe", h.PID))
	if !h.OK || h.Protocol != api.ProtocolVersion || err != nil || !os.SameFile(target, live) {
		return nil, fmt.Errorf("cannot verify that the server at %s is running this executable; stop it first", cfg.Client.Server)
	}
	// The normal client restart path starts a plain `swarm server`.
	// Silently dropping --no-node or --listen would change its role.
	args, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", h.PID))
	if err != nil {
		return nil, fmt.Errorf("cannot verify local server invocation: %w", err)
	}
	argv := strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00")
	if len(argv) != 2 || argv[1] != "server" {
		return nil, errors.New("expected a default swarm server process; stop any custom server before changing the installation")
	}
	nodes, err := cl.Nodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot check active attempts: %w", err)
	}
	for _, n := range nodes {
		if n.Attempts > 0 || n.Updating {
			return nil, fmt.Errorf("node %s is busy (%d active attempts, updating=%t); retry when idle", n.ID, n.Attempts, n.Updating)
		}
	}
	return cfg, nil
}

func stopManaged(c *cli) error {
	cfg, err := idleServer(c)
	if err != nil || cfg == nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	_, err = client.StopServer(ctx, cfg, c.env)
	return err
}

func managedRestart(c *cli, binary string) (func() error, error) {
	cfg, err := idleServer(c)
	if err != nil {
		return nil, err
	}
	if cfg != nil && c.env("SWARM_NO_AUTOSTART") == "1" {
		return nil, errors.New("SWARM_NO_AUTOSTART=1 prevents a restart; stop the local server before upgrading")
	}
	return func() error {
		if cfg == nil {
			return nil
		}
		// Let the installed build handle restarting the previous process
		// (systemd or detached). On rollback the same path runs the old build.
		ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "nodes", "--json")
		cmd.Dir = "/"
		cmd.Stderr = c.stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("restart %s: %w", binary, err)
		}
		cl, err := api.New(cfg.Client.Server, "")
		if err != nil {
			return err
		}
		h, err := cl.Health(ctx)
		if err != nil {
			return err
		}
		sum, err := localFileSHA256(binary)
		if err != nil {
			return err
		}
		if !h.OK || h.BinarySHA != sum {
			return errors.New("running server does not match the installed binary")
		}
		return nil
	}, nil
}

var stableTag = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

func releaseParts(tag string) []int {
	parts := stableTag.FindStringSubmatch(tag)
	if parts == nil {
		return nil
	}
	out := make([]int, 3)
	for i, part := range parts[1:] {
		out[i], _ = strconv.Atoi(part)
	}
	return out
}

func runUpgrade(c *cli, args []string) int {
	fs := c.flags("upgrade")
	check := fs.Bool("check", false, "report versions without installing or restarting")
	var pin string
	fs.Func("version", "install a specific stable release, e.g. v0.1.0", func(tag string) error {
		if slices.Compare(releaseParts(tag), []int{0, 1, 0}) < 0 {
			return errors.New("expected stable vX.Y.Z from v0.1.0 onward")
		}
		pin = tag
		return nil
	})
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return c.fail(fmt.Errorf("no release for %s/%s", runtime.GOOS, runtime.GOARCH))
	}
	var binary string
	if !*check {
		if err := checkNotEnrolled(c); err != nil {
			return c.fail(err)
		}
		r, err := managedReceipt(c)
		if err != nil {
			return c.fail(err)
		}
		binary = r.Binary
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	rel, err := resolveRelease(ctx, pin)
	if err != nil {
		return c.fail(err)
	}
	fmt.Fprintf(c.stdout, "Installed %s, selected %s\n", version, rel.tag)
	if *check {
		return exitOK
	}
	if version == rel.tag || (pin == "" && slices.Compare(releaseParts(version), releaseParts(rel.tag)) > 0) {
		fmt.Fprintln(c.stdout, "Already up to date.")
		return exitOK
	}
	fmt.Fprintf(c.stdout, "Downloading %s for Linux %s...\n", rel.tag, runtime.GOARCH)
	stage, err := rel.stage(ctx, filepath.Dir(binary))
	if err != nil {
		return c.fail(err)
	}
	defer os.Remove(stage)
	if err := ctx.Err(); err != nil {
		return c.fail(err)
	}
	if err := replaceManaged(c, stage, rel.tag, managedRestart); err != nil {
		return c.fail(err)
	}
	fmt.Fprintf(c.stdout, "Installed %s. Restart your assistant to load the new version.\n", rel.tag)
	return exitOK
}

// GitHub redirects downloads to signed asset URLs. Keep those URLs out of
// diagnostics, and reject any downgrade to plaintext.
var releaseClient = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

func downloadRelease(ctx context.Context, path string, dst io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseURL+path, nil)
	if err != nil {
		return err
	}
	res, err := releaseClient.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return fmt.Errorf("download %s: %w", path, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", path, res.StatusCode)
	}
	n, err := io.Copy(dst, io.LimitReader(res.Body, limit+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", path, err)
	}
	if n > limit {
		return fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return nil
}

type releaseAsset struct {
	tag, filename, sha string
}

func resolveRelease(ctx context.Context, pin string) (releaseAsset, error) {
	path := "latest/download/"
	if pin != "" {
		path = "download/" + pin + "/"
	}
	var sums strings.Builder
	var rel releaseAsset
	if err := downloadRelease(ctx, path+"SHA256SUMS.txt", &sums, 64<<10); err != nil {
		return rel, err
	}
	suffix := "_linux_" + runtime.GOARCH + ".tar.gz"
	for line := range strings.Lines(sums.String()) {
		digest, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "  ")
		if !ok || !strings.HasPrefix(name, "swarm_") || !strings.HasSuffix(name, suffix) {
			continue
		}
		tag := strings.TrimSuffix(strings.TrimPrefix(name, "swarm_"), suffix)
		h, err := hex.DecodeString(digest)
		if err != nil || len(h) != sha256.Size || rel.tag != "" || !stableTag.MatchString(tag) || (pin != "" && tag != pin) {
			return releaseAsset{}, fmt.Errorf("invalid or ambiguous SHA256SUMS.txt entry for Linux %s", runtime.GOARCH)
		}
		rel = releaseAsset{tag, name, digest}
	}
	if rel.tag == "" {
		return rel, fmt.Errorf("no SHA256SUMS.txt entry for Linux %s", runtime.GOARCH)
	}
	return rel, nil
}

// Pin the archive to the exact tag in the manifest, even if latest changes.
// Extract only the expected executable, without interpreting archive paths.
func (r releaseAsset) stage(ctx context.Context, dir string) (string, error) {
	f, err := os.CreateTemp(dir, ".swarm-release-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	if err = downloadRelease(ctx, "download/"+r.tag+"/"+r.filename, io.MultiWriter(f, h), maxBinaryBytes); err != nil {
		return "", err
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), r.sha) {
		return "", fmt.Errorf("SHA-256 mismatch for %s", r.filename)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", err
	}
	defer gz.Close()
	tr := tar.NewReader(io.LimitReader(gz, maxBinaryBytes))
	want := strings.TrimSuffix(r.filename, ".tar.gz") + "/swarm"
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return "", fmt.Errorf("%s missing from archive", want)
		}
		if err != nil {
			return "", err
		}
		if header.Name != want {
			continue
		}
		if header.Typeflag != tar.TypeReg || header.Size <= 0 || header.Size > maxBinaryBytes {
			return "", fmt.Errorf("invalid executable in %s", r.filename)
		}
		break
	}
	bin, err := os.CreateTemp(dir, ".swarm-upgrade-*")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(bin, tr)
	if err == nil {
		err = bin.Chmod(0755)
	}
	if closeErr := bin.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = updateCheck(ctx, bin.Name(), r.tag, 0)
	}
	if err != nil {
		os.Remove(bin.Name())
		return "", err
	}
	return bin.Name(), nil
}
