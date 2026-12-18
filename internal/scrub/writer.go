package scrub

import (
	"bytes"
	"errors"
	"io"
	"strings"
)

// Writer scrubs a byte stream on its way to an underlying writer, as it
// arrives through a pipe: input is cut into lines at "\n"
// and each line is scrubbed on its own once it is complete, so output never
// depends on how the input was split across Write calls and a secret split
// between two writes is still redacted. A line is buffered whole until its
// "\n" arrives; callers that need a memory bound must cap line length.
//
// Lines inside a private key (after a BEGIN marker with no END on its line)
// are replaced by the redaction tag until the END marker, since no single
// body line looks secret.
//
// Limitation: being line-based, it misses what only spans lines, such as
// "Authorization:\nBearer x", "API_KEY=\nvalue" or a registered secret that
// contains "\n"; Scrub on the whole text would redact those. Without such
// cases and without private keys, the output is Scrub applied line by line.
//
// A Writer is not safe for concurrent use; its Scrubber may be shared.
type Writer struct {
	w       io.Writer
	sc      *Scrubber
	partial []byte // the unterminated last line
	inKey   bool   // inside a private key block begun on an earlier line
	err     error
}

// ErrClosed is returned by Write after Close.
var ErrClosed = errors.New("scrub: write after close")

const keyTag = "[REDACTED:pem-private-key]"

// NewWriter returns a Writer that scrubs with sc and writes to w.
func NewWriter(w io.Writer, sc *Scrubber) *Writer {
	return &Writer{w: w, sc: sc}
}

// Write scrubs and writes every line p completes and keeps the rest.
func (w *Writer) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	done := 0
	for {
		i := bytes.IndexByte(p[done:], '\n')
		if i < 0 {
			break
		}
		line := p[done : done+i+1]
		if len(w.partial) > 0 {
			line = append(w.partial, line...)
		}
		if err := w.emit(line); err != nil {
			return done, err
		}
		w.partial = w.partial[:0]
		done += i + 1
	}
	w.partial = append(w.partial, p[done:]...)
	return len(p), nil
}

// Close scrubs and writes a final line that has no "\n". It does not close
// the underlying writer.
func (w *Writer) Close() error {
	if w.err == ErrClosed {
		return nil
	}
	if w.err == nil && len(w.partial) > 0 {
		w.emit(w.partial)
		w.partial = nil
	}
	if w.err != nil {
		return w.err
	}
	w.err = ErrClosed
	return nil
}

func (w *Writer) emit(line []byte) error {
	if _, err := io.WriteString(w.w, w.scrubLine(string(line))); err != nil {
		w.err = err
	}
	return w.err
}

// scrubLine scrubs one line, with or without its trailing "\n".
func (w *Writer) scrubLine(line string) string {
	body, found := strings.CutSuffix(strings.ToValidUTF8(line, "�"), "\n")
	nl := ""
	if found {
		nl = "\n"
	}
	var out strings.Builder
	if w.inKey {
		loc := pemEnd.FindStringIndex(body)
		if loc == nil {
			return keyTag + nl
		}
		out.WriteString(keyTag)
		body = body[loc[1]:]
		w.inKey = false
	}
	if start := openKey(body); start >= 0 {
		// Looking only at the first BEGIN on the line would leave the body
		// lines of an unterminated key that follows a complete one in clear
		// (the first implementation did). Here the line ends inside a key
		// whenever its last key has no END.
		out.WriteString(w.sc.scrub(body[:start]))
		out.WriteString(keyTag)
		w.inKey = true
	} else {
		out.WriteString(w.sc.scrub(body))
	}
	out.WriteString(nl)
	return out.String()
}

// openKey returns where the key that body leaves unterminated begins, or -1.
// It pairs markers as the pem-private-key pattern does: each BEGIN with the
// first END after it.
func openKey(body string) int {
	for pos := 0; ; {
		begin := pemBegin.FindStringIndex(body[pos:])
		if begin == nil {
			return -1
		}
		end := pemEnd.FindStringIndex(body[pos+begin[1]:])
		if end == nil {
			return pos + begin[0]
		}
		pos += begin[1] + end[1]
	}
}
