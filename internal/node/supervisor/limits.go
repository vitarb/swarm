// Package supervisor is the in-unit side of an attempt: the supervisor that
// runs the prepared command and records what it sees in the node-local
// spool, and the finalizer that records systemd's verdict. Neither talks to
// the network; all scrubbing happens here, before anything reaches the
// spool.
package supervisor

import "time"

// limits bounds what one attempt may cost the node, and how long the
// supervisor waits on a worker that is done or told to stop. Tests run with
// smaller ones.
type limits struct {
	streamLog, stderrLog, outputLog, samplesLog int64 // log size caps in bytes

	answerBytes  int // answer.md, before its truncation marker
	maxLineBytes int // one agent stdout line; longer ones are skipped unparsed
	lineChars    int // one stderr or check output line, after scrubbing
	summaryChars int // a stream log event's summary
	actionChars  int // progress' last action
	tailLines    int // stderr lines kept for a failure message

	sampleEvery   time.Duration // cgroup samples
	progressEvery time.Duration // the most often progress.json is rewritten unforced
	// ioGrace is how long output is still read after the command exited:
	// something it started may hold its stdout or stderr open for good.
	ioGrace time.Duration
	// killGrace is between SIGTERM and SIGKILL once the supervisor is told
	// to stop. systemd gives the whole unit 10 s, and the supervisor still
	// has to write its result after.
	killGrace time.Duration

	now func() time.Time
}

var defaultLimits = limits{
	streamLog:  16 << 20,
	stderrLog:  16 << 20,
	outputLog:  8 << 20,
	samplesLog: 4 << 20, // a line every 5 s: weeks of samples

	answerBytes:  2 << 20,
	maxLineBytes: 4 << 20,
	lineChars:    2000,
	summaryChars: 500,
	actionChars:  180,
	tailLines:    25,

	sampleEvery:   5 * time.Second,
	progressEvery: time.Second,
	ioGrace:       time.Second,
	killGrace:     2 * time.Second,

	now: time.Now,
}
