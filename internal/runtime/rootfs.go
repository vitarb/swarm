package runtime

import (
	"bufio"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
)

// etcFiles are the host /etc entries a worker needs on any of the common
// distros; missing ones are skipped. /etc/resolv.conf is handled separately
// (see effectiveResolvConf) and /etc/ssl/certs by etcBinds.
var etcFiles = []string{
	"/etc/passwd",
	"/etc/group",
	"/etc/nsswitch.conf",
	"/etc/hosts",
	"/etc/localtime",
	"/etc/protocols",
	"/etc/services",
	"/etc/gai.conf",
	"/etc/ld.so.cache",
	"/etc/ld.so.conf",
	"/etc/ld.so.conf.d",
	"/etc/alternatives",
	"/etc/crypto-policies", // Fedora / RHEL / Rocky / Alma: OpenSSL config includes
	"/etc/static",          // NixOS: targets of the immutable /etc symlinks
	"/etc/ssl/cert.pem",
	"/etc/ssl/openssl.cnf",
	"/etc/ca-certificates",
	"/etc/ca-certificates.conf",
	"/etc/pki",
	"/var/lib/ca-certificates",
}

const resolvedUpstream = "/run/systemd/resolve/resolv.conf"

// systemBinds mirrors the host's /usr, the top-level directories that are
// either merged-/usr symlinks or real directories, and the Nix and Guix
// stores, all read-only.
func systemBinds(root string) []string {
	var args []string
	if isDir(filepath.Join(root, "usr")) {
		args = append(args, "--ro-bind", filepath.Join(root, "usr"), "/usr")
	}
	for _, name := range []string{"bin", "sbin", "lib", "lib64", "lib32"} {
		p := filepath.Join(root, name)
		if target, err := os.Readlink(p); err == nil {
			args = append(args, "--symlink", target, "/"+name)
		} else if isDir(p) {
			args = append(args, "--ro-bind", p, "/"+name)
		}
	}
	for _, store := range []string{"nix/store", "gnu/store"} {
		if p := filepath.Join(root, store); isDir(p) {
			args = append(args, "--ro-bind", p, "/"+store)
		}
	}
	return args
}

// runStoreBinds are NixOS's and Guix's system profiles. They live under
// /run, so they must be mounted after the tmpfs on /run or it hides them.
func runStoreBinds(root string) []string {
	var args []string
	for _, store := range []string{"run/current-system/sw", "run/current-system/profile"} {
		if p := filepath.Join(root, store); isDir(p) {
			args = append(args, "--ro-bind", p, "/"+store)
		}
	}
	return args
}

func etcBinds(resolv string) []string {
	var args []string
	for _, p := range etcFiles {
		args = append(args, "--ro-bind-try", p, p)
	}
	// Fedora/RHEL: /etc/ssl/certs -> ../pki/tls/certs, whose entries are
	// relative links (../../ca-trust/…). Recreating the symlink keeps their
	// depth right; binding the target would flatten it and break them.
	if target, err := os.Readlink("/etc/ssl/certs"); err == nil && strings.Contains("/"+target, "/pki/") {
		args = append(args, "--symlink", target, "/etc/ssl/certs")
	} else {
		args = append(args, "--ro-bind-try", "/etc/ssl/certs", "/etc/ssl/certs")
	}
	if resolv != "" {
		args = append(args, "--ro-bind", resolv, "/etc/resolv.conf")
	}
	return args
}

// effectiveResolvConf picks the resolv.conf to show the worker. Host
// loopback is unreachable from the private network namespace, so a file
// that names only a loopback stub (systemd-resolved's 127.0.0.53) would
// leave the worker without DNS; resolved's upstream list is used instead.
// It returns the file and its usable nameservers.
func effectiveResolvConf() (string, []string) {
	return chooseResolvConf("/etc/resolv.conf", resolvedUpstream)
}

func chooseResolvConf(etc, upstream string) (string, []string) {
	all, etcOK := nameservers(etc)
	if remote := nonLoopback(all); etcOK && len(remote) > 0 {
		return etc, remote
	}
	if up, ok := nameservers(upstream); ok {
		if remote := nonLoopback(up); len(remote) > 0 {
			return upstream, remote
		}
	}
	if etcOK {
		return etc, all
	}
	return "", nil
}

// nameservers parses the nameserver lines; ok is false when the file cannot
// be read (missing, or a dangling symlink).
func nameservers(path string) (servers []string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		addr, _, _ := strings.Cut(fields[1], "%") // drop an IPv6 zone
		if _, err := netip.ParseAddr(addr); err == nil {
			servers = append(servers, addr)
		}
	}
	return servers, true
}

func nonLoopback(servers []string) []string {
	var out []string
	for _, s := range servers {
		if a, err := netip.ParseAddr(s); err == nil && !a.IsLoopback() {
			out = append(out, s)
		}
	}
	return out
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
