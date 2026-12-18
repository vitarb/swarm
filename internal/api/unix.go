package api

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// unixPathMax is the longest socket path used as it is. The kernel's limit
// for a socket address is 108 bytes including the terminator.
const unixPathMax = 100

// ShortUnixPath returns an address for the Unix socket at path that fits the
// kernel's limit however deep path is: a state directory under a long home
// easily passes 108 bytes. A long path is reached through its directory held
// open, as /proc/self/fd/<n>/<name>. Call release when the address has been
// used (after bind or connect).
func ShortUnixPath(path string) (addr string, release func(), err error) {
	if len(path) <= unixPathMax {
		return path, func() {}, nil
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), filepath.Base(path)), func() { dir.Close() }, nil
}

// DialUnix connects to the Unix socket at path, of any length.
func DialUnix(ctx context.Context, path string) (net.Conn, error) {
	addr, release, err := ShortUnixPath(path)
	if err != nil {
		return nil, err
	}
	defer release()
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}

// ListenUnix listens on the Unix socket at path, of any length. The socket
// file is not removed when the listener closes (the address it was bound
// through may no longer mean the same directory); the caller removes path.
func ListenUnix(path string) (net.Listener, error) {
	addr, release, err := ShortUnixPath(path)
	if err != nil {
		return nil, err
	}
	defer release()
	l, err := net.Listen("unix", addr)
	if err != nil {
		return nil, err
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	return l, nil
}
