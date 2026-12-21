package runtime

import (
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// HostTools is the node's offer of host toolchains, caches and single
// binaries to its workers.
type HostTools struct {
	Toolchains    bool     // mount the toolchain directories found on this host
	Caches        bool     // share the package caches found on this host, read-write
	AllowBinaries []string // host binaries exposed by name at /opt/allowed-bin
	ROMounts      []string // extra host paths mounted read-only (src or src:target)
}

// Mounts are what HostTools contribute to a Sandbox.
type Mounts struct {
	Binds           []Bind
	PathDirs        []string
	PrependPathDirs []string
	Env             map[string]string
}

// Apply adds m to s.
func (m Mounts) Apply(s *Sandbox) {
	s.Binds = append(s.Binds, m.Binds...)
	s.PathDirs = append(s.PathDirs, m.PathDirs...)
	s.PrependPathDirs = append(s.PrependPathDirs, m.PrependPathDirs...)
	if len(m.Env) > 0 && s.Env == nil {
		s.Env = map[string]string{}
	}
	for k, v := range m.Env {
		if _, set := s.Env[k]; !set {
			s.Env[k] = v
		}
	}
}

// Toolchain candidates; "~" is the node user's home. They are mounted
// outside /worker so the worker's own home stays private and disposable.
// Raw ~/.local/bin is never mounted: it is a grab bag.
var toolchainDirs = []string{"~/.cargo/bin", "~/.rustup", "~/go/bin", "/usr/lib/rustup", "/usr/lib/jvm", "/usr/local/go"}

// cargoHome is the sandbox's CARGO_HOME. Cargo finds its registry and git
// caches only under CARGO_HOME, and the host's ~/.cargo also holds its
// config (a rustc-wrapper the sandbox may lack) and its installed binaries,
// so the caches get a CARGO_HOME of their own.
const cargoHome = "/opt/caches/cargo"

// cacheDirs are the package caches shared read-write, so installs and
// builds inside the sandbox are as fast as on the host and one agent's
// downloads serve the next. Go, uv, pip and npm lock or write their caches
// atomically, so agents and the host can share them; cargo's download lock
// lives in CARGO_HOME, so two agents fetching the same new crate at the same
// moment are not serialized (rare; a rerun fixes it). Each tool finds its
// cache through env, set to value (the mount when empty).
var cacheDirs = []struct{ src, dst, env, value string }{
	{"~/go/pkg/mod", "/opt/caches/gomod", "GOMODCACHE", ""},
	{"~/.cache/go-build", "/opt/caches/gobuild", "GOCACHE", ""},
	{"~/.cache/ccache", "/opt/caches/ccache", "CCACHE_DIR", ""},
	{"~/.cargo/registry", cargoHome + "/registry", "CARGO_HOME", cargoHome},
	{"~/.cargo/git", cargoHome + "/git", "CARGO_HOME", cargoHome},
	{"~/.cache/uv", "/opt/caches/uv", "UV_CACHE_DIR", ""},
	{"~/.cache/pip", "/opt/caches/pip", "PIP_CACHE_DIR", ""},
	{"~/.npm", "/opt/caches/npm", "npm_config_cache", ""},
}

// CCacheWrapperDir returns the host's ccache compiler-wrapper symlink directory
// (/usr/lib/ccache/bin on Arch, /usr/lib/ccache on Debian/Ubuntu/Fedora) when
// ccache is installed and exposes at least one C/C++ compiler wrapper.
func CCacheWrapperDir() string {
	if _, err := exec.LookPath("ccache"); err != nil {
		return ""
	}
	for _, dir := range []string{"/usr/lib/ccache/bin", "/usr/lib/ccache"} {
		if !isDir(dir) {
			continue
		}
		for _, cc := range []string{"gcc", "cc", "clang"} {
			if _, err := os.Stat(filepath.Join(dir, cc)); err == nil {
				return dir
			}
		}
	}
	return ""
}

// RunBuildCacheMounts returns sandbox mounts and environment for a node-local,
// run-scoped compiler object cache (ccache + go-build) stored under runCacheDir.
// Leaf directories are created on demand; ccache wrappers are prepended to PATH
// only when ccache is installed on the host.
func RunBuildCacheMounts(runCacheDir string) Mounts {
	if runCacheDir == "" {
		return Mounts{}
	}
	m := Mounts{Env: map[string]string{}}
	goDir := filepath.Join(runCacheDir, "go-build")
	if err := os.MkdirAll(goDir, 0o700); err == nil {
		m.Binds = append(m.Binds, Bind{Source: goDir, Target: "/opt/caches/gobuild", Writable: true})
		m.Env["GOCACHE"] = "/opt/caches/gobuild"
	}
	if wrap := CCacheWrapperDir(); wrap != "" {
		ccDir := filepath.Join(runCacheDir, "ccache")
		if err := os.MkdirAll(ccDir, 0o700); err == nil {
			m.Binds = append(m.Binds, Bind{Source: ccDir, Target: "/opt/caches/ccache", Writable: true})
			m.Env["CCACHE_DIR"] = "/opt/caches/ccache"
			m.Env["CCACHE_TEMPDIR"] = "/tmp/ccache-tmp"
			m.PrependPathDirs = append(m.PrependPathDirs, wrap)
		}
	}
	if len(m.Env) == 0 {
		m.Env = nil
	}
	return m
}

// Mounts resolves the offer on this host. Anything missing is skipped.
func (h HostTools) Mounts() Mounts {
	home, _ := os.UserHomeDir()
	return h.mounts(home, os.Getenv("PATH"))
}

func (h HostTools) mounts(home, hostPATH string) Mounts {
	m := Mounts{Env: map[string]string{}}
	taken := map[string]bool{}
	add := func(src, dst string, writable bool) bool {
		if taken[dst] {
			return false
		}
		taken[dst] = true
		m.Binds = append(m.Binds, Bind{Source: src, Target: dst, Writable: writable})
		return true
	}
	if h.Toolchains {
		for i, raw := range toolchainDirs {
			dir, ok := hostDir(raw, home)
			if !ok {
				continue
			}
			// /usr is already visible at the same path: only PATH is needed.
			if strings.HasPrefix(dir, "/usr/") {
				for _, bin := range []string{filepath.Join(dir, "bin"), filepath.Join(dir, "default", "bin")} {
					if isDir(bin) {
						m.PathDirs = append(m.PathDirs, bin)
					}
				}
				continue
			}
			var dst string
			switch {
			case strings.Contains(raw, "rustup"):
				dst = "/opt/toolchains/rustup"
				m.Env["RUSTUP_HOME"] = dst // the cargo/rustc proxies find their toolchains here
			case strings.Contains(raw, "cargo") && filepath.Base(dir) == "bin":
				dst = "/opt/toolchains/cargo-bin"
			case strings.Contains(raw, "go") && filepath.Base(dir) == "bin":
				dst = "/opt/toolchains/go-bin"
			default:
				dst = "/opt/toolchains/tc-" + strconv.Itoa(i) + "-" + filepath.Base(dir)
			}
			if !add(dir, dst, false) {
				continue
			}
			switch {
			case filepath.Base(dir) == "bin":
				m.PathDirs = append(m.PathDirs, dst)
			case isDir(filepath.Join(dir, "bin")):
				m.PathDirs = append(m.PathDirs, dst+"/bin")
			}
		}
	}
	if h.Caches {
		for _, c := range cacheDirs {
			dir, ok := hostDir(c.src, home)
			if !ok || strings.HasPrefix(dir, "/usr/") || !add(dir, c.dst, true) {
				continue
			}
			m.Env[c.env] = cmp.Or(c.value, c.dst)
		}
		// uv hard-links from its cache, which cannot cross the sandbox's
		// mounts; it falls back to copying with a warning on every install.
		if _, ok := m.Env["UV_CACHE_DIR"]; ok {
			m.Env["UV_LINK_MODE"] = "copy"
		}
		if _, ok := m.Env["CCACHE_DIR"]; ok {
			m.Env["CCACHE_TEMPDIR"] = "/tmp/ccache-tmp"
			if wrap := CCacheWrapperDir(); wrap != "" {
				m.PrependPathDirs = append(m.PrependPathDirs, wrap)
			}
		}
	}
	// Search the node's PATH plus ~/.local/bin, where uv and friends install
	// themselves.
	search := hostPATH
	if local := filepath.Join(home, ".local", "bin"); home != "" && !strings.Contains(":"+search+":", ":"+local+":") {
		search += ":" + local
	}
	allowed := false
	for _, name := range h.AllowBinaries {
		if name == "" || strings.Contains(name, "/") {
			continue
		}
		bin, ok := findBinary(name, search)
		if !ok {
			continue
		}
		// Already on the sandbox's PATH through the /usr bind.
		if d := filepath.Dir(bin); d == "/usr/bin" || d == "/usr/local/bin" {
			continue
		}
		if add(bin, "/opt/allowed-bin/"+name, false) {
			allowed = true
		}
	}
	if allowed {
		m.PathDirs = append(m.PathDirs, "/opt/allowed-bin")
	}
	for _, entry := range h.ROMounts {
		rawSrc, rawDst, hasDst := strings.Cut(entry, ":")
		if rawSrc == "" {
			continue
		}
		src := rawSrc
		if rest, ok := strings.CutPrefix(src, "~/"); ok {
			if home == "" {
				continue
			}
			src = filepath.Join(home, rest)
		}
		if !filepath.IsAbs(src) {
			continue
		}
		real, err := filepath.EvalSymlinks(src)
		if err != nil {
			continue
		}
		if _, err := os.Stat(real); err != nil {
			continue
		}
		dst := src
		if hasDst {
			if !filepath.IsAbs(rawDst) {
				continue
			}
			dst = filepath.Clean(rawDst)
		}
		add(real, dst, false)
	}
	if len(m.Env) == 0 {
		m.Env = nil
	}
	return m
}

// hostDir expands "~" and resolves symlinks; ok only for an existing directory.
func hostDir(raw, home string) (string, bool) {
	if rest, ok := strings.CutPrefix(raw, "~/"); ok {
		if home == "" {
			return "", false
		}
		raw = filepath.Join(home, rest)
	}
	dir, err := filepath.EvalSymlinks(raw)
	if err != nil || !isDir(dir) {
		return "", false
	}
	return dir, true
}

// findBinary looks name up on search and resolves it to the real file, so
// the mount does not depend on a symlink the sandbox cannot see.
func findBinary(name, search string) (string, bool) {
	for _, dir := range filepath.SplitList(search) {
		if dir == "" {
			continue
		}
		p, err := exec.LookPath(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		if st, err := os.Stat(real); err == nil && st.Mode().IsRegular() {
			return real, true
		}
	}
	return "", false
}
