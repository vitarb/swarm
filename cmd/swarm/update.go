package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
)

// maxBinaryBytes bounds the executable a self-updating node will accept.
const maxBinaryBytes = 256 << 20

// A separate node follows its server's version: when the server refuses it
// for a protocol mismatch, it takes the server's binary, puts it in place of
// its own and starts again. The node inside the server never does.

// The process-level pieces of the update, which tests replace.
var (
	updateSelf = func() (string, error) {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(exe)
	}
	// updateCheck makes sure a downloaded binary starts on this machine and
	// reports the expected version and wire protocol when advertised.
	updateCheck = func(ctx context.Context, path, wantVer string, wantProto int) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, path, "version").CombinedOutput()
		if err != nil {
			return fmt.Errorf("`%s version`: %v: %s", path, err, strings.TrimSpace(string(out)))
		}
		if wantVer != "" && wantVer != "dev" {
			got := strings.TrimSpace(string(out))
			fields := strings.Fields(got)
			if len(fields) < 2 || fields[1] != wantVer {
				return fmt.Errorf("`%s version` reported %q, want version %q", path, got, wantVer)
			}
		}
		if wantProto > 0 {
			jout, jerr := exec.CommandContext(ctx, path, "version", "--json").CombinedOutput()
			if jerr != nil {
				return fmt.Errorf("`%s version --json`: %v: %s", path, jerr, strings.TrimSpace(string(jout)))
			}
			var info struct {
				Version  string `json:"version"`
				Protocol int    `json:"protocol"`
			}
			if err := json.Unmarshal(jout, &info); err != nil {
				return fmt.Errorf("`%s version --json` returned invalid JSON: %v", path, err)
			}
			if info.Protocol != wantProto {
				return fmt.Errorf("`%s version --json` reported protocol %d, want %d", path, info.Protocol, wantProto)
			}
		}
		return nil
	}
	updateExec = syscall.Exec
)

// updatedEnv carries the server protocol a node updated itself to into the
// restarted process: refused again for that protocol, it does not try twice.
const updatedEnv = "SWARM_NODE_UPDATED"

// updater replaces this binary with the server's.
type updater struct {
	server, token string
	getenv        func(string) string
	log           *slog.Logger
	exe           string // set once the binary is replaced
	marker        string // SHA-256 (or protocol) carried into SWARM_NODE_UPDATED
}

