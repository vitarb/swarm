package tui

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestReadKeys(t *testing.T) {
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer out.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	keys := make(chan key)
	done := make(chan struct{})
	go func() {
		defer close(done)
		readKeys(ctx, int(in.Fd()), keys)
	}()
	write := func(chunk string) {
		t.Helper()
		if _, err := io.WriteString(out, chunk); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(want ...key) {
		t.Helper()
		for _, k := range want {
			select {
			case got := <-keys:
				if got != k {
					t.Fatalf("read key %d, want %d", got, k)
				}
			case <-time.After(time.Second):
				t.Fatalf("missing key %d", k)
			}
		}
	}

	write("j3\r\t\x1b[A\x1bOB\x1b[C\x1bOD")
	expect('j', '3', '\r', '\t', keyUp, keyDown, keyRight, keyLeft)
	write("\x1b[H\x1bOF\x1b[1~\x1b[4~\x1b[7~\x1b[8~\x1b[Z")
	expect(keyHome, keyEnd, keyHome, keyEnd, keyHome, keyEnd, keyBackTab)

	// Deliver a page key in separate writes. Neither the Esc nor the digit
	// should leak through as a standalone shortcut.
	write("\x1b[5~\x1b[")
	expect(keyPgUp)
	write("6")
	write("~")
	expect(keyPgDown)

	// Function keys, a modified cursor key, and terminal replies must not
	// trigger shortcuts even if the parameters include a valid digit.
	write("\x1bOP\x1b[15~\x1b[1;5D\x1b]0;quit9\a\x1bPq42\x1b\\j")
	expect('j')
	write("\x1b")
	expect(27)
	write("\x1bq")
	expect(27, 'q')
	// A quick trip up to Runs and down one row may arrive in one read.
	write("\x1b\x1b[B\r")
	expect(27, keyDown, '\r')
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("key reader stayed blocked on an idle terminal")
	}
}

func TestScreenWrite(t *testing.T) {
	const first = "\x1b[Habc\nmid\nend"
	const second = "\x1b[HABC\nmid\n\x1b[32mend\x1b[0m"
	for _, tty := range []bool{false, true} {
		var s screen
		check := func(w, h int, frame, want string) {
			t.Helper()
			var out strings.Builder
			if err := s.write(&out, frame, w, h, tty); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); got != want {
				t.Fatalf("tty=%t output %q, want %q", tty, got, want)
			}
		}
		check(3, 3, first, first)
		check(3, 3, first, "")
		if tty {
			check(3, 3, second, "\x1b[1;1HABC\x1b[3;1H\x1b[32mend\x1b[0m")
		} else {
			check(3, 3, second, second)
		}
		check(3, 3, second, "")
		check(3, 2, "\x1b[HABC\nmid", "\x1b[HABC\nmid")
		check(4, 2, "\x1b[HABC \nmid ", "\x1b[HABC \nmid ")
	}
}
