package runtime

import (
	"archive/zip"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// These run real tools in the real sandbox, with a temporary directory as
// the host home whose caches are shared. Nothing touches the real caches.

func fakeCacheHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, c := range cacheDirs {
		if err := os.MkdirAll(filepath.Join(home, strings.TrimPrefix(c.src, "~/")), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// Every cache is writable from inside, and what is written lands in the
// host's cache.
func TestCachesWritable(t *testing.T) {
	requireSandbox(t)
	t.Parallel()
	home := fakeCacheHome(t)
	s := testSandbox(t, "/bin/sh", "-c", `
for v in GOMODCACHE GOCACHE CCACHE_DIR UV_CACHE_DIR PIP_CACHE_DIR npm_config_cache; do
	eval d=\$$v
	touch "$d/probe" && echo "$v ok"
done
touch "$CARGO_HOME/registry/probe" "$CARGO_HOME/git/probe" "$CARGO_HOME/.package-cache" && echo "CARGO_HOME ok"
`)
	HostTools{Caches: true}.mounts(home, "").Apply(&s)
	out, errOut, code := runSandbox(t, s, "")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	for _, v := range []string{"GOMODCACHE", "GOCACHE", "CCACHE_DIR", "UV_CACHE_DIR", "PIP_CACHE_DIR", "npm_config_cache", "CARGO_HOME"} {
		if !strings.Contains(out, v+" ok\n") {
			t.Errorf("%s not writable: %s %s", v, out, errOut)
		}
	}
	for _, c := range cacheDirs {
		if _, err := os.Stat(filepath.Join(home, strings.TrimPrefix(c.src, "~/"), "probe")); err != nil {
			t.Errorf("%s: %v", c.src, err)
		}
	}
}

// cargo and rustc keep working with the caches' own CARGO_HOME: the
// toolchains come from the real host (read-only), the caches from the fake
// home.
func TestCargoInSandbox(t *testing.T) {
	requireSandbox(t)
	lookOrSkip(t, "cargo")
	t.Parallel()
	realHome, _ := os.UserHomeDir()
	if out, err := exec.Command("cargo", "--version").CombinedOutput(); err != nil {
		t.Skipf("cargo does not run on this host: %v %s", err, out)
	}
	s := testSandbox(t, "/bin/sh", "-c", `
cargo --version && rustc --version && test -w "$CARGO_HOME" &&
cargo new -q --vcs none /tmp/hello && cd /tmp/hello && cargo build -q --offline && ./target/debug/hello`)
	HostTools{Toolchains: true}.mounts(realHome, os.Getenv("PATH")).Apply(&s)
	HostTools{Caches: true}.mounts(fakeCacheHome(t), "").Apply(&s)
	out, errOut, code := runSandbox(t, s, "")
	if code != 0 || !strings.Contains(out, "cargo ") || !strings.Contains(out, "Hello, world!") {
		t.Fatalf("exit %d:\n%s\n%s", code, out, errOut)
	}
}

// uv installs from its shared cache without a warning: the cache and the
// workspace are different mounts, where it cannot hard-link.
func TestUVInSandbox(t *testing.T) {
	requireSandbox(t)
	lookOrSkip(t, "uv", "python3")
	t.Parallel()
	wheels := t.TempDir()
	writeWheel(t, filepath.Join(wheels, "swarmprobe-1.0-py3-none-any.whl"))
	s := testSandbox(t, "/bin/sh", "-c", `
uv venv -q --offline /workspace/.venv && uv pip install --offline --python /workspace/.venv/bin/python /inputs/swarmprobe-1.0-py3-none-any.whl &&
/workspace/.venv/bin/python -c 'import swarmprobe; print(swarmprobe.X)'`)
	s.Inputs = wheels
	HostTools{Caches: true}.mounts(fakeCacheHome(t), "").Apply(&s)
	out, errOut, code := runSandbox(t, s, "")
	if code != 0 || out != "42\n" {
		t.Fatalf("exit %d:\n%s\n%s", code, out, errOut)
	}
	if strings.Contains(strings.ToLower(errOut), "warn") {
		t.Errorf("uv warned:\n%s", errOut)
	}
}

// TestCCacheInSandbox verifies that ccache wrappers precede /usr/bin on PATH
// and produce real compiler object cache hits across two isolated sandboxes
// sharing a run-scoped build cache directory.
func TestCCacheInSandbox(t *testing.T) {
	requireSandbox(t)
	lookOrSkip(t, "ccache", "gcc")
	wrap := CCacheWrapperDir()
	if wrap == "" {
		t.Skip("no ccache compiler wrapper directory on this host")
	}
	t.Parallel()
	runCache := t.TempDir()
	mounts := RunBuildCacheMounts(runCache)
	src := "int add(int a, int b) { return a + b; }\n"

	runOnce := func() string {
		s := testSandbox(t, "/bin/sh", "-c", `
set -eu
cat > /workspace/add.c <<'EOF'
`+src+`EOF
which gcc
gcc -O2 -c /workspace/add.c -o /workspace/add.o
test -s /workspace/add.o
ccache --print-stats
`)
		mounts.Apply(&s)
		out, errOut, code := runSandbox(t, s, "")
		if code != 0 {
			t.Fatalf("ccache sandbox failed (exit %d):\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
		}
		return out
	}

	out1 := runOnce()
	if !strings.Contains(out1, wrap+"/gcc") {
		t.Fatalf("expected gcc to resolve through %s ahead of /usr/bin; got:\n%s", wrap, out1)
	}
	out2 := runOnce()
	// ccache --print-stats prints "direct_cache_hit\t1" (or "cache_hit_direct") on second run.
	hasHit := false
	for _, ln := range strings.Split(out2, "\n") {
		if (strings.HasPrefix(ln, "direct_cache_hit\t") || strings.HasPrefix(ln, "preprocessed_cache_hit\t") || strings.HasPrefix(ln, "cache_hit_direct\t")) &&
			!strings.HasSuffix(strings.TrimSpace(ln), "\t0") {
			hasHit = true
			break
		}
	}
	if !hasHit {
		t.Fatalf("expected ccache hit on second sandbox build; stats:\n%s", out2)
	}

	// Concurrent writers sharing runCache must succeed cleanly, modified source
	// must invalidate, and a separate run cache must have zero hits.
	runConcurrent := func(runDir, body string) (string, error) {
		s := testSandbox(t, "/bin/sh", "-c", `
set -eu
cat > /workspace/main.c <<'EOF'
`+body+`EOF
gcc -O2 /workspace/main.c -o /workspace/main
/workspace/main
ccache --print-stats
`)
		RunBuildCacheMounts(runDir).Apply(&s)
		out, errOut, code := runSandbox(t, s, "")
		if code != 0 {
			return "", fmt.Errorf("exit %d: stdout=%s stderr=%s", code, out, errOut)
		}
		return out, nil
	}
	progV1 := "#include <stdio.h>\nint main(void){ puts(\"V1\"); return 0; }\n"
	progV2 := "#include <stdio.h>\nint main(void){ puts(\"V2\"); return 0; }\n"
	var wg sync.WaitGroup
	errs := make([]error, 2)
	outs := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			outs[idx], errs[idx] = runConcurrent(runCache, progV1)
		}(i)
	}
	wg.Wait()
	for i := 0; i < 2; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent writer %d failed: %v", i, errs[i])
		}
		if !strings.Contains(outs[i], "V1") {
			t.Fatalf("concurrent writer %d wrong output:\n%s", i, outs[i])
		}
	}
	outV2, err := runConcurrent(runCache, progV2)
	if err != nil || !strings.Contains(outV2, "V2") {
		t.Fatalf("modified source must invalidate ccache cleanly: err=%v out=%s", err, outV2)
	}
	otherRun := t.TempDir()
	outOther, err := runConcurrent(otherRun, progV1)
	if err != nil {
		t.Fatalf("separate run cache failed: %v", err)
	}
	for _, ln := range strings.Split(outOther, "\n") {
		if (strings.HasPrefix(ln, "direct_cache_hit\t") || strings.HasPrefix(ln, "preprocessed_cache_hit\t") || strings.HasPrefix(ln, "cache_hit_direct\t")) &&
			!strings.HasSuffix(strings.TrimSpace(ln), "\t0") {
			t.Fatalf("separate run cache must have zero hits; stats:\n%s", outOther)
		}
	}
}

// writeWheel writes the smallest wheel uv installs: a module and the
// metadata files.
func writeWheel(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z := zip.NewWriter(f)
	for name, body := range map[string]string{
		"swarmprobe.py":                     "X = 42\n",
		"swarmprobe-1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: swarmprobe\nVersion: 1.0\n",
		"swarmprobe-1.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nGenerator: swarm-test\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
		"swarmprobe-1.0.dist-info/RECORD":   "swarmprobe.py,,\nswarmprobe-1.0.dist-info/METADATA,,\nswarmprobe-1.0.dist-info/WHEEL,,\nswarmprobe-1.0.dist-info/RECORD,,\n",
	} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
}
