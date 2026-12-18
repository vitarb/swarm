package supervisor

import (
	"io"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/scrub"
	"github.com/vitarb/swarm/internal/stream"
)

// fakeClock is a settable clock for the progress rate limit.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *fakeClock                   { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }
func recorder(w *[]spool.Progress) func(spool.Progress) {
	return func(p spool.Progress) { *w = append(*w, p) }
}

func TestProgressRateLimit(t *testing.T) {
	clock := newClock()
	var writes []spool.Progress
	pr := &progress{now: clock.now, every: time.Second, write: recorder(&writes)}
	set := func(force bool, phase string) {
		pr.update(force, func(p *spool.Progress) { p.Phase = phase })
	}
	steps := []struct {
		advance time.Duration
		do      func()
		writes  int
		phase   string // of the last write
	}{
		{0, func() { set(false, "a") }, 1, "a"}, // the first one is always written
		{100 * time.Millisecond, func() { set(false, "b") }, 1, "a"},
		{0, func() { set(true, "c") }, 2, "c"},
		{500 * time.Millisecond, func() { set(false, "d") }, 2, "c"},
		{0, pr.flush, 3, "d"}, // the ticker writes what waits
		{0, pr.flush, 3, "d"}, // and nothing when nothing does
		{time.Second, func() { set(false, "e") }, 4, "e"},
	}
	for i, s := range steps {
		clock.advance(s.advance)
		s.do()
		if len(writes) != s.writes || writes[len(writes)-1].Phase != s.phase {
			t.Fatalf("step %d: %d writes, last %+v; want %d, phase %s", i, len(writes), writes[len(writes)-1], s.writes, s.phase)
		}
	}
}

// init, tool_start, result and error events are written at once; others
// wait for the rate limit.
func TestProgressForcedEvents(t *testing.T) {
	clock := newClock()
	var writes []spool.Progress
	lim := defaultLimits
	lim.now = clock.now
	r := &run{lim: lim, sc: &scrub.Scrubber{}, job: spool.Job{Harness: "claude"},
		prog: &progress{now: clock.now, every: time.Second, write: recorder(&writes)}}
	sp := stream.NewProgress("claude", clock.now())
	r.observe(stream.Event{Kind: stream.KindMessage}, sp, io.Discard) // first: written
	for _, c := range []struct {
		kind   stream.Kind
		forced bool
	}{
		{stream.KindInit, true},
		{stream.KindThinking, false},
		{stream.KindToolStart, true},
		{stream.KindToolEnd, false},
		{stream.KindMessage, false},
		{stream.KindUsage, false},
		{stream.KindResult, true},
		{stream.KindError, true},
	} {
		clock.advance(10 * time.Millisecond)
		before := len(writes)
		r.observe(stream.Event{Kind: c.kind, Summary: string(c.kind)}, sp, io.Discard)
		if forced := len(writes) > before; forced != c.forced {
			t.Errorf("%s: written at once = %v, want %v", c.kind, forced, c.forced)
		}
	}
	// Past the interval an unforced event is written too.
	clock.advance(time.Second)
	before := len(writes)
	r.observe(stream.Event{Kind: stream.KindThinking}, sp, io.Discard)
	if len(writes) != before+1 {
		t.Error("an unforced event past the interval was not written")
	}
	if last := writes[len(writes)-1]; !last.Output.Equal(clock.now()) {
		t.Errorf("output time %v, want %v", last.Output, clock.now())
	}
}

func TestBound(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello", 5, "hello"},
		{"hello", 3, "hel"},
		{"héllo", 2, "hé"},
		{"", 0, ""},
	} {
		if got := bound(c.in, c.n); got != c.want {
			t.Errorf("bound(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}
