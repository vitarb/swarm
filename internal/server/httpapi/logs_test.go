package httpapi

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
)

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// TestLogCap: past maxLog bytes are accepted and dropped behind one marker,
// and the sender keeps its own offsets.
func TestLogCap(t *testing.T) {
	f := &logFile{path: filepath.Join(t.TempDir(), "stream"), changed: make(chan struct{})}
	end, err := f.append(0, io.LimitReader(zeros{}, maxLog+10))
	if err != nil || end != maxLog+10 {
		t.Fatalf("first append: %d %v", end, err)
	}
	if got := f.size(); got != maxLog+int64(len(truncated)) {
		t.Fatalf("stored %d bytes", got)
	}
	end, err = f.append(end, strings.NewReader("later"))
	if err != nil || end != maxLog+15 {
		t.Fatalf("append past the cap: %d %v", end, err)
	}
	if got := f.size(); got != maxLog+int64(len(truncated)) {
		t.Fatalf("stored %d bytes after the cap", got)
	}
}

func TestLogAppend(t *testing.T) {
	f := &logFile{path: filepath.Join(t.TempDir(), "x", "stream"), changed: make(chan struct{})}
	steps := []struct {
		offset int64
		body   string
		size   int64
		code   string
	}{
		{0, "abc", 3, ""},
		{0, "ab", 3, ""},    // all known: a retry
		{1, "bcdef", 6, ""}, // overlap
		{9, "x", 6, ""},     // ahead: nothing kept, send from 6
		{6, "", 6, ""},
	}
	for _, s := range steps {
		size, err := f.append(s.offset, strings.NewReader(s.body))
		if size != s.size || errCode(err) != s.code {
			t.Fatalf("append(%d, %q) = %d, %v; want %d %q", s.offset, s.body, size, err, s.size, s.code)
		}
	}
}
