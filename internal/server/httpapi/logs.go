package httpapi

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

// logs holds each attempt's logs as files logs/<attempt>/<name>, appended by
// offset. A log's stored size is its file size; there is no other state, so
// a restart loses nothing.
type logs struct {
	dir string
	mu  sync.Mutex
	m   map[string]*logFile // by path
}

// logFile serializes appends to one log and wakes its readers.
type logFile struct {
	path    string
	mu      sync.Mutex
	changed chan struct{} // closed and replaced on every append
}

func (l *logs) get(attempt model.AttemptID, name string) *logFile {
	p := filepath.Join(l.dir, string(attempt), name)
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.m[p]
	if f == nil {
		f = &logFile{path: p, changed: make(chan struct{})}
		l.m[p] = f
	}
	return f
}

// remove deletes an attempt's logs, for retention.
func (l *logs) remove(attempt model.AttemptID) {
	dir := filepath.Join(l.dir, string(attempt))
	l.mu.Lock()
	defer l.mu.Unlock()
	for p := range l.m {
		if filepath.Dir(p) == dir {
			delete(l.m, p)
		}
	}
	os.RemoveAll(dir)
}

func (f *logFile) size() int64 {
	info, err := os.Stat(f.path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// state returns the size and a channel closed by the next append.
func (f *logFile) state() (int64, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.size(), f.changed
}

// append writes the part of body that lies beyond the stored size, given
// that body starts at offset. A body that starts before the end is a retry:
// its known bytes are skipped. One that starts after the end would leave a
// gap, so nothing of it is kept. Either way the answer is the size to send
// from next.
//
// Past maxLog the bytes are accepted and dropped behind one marker line. The
// stored size then no longer tracks the sender's offsets, so a truncated log
// takes any offset and answers with the sender's own end.
func (f *logFile) append(offset int64, body io.Reader) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	size := f.size()
	if size > maxLog { // the marker is written, which takes the file past maxLog
		n, err := io.Copy(io.Discard, body)
		if err != nil {
			return size, invalid("log upload: %v", err)
		}
		return offset + n, nil
	}
	if offset > size {
		io.Copy(io.Discard, body) // let the sender finish and read the answer
		return size, nil
	}
	if _, err := io.CopyN(io.Discard, body, size-offset); err == io.EOF {
		return size, nil // nothing new
	} else if err != nil {
		return size, invalid("log upload: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return size, err
	}
	file, err := os.OpenFile(f.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return size, err
	}
	kept, err := io.Copy(file, io.LimitReader(body, maxLog-size))
	var dropped int64
	if err == nil {
		if dropped, err = io.Copy(io.Discard, body); dropped > 0 && err == nil {
			_, err = io.WriteString(file, truncated)
		}
	}
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if kept+dropped > 0 {
		close(f.changed)
		f.changed = make(chan struct{})
	}
	if err != nil {
		return f.size(), invalid("log upload: %v", err)
	}
	return size + kept + dropped, nil // the sender's end: offset+skipped is size
}

// logParams reads and checks the attempt and log name from the path.
func logParams(r *http.Request) (model.AttemptID, string, error) {
	a, name := attemptParam(r), r.PathValue(api.WildLog)
	if !model.ValidName(string(a)) {
		return "", "", invalid("attempt id %q is not a valid name", a)
	}
	switch name {
	case api.LogStream, api.LogStderr, api.LogSamples, api.LogOutput:
		return a, name, nil
	}
	return "", "", apiErr(api.CodeNotFound, "no log named %q", name)
}

func offsetParam(r *http.Request) (int64, error) {
	n, err := uintParam(r, api.ParamOffset)
	return int64(n), err
}

func setLogSize(w http.ResponseWriter, size int64) {
	w.Header().Set(api.HeaderLogSize, strconv.FormatInt(size, 10))
}

// putLog is a node route: the node ships its spool, never the sandbox.
func (s *Server) putLog(w http.ResponseWriter, r *http.Request) {
	if !s.nodeRoute(w, r) {
		return
	}
	a, name, err := logParams(r)
	if err == nil {
		if p := principalOf(r); p.kind == principalNode {
			if cerr := s.eng.CheckAttemptNode(a, p.node, false); cerr != nil {
				s.fail(w, r, cerr)
				return
			}
		}
		_, _, err = s.eng.AttemptRun(a)
	}
	var offset int64
	if err == nil {
		offset, err = offsetParam(r)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	size, err := s.logs.get(a, name).append(offset, r.Body)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	setLogSize(w, size)
	w.WriteHeader(http.StatusOK)
}

// getLog sends the log from offset. With a wait, it first holds until there
// are bytes beyond offset or the attempt has finished.
func (s *Server) getLog(w http.ResponseWriter, r *http.Request) {
	a, name, err := logParams(r)
	var run model.RunID
	var finished bool
	if err == nil {
		run, finished, err = s.eng.AttemptRun(a)
	}
	if err == nil {
		err = s.eng.Authorize(run, caller(r), server.ActRead)
	}
	var offset int64
	var wait time.Duration
	if err == nil {
		offset, err = offsetParam(r)
	}
	if err == nil {
		wait, err = waitParam(r)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	lf := s.logs.get(a, name)
	if wait > 0 && !finished {
		s.waitLog(r.Context(), lf, offset, run, a, wait)
		if r.Context().Err() != nil {
			return
		}
	}
	file, err := os.Open(lf.path)
	if errors.Is(err, fs.ErrNotExist) {
		setLogSize(w, 0)
		w.WriteHeader(http.StatusOK)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The header and the body agree on one size even if an append lands
	// while the body is sent.
	size := info.Size()
	setLogSize(w, size)
	w.Header().Set("Content-Type", "application/octet-stream")
	if offset >= size {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(size-offset, 10))
	io.Copy(w, io.NewSectionReader(file, offset, size-offset))
}

// waitLog returns once the log is longer than offset, the attempt has
// finished, wait has passed, the client has gone or the server stops.
func (s *Server) waitLog(ctx context.Context, lf *logFile, offset int64, run model.RunID, a model.AttemptID, wait time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		s.awaitFinish(ctx, run, a, wait)
	}()
	for {
		size, changed := lf.state()
		if size > offset {
			return
		}
		select {
		case <-changed:
		case <-ended:
			return
		case <-s.quit:
			return
		}
	}
}

// awaitFinish follows the run's view versions until the attempt has
// finished, ctx ends or the engine stops answering with newer versions.
func (s *Server) awaitFinish(ctx context.Context, run model.RunID, a model.AttemptID, wait time.Duration) {
	var after uint64
	for {
		_, v, err := s.eng.View(ctx, run, after, wait)
		if err != nil || v == after {
			return
		}
		if _, finished, err := s.eng.AttemptRun(a); err != nil || finished {
			return
		}
		after = v
	}
}