// update replaces this binary with the server's and returns nil on success.
// When target is nil, update handles a breaking protocol mismatch via Health;
// when target is non-nil, it follows a same-protocol binary SHA change.
func (u *updater) update(ctx context.Context, target *api.BinaryInfo) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	manual := fmt.Sprintf("to install it by hand, run `%s nodes add` on the server's machine and run the command it prints here", config.AppName)
	cl, err := api.New(u.server, u.token, api.WithTimeout(time.Minute))
	if err != nil {
		return err
	}
	var wantVer, wantSHA, serverOS, serverArch string
	var wantProto int
	if target == nil {
		h, err := cl.Health(ctx)
		if err != nil {
			return fmt.Errorf("the server does not answer: %w", err)
		}
		if h.Protocol <= 0 {
			return errors.New("the server did not report a valid protocol version")
		}
		if h.Protocol == api.ProtocolVersion {
			return errors.New("the server speaks this node's protocol; there is nothing to update")
		}
		wantVer, wantProto, serverOS, serverArch = h.Version, h.Protocol, h.OS, h.Arch
		if serverOS == goruntime.GOOS && serverArch == goruntime.GOARCH {
			wantSHA = h.BinarySHA
		}
	} else {
		wantVer, wantSHA, serverOS, serverArch = target.Version, target.SHA256, target.OS, target.Arch
		wantProto = api.ProtocolVersion
		if serverOS == "" {
			serverOS = goruntime.GOOS
		}
		if serverArch == "" {
			serverArch = goruntime.GOARCH
		}
		if serverOS != goruntime.GOOS || serverArch != goruntime.GOARCH {
			return fmt.Errorf("the server's binary is for %s/%s and this machine is %s/%s: install a %s/%s build of version %s here by hand",
				orUnknown(serverOS), orUnknown(serverArch), goruntime.GOOS, goruntime.GOARCH, goruntime.GOOS, goruntime.GOARCH, wantVer)
		}
	}
	prev := u.getenv(updatedEnv)
	if prev != "" && wantSHA != "" && strings.EqualFold(prev, wantSHA) {
		return fmt.Errorf("this binary came from the server (version %s) and is still refused; %s", wantVer, manual)
	}
	exe, err := updateSelf()
	if err != nil {
		return fmt.Errorf("cannot find this binary (%v); %s", err, manual)
	}
	next, gotSHA, err := fetchBinary(ctx, cl, filepath.Dir(exe), goruntime.GOOS, goruntime.GOARCH, wantSHA)
	if err != nil {
		if target == nil && hasAPICode(err, api.CodeNotFound) && (serverOS != goruntime.GOOS || serverArch != goruntime.GOARCH) {
			return fmt.Errorf("the server's binary is for %s/%s and no %s/%s build is cached on the server: install a %s/%s build of version %s here by hand",
				orUnknown(serverOS), orUnknown(serverArch), goruntime.GOOS, goruntime.GOARCH, goruntime.GOOS, goruntime.GOARCH, wantVer)
		}
		return fmt.Errorf("cannot fetch the server's binary into %s (%v); %s", filepath.Dir(exe), err, manual)
	}
	marker := gotSHA
	if marker == "" && wantProto > 0 {
		marker = strconv.Itoa(wantProto)
	}
	if prev != "" && marker != "" && strings.EqualFold(prev, marker) {
		os.Remove(next)
		return fmt.Errorf("this binary came from the server (version %s) and is still refused; %s", wantVer, manual)
	}
	if err := updateCheck(ctx, next, wantVer, wantProto); err != nil {
		os.Remove(next)
		return fmt.Errorf("the server's binary does not start here (%v); %s", err, manual)
	}
	if err := os.Rename(next, exe); err != nil {
		os.Remove(next)
		return fmt.Errorf("cannot replace %s (%v); %s", exe, err, manual)
	}
	u.exe, u.marker = exe, marker
	u.log.Info("updated to the server's version " + wantVer + "; restarting")
	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return "an unknown platform"
	}
	return s
}

func fetchBinary(ctx context.Context, cl *api.Client, dir, goos, goarch, expectedSHA string) (string, string, error) {
	body, wantSHA, err := cl.GetBinaryForPlatform(ctx, goos, goarch)
	if err != nil {
		return "", "", err
	}
	defer body.Close()
	f, err := os.CreateTemp(dir, ".swarm-update-*")
	if err != nil {
		return "", "", err
	}
	tmp := f.Name()
	cleanup := func(err error) (string, string, error) {
		f.Close()
		os.Remove(tmp)
		return "", "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, maxBinaryBytes+1))
	if err != nil {
		return cleanup(err)
	}
	if n > maxBinaryBytes {
		return cleanup(fmt.Errorf("binary exceeds %d MiB limit", maxBinaryBytes>>20))
	}
	got := hex.EncodeToString(h.Sum(nil))
	if wantSHA == "" {
		return cleanup(errors.New("server response omitted " + api.HeaderBinarySHA + " header"))
	}
	if !strings.EqualFold(got, wantSHA) {
		return cleanup(fmt.Errorf("downloaded binary sha256 %s does not match server's %s", got, wantSHA))
	}
	if expectedSHA != "" && !strings.EqualFold(got, expectedSHA) {
		return cleanup(fmt.Errorf("downloaded binary sha256 %s does not match expected %s", got, expectedSHA))
	}
	if err := f.Chmod(0o755); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", "", err
	}
	return tmp, got, nil
}

// restart runs the replaced binary in this process, with the same arguments,
// so it works the same under the user service and when started by hand.
// It returns only if that failed.
func (u *updater) restart() error {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, updatedEnv+"=") })
	env = append(env, updatedEnv+"="+u.marker)
	return updateExec(u.exe, os.Args, env)
}
