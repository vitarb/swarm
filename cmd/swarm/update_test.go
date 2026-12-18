package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

// TestNodeUpdate drives the updater against a fake server whose "binary"
// is a small script, with the node's own executable a file in a temporary
// directory. Nothing here replaces or runs a real swarm binary.
func TestNodeUpdate(t *testing.T) {
	health := api.Health{OK: true, Protocol: api.ProtocolVersion + 1, Version: "v9", OS: goruntime.GOOS, Arch: goruntime.GOARCH}
	nextProto := strconv.Itoa(api.ProtocolVersion + 1)
	binary := "#!/bin/sh\nif [ \"$2\" = \"--json\" ]; then echo '{\"version\":\"v9\",\"protocol\":" + nextProto + "}'; else echo swarm v9; fi\n"
	badSHA := false
	omitSHA := false
	missingCross := false
	var downloads atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case api.RouteHealth.Path:
			json.NewEncoder(w).Encode(health)
		case api.RouteBinary.Path:
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if missingCross && (health.OS != r.URL.Query().Get(api.ParamOS) || health.Arch != r.URL.Query().Get(api.ParamArch)) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(api.HeaderError, "1")
				w.WriteHeader(api.StatusForCode(api.CodeNotFound))
				json.NewEncoder(w).Encode(api.Error{Code: api.CodeNotFound, Message: "no binary available"})
				return
			}
			downloads.Add(1)
			sum := sha256.Sum256([]byte(binary))
			sha := hex.EncodeToString(sum[:])
			if badSHA {
				sha = strings.Repeat("0", 64)
			}
			if !omitSHA {
				w.Header().Set(api.HeaderBinarySHA, sha)
			}
			io.WriteString(w, binary)
		}
	}))
	defer hs.Close()

	dir := t.TempDir()
	exe := filepath.Join(dir, "swarm")
	const old = "the running build"
	oldSelf := updateSelf
	t.Cleanup(func() { updateSelf = oldSelf })
	updateSelf = func() (string, error) { return exe, nil }
	env := map[string]string{}
	u := &updater{server: hs.URL, token: "tok", getenv: func(k string) string { return env[k] }, log: slog.New(slog.DiscardHandler)}
	refused := func(want string) {
		t.Helper()
		if err := os.WriteFile(exe, []byte(old), 0o755); err != nil {
			t.Fatal(err)
		}
		err := u.update(context.Background(), nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
		if err != nil && strings.Contains(err.Error(), "tok") {
			t.Errorf("error leaked cluster token: %v", err)
		}
		if b, _ := os.ReadFile(exe); string(b) != old {
			t.Errorf("the executable was replaced: %q", b)
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 1 {
			t.Errorf("temporary files left behind: %d entries", len(entries))
		}
	}

	// Missing or invalid server protocol in health: refused (cannot bypass version --json).
	health.Protocol = 0
	refused("valid protocol version")
	// Same protocol: nothing to do.
	health.Protocol = api.ProtocolVersion
	refused("nothing to update")
	health.Protocol = api.ProtocolVersion + 1

	// Another platform without a cached build: tries platform endpoint, gets 404, reports manual instructions.
	health.Arch = "riscv64"
	missingCross = true
	refused("install a " + goruntime.GOOS + "/" + goruntime.GOARCH + " build of version v9 here by hand")
	// When a cached build for this worker's platform IS present on the cross-arch server, protocol-mismatch update succeeds!
	missingCross = false
	if err := os.WriteFile(exe, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := u.update(context.Background(), nil); err != nil {
		t.Fatalf("cross-arch protocol-mismatch update with cached binary: %v", err)
	}
	health.Arch = goruntime.GOARCH

	// Corrupted download (SHA-256 mismatch) or missing SHA header: refused before running it.
	badSHA = true
	refused("does not match server's")
	badSHA = false
	omitSHA = true
	refused("omitted " + api.HeaderBinarySHA)
	omitSHA = false

	// The server's binary does not start here, reports wrong version, fails --json, or reports wrong protocol.
	binary = "#!/bin/sh\nexit 3\n"
	refused("does not start here")
	binary = "#!/bin/sh\necho swarm v8-wrong\n"
	refused("want version \"v9\"")
	binary = "#!/bin/sh\nif [ \"$2\" = \"--json\" ]; then exit 2; else echo swarm v9; fi\n"
	refused("version --json")
	binary = "#!/bin/sh\nif [ \"$2\" = \"--json\" ]; then echo 'not-json'; else echo swarm v9; fi\n"
	refused("invalid JSON")
	binary = "#!/bin/sh\nif [ \"$2\" = \"--json\" ]; then echo '{\"version\":\"v9\",\"protocol\":1}'; else echo swarm v9; fi\n"
	refused("reported protocol 1")
	binary = "#!/bin/sh\nif [ \"$2\" = \"--json\" ]; then echo '{\"version\":\"v9\",\"protocol\":" + nextProto + "}'; else echo swarm v9; fi\n"

	// Nowhere to write it: must advise `nodes add` without leaking the token.
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := u.update(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "cannot fetch the server's binary into "+dir) ||
		!strings.Contains(err.Error(), "nodes add") || strings.Contains(err.Error(), "tok") {
		t.Errorf("unwritable: %v", err)
	}
	os.Chmod(dir, 0o755)

	// The update itself.
	if err := u.update(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(exe)
	if b, _ := os.ReadFile(exe); err != nil || string(b) != binary || info.Mode().Perm() != 0o755 || u.exe != exe {
		t.Fatalf("after the update: %q %v %v", b, info, err)
	}
	var execed []string
	oldExec := updateExec
	t.Cleanup(func() { updateExec = oldExec })
	updateExec = func(path string, args, envv []string) error {
		execed = append([]string{path}, envv...)
		return nil
	}
	sumBin := sha256.Sum256([]byte(binary))
	binSHA := hex.EncodeToString(sumBin[:])
	u.restart()
	if len(execed) == 0 || execed[0] != exe || !strings.Contains(strings.Join(execed, "\n"), "\n"+updatedEnv+"="+binSHA) {
		t.Errorf("restarted as %q, want %s=%s", execed, updatedEnv, binSHA)
	}

	// The updated process is refused again for the exact same binary SHA: no second try.
	env[updatedEnv] = binSHA
	refused("this binary came from the server (version v9) and is still refused")

	// When the server's cached binary is replaced with a fixed build (new SHA) for
	// the same protocol, the worker recovers cleanly instead of staying permanently wedged!
	binary = "#!/bin/sh\n# fixed\nif [ \"$2\" = \"--json\" ]; then echo '{\"version\":\"v9\",\"protocol\":" + nextProto + "}'; else echo swarm v9; fi\n"
	if err := os.WriteFile(exe, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := u.update(context.Background(), nil); err != nil {
		t.Fatalf("recovery after server replaced cached binary for same protocol failed: %v", err)
	}

	// Same-protocol SHA-triggered update: downloads matching platform binary
	// and sets SWARM_NODE_UPDATED to its SHA-256.
	env[updatedEnv] = ""
	curProto := strconv.Itoa(api.ProtocolVersion)
	binary = "#!/bin/sh\nif [ \"$2\" = \"--json\" ]; then echo '{\"version\":\"9b64ed9-dirty\",\"protocol\":" + curProto + "}'; else echo swarm 9b64ed9-dirty; fi\n"
	sum := sha256.Sum256([]byte(binary))
	wantSHA := hex.EncodeToString(sum[:])
	target := &api.BinaryInfo{Version: "9b64ed9-dirty", SHA256: wantSHA, OS: goruntime.GOOS, Arch: goruntime.GOARCH}
	if err := os.WriteFile(exe, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := u.update(context.Background(), target); err != nil {
		t.Fatalf("same-protocol SHA update: %v", err)
	}
	execed = nil
	u.restart()
	if !strings.Contains(strings.Join(execed, "\n"), "\n"+updatedEnv+"="+wantSHA) {
		t.Errorf("SHA restart env missing %s=%s: %q", updatedEnv, wantSHA, execed)
	}
	// Anti-loop guard refuses a second update to the exact same SHA.
	env[updatedEnv] = wantSHA
	if err := u.update(context.Background(), target); err == nil || !strings.Contains(err.Error(), "still refused") {
		t.Errorf("same-SHA anti-loop guard failed: %v", err)
	}
}
