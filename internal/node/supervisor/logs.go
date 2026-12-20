package supervisor

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
)

// logFile is one append-only spool log with a size cap. Past the cap it
// writes one marker line and drops everything after it, while the caller
// keeps reading the worker's output so the worker never blocks on a full
// pipe. Write errors are swallowed for the same reason: a log that cannot
// be written must not stop the run. Writes are whole lines.
type logFile struct {
	f      *os.File
	size   int64
	limit  int64
	marker string
	full   bool
}

// openLog opens a log for appending: the node agent ships logs by offset,
// so an existing log is never truncated.
func openLog(path string, limit int64, marker string) (*logFile, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &logFile{f: f, size: st.Size(), limit: limit, marker: marker}, nil
}

func (l *logFile) Write(p []byte) (int, error) {
	if l.full {
		return len(p), nil
	}
	if l.size+int64(len(p)) > l.limit {
		l.full = true
		_, _ = io.WriteString(l.f, l.marker)
		return len(p), nil
	}
	n, _ := l.f.Write(p)
	l.size += int64(n)
	return len(p), nil
}

func (l *logFile) Close() error { return l.f.Close() }

// NearCap reports whether the log has reached at least pct% of its size limit.
func (l *logFile) NearCap(pct int) bool {
	if l == nil {
		return false
	}
	return l.full || (l.limit > 0 && l.size*100 >= l.limit*int64(pct))
}

// Truncation markers: a text line, or a JSON line for the JSONL logs so
// that every line of those still decodes.
func textMarker(limit int64) string {
	return fmt.Sprintf("[swarm: log truncated at %s]\n", byteSize(limit))
}

func streamMarker(limit int64) string {
	return fmt.Sprintf(`{"kind":"truncated","summary":"log truncated at %s"}`+"\n", byteSize(limit))
}

const samplesMarker = `{"point":"truncated"}` + "\n"

func byteSize(n int64) string {
	if n >= 1<<20 && n%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", n>>20)
	}
	return fmt.Sprintf("%d bytes", n)
}

// copyLines reads r to its end (or a read error) and writes it to w one
// line at a time, each cut to maxBytes and always ending in a newline. The
// cut keeps memory bounded: the scrubbing writer downstream buffers a line
// until its newline.
func copyLines(r io.Reader, w io.Writer, maxBytes int) {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if room := maxBytes - len(line); room > 0 {
			line = append(line, chunk[:min(len(chunk), room)]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(line) > 0 {
			if line[len(line)-1] != '\n' {
				line = append(line, '\n')
			}
			_, _ = w.Write(line)
			line = line[:0]
		}
		if err != nil {
			return
		}
	}
}

// lineSink takes scrubbed lines (a scrub.Writer writes one line per Write),
// bounds each, and passes it to the log, the tail and onLine.
type lineSink struct {
	log    io.Writer
	chars  int
	keep   int      // lines kept in tail; 0 keeps none
	tail   []string // the last keep lines
	onLine func(string)
}

func (s *lineSink) Write(p []byte) (int, error) {
	line := strings.TrimSuffix(string(p), "\n")
	if b := bound(line, s.chars); len(b) < len(line) {
		line = b + "... [truncated]"
	}
	_, _ = io.WriteString(s.log, line+"\n")
	if s.keep > 0 {
		s.tail = append(s.tail, line)
		if len(s.tail) > s.keep {
			s.tail = s.tail[1:]
		}
	}
	if s.onLine != nil {
		s.onLine(line)
	}
	return len(p), nil
}

// bound cuts s to at most n characters.
func bound(s string, n int) string {
	i := 0
	for k := range s {
		if i == n {
			return s[:k]
		}
		i++
	}
	return s
}
