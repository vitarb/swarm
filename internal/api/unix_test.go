package api

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A socket deeper than the kernel's 108-byte address limit must still be
// listened on and dialled: a state directory under a long home gets there.
func TestUnixSocketAtALongPath(t *testing.T) {
	for _, depth := range []int{0, 12} {
		dir := filepath.Join(t.TempDir(), strings.Repeat("deep-directory/", depth))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "agent.sock")
		if depth > 0 && len(path) <= 108 {
			t.Fatalf("the test path is only %d bytes", len(path))
		}
		if depth > 0 {
			if _, err := net.Listen("unix", path); err == nil {
				t.Fatal("a plain listen on the long path worked; the test proves nothing")
			}
		}
		l, err := ListenUnix(path)
		if err != nil {
			t.Fatalf("listen at %d bytes: %v", len(path), err)
		}
		go func() {
			c, err := l.Accept()
			if err != nil {
				return
			}
			io.WriteString(c, "hello")
			c.Close()
		}()
		c, err := DialUnix(context.Background(), path)
		if err != nil {
			t.Fatalf("dial at %d bytes: %v", len(path), err)
		}
		got, _ := io.ReadAll(c)
		c.Close()
		if string(got) != "hello" {
			t.Errorf("read %q", got)
		}
		l.Close()
		// The file stays for the caller to remove: the listener must not
		// unlink through an address that may mean another directory by now.
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the socket file is gone after Close: %v", err)
		}
	}
}
