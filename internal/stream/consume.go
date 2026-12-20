package stream

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"time"
)

// Hooks are the extension points the node builds its per-attempt behaviour
// on (secret scrubbing, events log, worker trace, heartbeat). Every field is
// optional; to run several observers, call them in order from one func.
type Hooks struct {
	// Transform rewrites each event before Progress, Tracker and Observe see it.
	Transform func(Event) Event
	// Observe sees each transformed event after Progress was updated with it.
	Observe func(Event, *Progress)
	// Idle is called for each line that produced no events (noise, unknown
	// event types), so liveness can still be recorded.
	Idle func(*Progress)
}

// Consumer drives one harness stdout stream: it reads lines, has the driver
// turn them into events, and feeds the progress state and the tracker.
type Consumer struct {
	Driver Driver
	// MaxLineBytes bounds a line, newline included; longer lines are skipped
	// unparsed and reported to the Tracker. Zero means DefaultMaxLineBytes.
	MaxLineBytes int
	// Scrub, if set, rewrites each decoded line before the driver parses it,
	// so secrets are removed while the JSON is still intact.
	Scrub func([]byte) []byte
	Hooks Hooks
	// Now is the clock for first-event latency; nil means time.Now.
	Now func() time.Time
}

// Consume reads r to EOF. p is the session's progress, shared with the
// caller; nil starts a new one now. The returned Tracker decides whether the
// final text may be published. A read error stops consumption and is returned
// with the state reached so far.
func (c *Consumer) Consume(r io.Reader, p *Progress) (*Tracker, Outcome, error) {
	now := c.Now
	if now == nil {
		now = time.Now
	}
	if p == nil {
		p = NewProgress(c.Driver.Name(), now())
	}
	limit := c.MaxLineBytes
	if limit <= 0 {
		limit = DefaultMaxLineBytes
	}
	t := c.Driver.NewTracker(limit)
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, oversized, err := readLine(br, limit)
		if len(line) > 0 || oversized {
			c.handleLine(line, oversized, p, t, now)
		}
		if err == io.EOF {
			return t, p.outcomeAt(t, now(), false), nil
		}
		if err != nil {
			return t, p.outcomeAt(t, now(), true), err
		}
	}
}

func (c *Consumer) handleLine(raw []byte, oversized bool, p *Progress, t *Tracker, now func() time.Time) {
	if oversized {
		p.markTimingIncomplete()
		t.OversizedLine()
		return
	}
	line := []byte(strings.ToValidUTF8(string(raw), "\uFFFD"))
	if c.Scrub != nil {
		line = c.Scrub(line)
	}
	events := c.Driver.Parse(line)
	ts := now()
	p.markFirstEvent(ts)
	if len(events) == 0 {
		if c.Hooks.Idle != nil {
			c.Hooks.Idle(p)
		}
		return
	}
	for _, ev := range events {
		if c.Hooks.Transform != nil {
			ev = c.Hooks.Transform(ev)
		}
		if durMS := p.applyAt(ev, ts); ev.Kind == KindToolEnd && ev.DurationMS == nil && durMS != nil {
			ev.DurationMS = durMS
		}
		t.Observe(ev)
		if c.Hooks.Observe != nil {
			c.Hooks.Observe(ev, p)
		}
	}
}

// readLine returns the next line with its newline. A line longer than limit
// bytes is drained to its end and reported as oversized without its bytes,
// so memory stays bounded. err is io.EOF once the input is exhausted (the
// last line may come with it).
func readLine(br *bufio.Reader, limit int) (line []byte, oversized bool, err error) {
	for {
		var chunk []byte
		chunk, err = br.ReadSlice('\n')
		if !oversized {
			if len(line)+len(chunk) > limit {
				oversized, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, oversized, err
		}
	}
}
