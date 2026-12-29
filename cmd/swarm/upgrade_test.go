package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/install"
)

// Exercise the actual HTTP client, redirect policy, gzip and tar readers,
// checksum comparison, file mode, and version subprocess without GitHub.
type githubTestTransport struct{ srv *httptest.Server }

func (tr githubTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Host = tr.srv.Listener.Addr().String()
	return tr.srv.Client().Transport.RoundTrip(r)
}

func releaseServer(t *testing.T, h http.Handler) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	old := releaseClient
	releaseClient = &http.Client{Transport: githubTestTransport{srv}, CheckRedirect: old.CheckRedirect}
	t.Cleanup(func() { releaseClient = old; srv.Close() })
}

func testArchive(t *testing.T, path, body string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	if err := w.WriteHeader(&tar.Header{Name: path, Mode: 0755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestUpgradeStage(t *testing.T) {
	const base = "/vitarb/swarm/releases/"
	pkg := "swarm_v0.3.0_linux_" + runtime.GOARCH
	for _, tc := range []struct {
		name, path, version string
		corruption          bool
		want                string
	}{
		{"ok", pkg + "/swarm", "v0.3.0", false, ""},
		{"mismatch", pkg + "/swarm", "v0.4.0", false, "want version"},
		{"bad hash", pkg + "/swarm", "v0.3.0", true, "SHA-256 mismatch"},
		{"unexpected path", "../swarm", "v0.3.0", false, "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			data := testArchive(t, tc.path, "#!/bin/sh\necho swarm "+tc.version+"\n")
			sum := sha256.Sum256(data)
			if tc.corruption {
				sum[0]++
			}
			mux := http.NewServeMux()
			mux.HandleFunc(base+"latest/download/SHA256SUMS.txt", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://assets.example.org/manifest", http.StatusFound)
			})
			mux.HandleFunc("/manifest", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "%x  %s.tar.gz\n", sum, pkg)
			})
			mux.HandleFunc(base+"download/v0.3.0/"+pkg+".tar.gz", func(w http.ResponseWriter, r *http.Request) {
				w.Write(data)
			})
			releaseServer(t, mux)
			asset, err := resolveRelease(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			path, err := asset.stage(t.Context(), dir)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if filepath.Dir(path) != dir {
					t.Fatalf("staged in %q", path)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, expected %q", err, tc.want)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("stage debris: %+v, %v", entries, err)
			}
		})
	}
}

func TestUpgradeRejectsInvalidManifest(t *testing.T) {
	line := fmt.Sprintf("%064x  swarm_v0.2.1_linux_%s.tar.gz\n", 1, runtime.GOARCH)
	for name, manifest := range map[string]string{
		"wrong pin":      strings.Replace(line, "v0.2.1", "v0.2.2", 1),
		"invalid digest": line[1:],
		"duplicate":      line + line,
		"missing":        "",
		"oversize":       line + strings.Repeat(" ", 65536),
		"traversal":      strings.Replace(line, "v0.2.1", "../v0.2.1", 1),
	} {
		t.Run(name, func(t *testing.T) {
			releaseServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, manifest) }))
			if _, err := resolveRelease(t.Context(), "v0.2.1"); err == nil {
				t.Fatal("accepted bad manifest")
			}
		})
	}
}

func TestUpgradeCheck(t *testing.T) {
	m := newMachine(t, t.TempDir())
	releaseServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vitarb/swarm/releases/download/v0.1.0/SHA256SUMS.txt" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		fmt.Fprintf(w, "%064x  swarm_v0.1.0_linux_%s.tar.gz\n", 1, runtime.GOARCH)
	}))
	if code, out := m.sh("upgrade", "--check", "--version", "v0.1.0"); code != 0 || !strings.Contains(out, "v0.1.0") {
		t.Fatalf("check: %d %s", code, out)
	}
	if entries, err := os.ReadDir(m.home); err != nil || len(entries) != 0 {
		t.Fatalf("check changed state: %+v, %v", entries, err)
	}
	for _, bad := range []string{"", "v0.0.9", "../latest", "v1.2.3-rc1", "v0.2", "v03.0.0"} {
		if code, out := m.sh("upgrade", "--version", bad); code != exitUsage {
			t.Fatalf("tag %s: %d %s", bad, code, out)
		}
	}
	if code, out := m.sh("upgrade"); code != exitError {
		t.Fatalf("external install: %d %s", code, out)
	}
	if slices.Compare(releaseParts("v0.10.0"), releaseParts("v0.9.1")) <= 0 {
		t.Fatal("lexicographic version comparison")
	}
}

