package tui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

// Single-byte keys keep their byte values. Decode the entire escape sequence
// before dispatch so, for example, Page Down never looks like Esc followed by 6.
type key int

const (
	keyUp key = 256 + iota
	keyDown
	keyLeft
	keyRight
	keyPgUp
	keyPgDown
	keyHome
	keyEnd
	keyBackTab
)

func readKeys(ctx context.Context, fd int, ch chan<- key) {
	send := func(k key) {
		select {
		case ch <- k:
		case <-ctx.Done():
		}
	}
	// A standalone Escape and the first byte of a cursor key are identical.
	// Allow a short inter-byte gap for fragmented reads, including over SSH.
	next := func() (byte, bool) {
		until := time.Now().Add(60 * time.Millisecond)
		for ctx.Err() == nil {
			remaining := time.Until(until)
			if remaining <= 0 {
				break
			}
			b, ok, err := pollReadByte(fd, int(remaining.Milliseconds())+1)
			if ok || err != nil {
				return b, ok
			}
			// A signal can interrupt poll before the timeout.
		}
		return 0, false
	}
	for ctx.Err() == nil {
		b, ok, err := pollReadByte(fd, 100)
		if err != nil {
			return
		}
		if !ok {
			continue
		}
		if b != 27 {
			send(key(b))
			continue
		}
		prefix, more := next()
		// An arrow immediately after Esc starts with a second Esc.
		for more && prefix == 27 {
			send(27)
			prefix, more = next()
		}
		if !more {
			send(27)
			continue
		}
		switch prefix {
		case '[', 'O': // CSI or SS3 (application cursor mode).
			if k := readControlKey(next); k != 0 {
				send(k)
			}
		case ']', 'P', '_', '^': // Terminal replies end in BEL or ESC backslash.
			var prev byte
			for {
				c, ok := next()
				if !ok || c == 7 || prev == 27 && c == '\\' {
					break
				}
				prev = c
			}
		default:
			// Two commands in quick succession, e.g. Escape then q.
			send(27)
			send(key(prefix))
		}
	}
}

func readControlKey(next func() (byte, bool)) key {
	// Keep just enough bytes for the supported keys, but consume the entire
	// sequence through its final byte even for long or unknown parameters.
	var buf [2]byte
	for n := 0; ; n++ {
		c, ok := next()
		if !ok {
			return 0
		}
		if n < len(buf) {
			buf[n] = c
		}
		if c < 0x40 || c > 0x7e {
			continue
		}
		if n >= len(buf) {
			return 0
		}
		switch string(buf[:n+1]) {
		case "A":
			return keyUp
		case "B":
			return keyDown
		case "C":
			return keyRight
		case "D":
			return keyLeft
		case "H", "1~", "7~":
			return keyHome
		case "F", "4~", "8~":
			return keyEnd
		case "5~":
			return keyPgUp
		case "6~":
			return keyPgDown
		case "Z":
			return keyBackTab
		}
		return 0
	}
}

// Each rendered row fills the terminal width and has its own ANSI styling,
// so unchanged rows can stay in place until a resize invalidates the layout.
type screen struct {
	frame string
	w, h  int
}

func (s *screen) write(out io.Writer, frame string, w, h int, tty bool) error {
	output := frame
	if s.w == w && s.h == h {
		if frame == s.frame {
			return nil
		}
		if tty {
			var delta strings.Builder
			old := strings.TrimPrefix(s.frame, "\x1b[H")
			row := 1
			for line := range strings.SplitSeq(strings.TrimPrefix(frame, "\x1b[H"), "\n") {
				prev, rest, _ := strings.Cut(old, "\n")
				if line != prev {
					fmt.Fprintf(&delta, "\x1b[%d;1H%s", row, line)
				}
				old = rest
				row++
			}
			output = delta.String()
		}
	}
	if n, err := io.WriteString(out, output); err != nil {
		return err
	} else if n != len(output) {
		return io.ErrShortWrite
	}
	s.frame, s.w, s.h = frame, w, h
	return nil
}