func TestUpgradeIdle(t *testing.T) {
	// Supply real processes for /proc executable and argv verification.
	// Each blocks in a shell builtin until its input closes.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "server"), []byte("read done\n"), 0600); err != nil {
		t.Fatal(err)
	}
	start := func(args ...string) int {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", args...)
		cmd.Dir = dir
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stdin.Close(); cmd.Wait() })
		return cmd.Process.Pid
	}
	server, custom := start("server"), start("server", "--no-node")
	old := installBinary
	installBinary = func() (string, error) { return "/bin/sh", nil }
	t.Cleanup(func() { installBinary = old })
	for _, test := range []string{"active", "updating", "invalid", "unexpected pid", "custom", "autostart disabled", "unavailable", "enrolled", "node service", "pending upload", "idle", "stopped"} {
		t.Run(test, func(t *testing.T) {
			m := newMachine(t, t.TempDir())
			mux := http.NewServeMux()
			mux.HandleFunc(api.RouteHealth.Pattern(), func(w http.ResponseWriter, r *http.Request) {
				h := api.Health{OK: true, Protocol: api.ProtocolVersion, PID: server}
				if test == "custom" {
					h.PID = custom
				}
				if test == "invalid" {
					http.Error(w, "unavailable", 502)
					return
				}
				if test == "unexpected pid" {
					h.PID = 0
				}
				json.NewEncoder(w).Encode(h)
			})
			mux.HandleFunc(api.RouteNodes.Pattern(), func(w http.ResponseWriter, r *http.Request) {
				if test == "unavailable" {
					http.Error(w, "unavailable", 502)
					return
				}
				n := api.NodeView{ID: "remote", Updating: test == "updating"}
				if test == "active" {
					n.Attempts = 1
					n.Waiting = 1
				}
				json.NewEncoder(w).Encode([]api.NodeView{n})
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			m.file(m.conf(), fmt.Sprintf("[client]\nserver = %q\n", srv.URL))
			switch test {
			case "enrolled":
				m.file(m.nodeToken(), "unused")
			case "node service":
				m.file(install.UnitFile(m.env, m.home, install.NodeUnitName()), "managed")
			case "pending upload":
				m.file(filepath.Join(config.StateDir(m.env), "node", "attempts", "a", "item"), "test")
			case "stopped":
				srv.Close()
			case "autostart disabled":
				m.vars["SWARM_NO_AUTOSTART"] = "1"
				if _, err := managedRestart(&cli{env: m.env}, "/bin/sh"); err == nil || !strings.Contains(err.Error(), "SWARM_NO_AUTOSTART") {
					t.Fatalf("expected restart refusal, got %v", err)
				}
				return
			}
			_, err := idleServer(&cli{env: m.env})
			if ok := test == "idle" || test == "stopped"; ok != (err == nil) {
				t.Fatalf("expected idle=%t, got %v", ok, err)
			}
		})
	}
}

func TestUpgradeServiceState(t *testing.T) {
	m, c, _ := managedMachine(t)
	m.file(m.conf(), fmt.Sprintf("[client]\nserver = %q\n", unusedURL(t)))
	m.file(install.UnitFile(m.env, m.home, config.AppName+".service"), "unit")
	for _, state := range []string{"active", "activating", "failed", "inactive", "unknown", ""} {
		installRun = func(_ context.Context, cmd install.Cmd) ([]byte, error) {
			if cmd.Path != "systemctl" || !slices.Contains(cmd.Args, "ActiveState") {
				t.Fatalf("unexpected command %+v", cmd)
			}
			if state == "" {
				return nil, os.ErrPermission
			}
			return []byte(state + "\n"), nil
		}
		_, err := idleServer(c)
		if ok := state == "failed" || state == "inactive"; ok != (err == nil) {
			t.Fatalf("state %q: expected idle=%v, got %v", state, ok, err)
		}
	}
}

func TestUpgradeManaged(t *testing.T) {
	m, c, old := managedMachine(t)
	path := placeRelease(t, c, old).Binary

	// Upgrade a bootstrap-managed executable through the whole CLI flow.
	const tag = "v0.2.99"
	pkg := "swarm_" + tag + "_linux_" + runtime.GOARCH
	newBody := "#!/bin/sh\necho swarm " + tag + "\n"
	data := testArchive(t, pkg+"/swarm", newBody)
	releaseServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vitarb/swarm/releases/download/" + tag + "/SHA256SUMS.txt":
			fmt.Fprintf(w, "%x  %s.tar.gz\n", sha256.Sum256(data), pkg)
		case "/vitarb/swarm/releases/download/" + tag + "/" + pkg + ".tar.gz":
			w.Write(data)
		default:
			t.Errorf("unexpected download %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	if code, out := m.sh("upgrade", "--version", tag); code != 0 || m.read(path) != newBody {
		t.Fatalf("upgrade: %d %s", code, out)
	}
	r, err := managedReceipt(c)
	if err != nil || r.Version != tag {
		t.Fatalf("installed receipt: %+v / %v", r, err)
	}
	before := m.read(receiptPath(c))

	// The first restart fails. A second restart must run the restored
	// version. The receipt must still point to that version too.
	var restarted []string
	err = replaceManaged(c, old, "v0.2.0", func(c *cli, binary string) (func() error, error) {
		if unlock, err := lockInstallation(c); err == nil {
			unlock()
			t.Fatal("restart preflight ran outside the install lock")
		}
		return func() error {
			restarted = append(restarted, m.read(binary))
			if len(restarted) == 1 {
				return fmt.Errorf("startup failed")
			}
			return nil
		}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "startup failed") || !slices.Equal(restarted, []string{m.read(old), newBody}) || m.read(path) != newBody || m.read(receiptPath(c)) != before {
		t.Fatalf("failed rollback: %v, restart sequence %q", err, restarted)
	}
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 1 {
		t.Fatalf("upgrade debris: %+v / %v", files, err)
	}

	m.file(path, "user installed something else")
	if code, out := m.sh("upgrade", "--version", tag); code != exitError || !strings.Contains(out, "changed") || m.read(path) != "user installed something else" {
		t.Fatalf("unmanaged replacement: %d %s", code, out)
	}
}
