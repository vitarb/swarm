package supervisor

import (
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
	"github.com/vitarb/swarm/internal/stream"
)

// progress owns progress.json. The stdout reader, the stderr reader and the
// sampler update it from their own goroutines, so one mutex guards both the
// state and its writes; writing under the lock keeps an older view from
// replacing a newer one on disk.
type progress struct {
	write func(spool.Progress) // replaces the file; errors are not worth stopping for
	now   func() time.Time
	every time.Duration

	mu     sync.Mutex
	p      spool.Progress
	sample runtime.Sample // the latest cgroup reading
	last   time.Time      // of the last write
	dirty  bool
}

// update changes the progress and writes it if forced or if the last write
// is at least every old; otherwise the change waits for the next write.
func (pr *progress) update(force bool, change func(*spool.Progress)) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	change(&pr.p)
	pr.dirty = true
	if force || pr.now().Sub(pr.last) >= pr.every {
		pr.flushLocked()
	}
}

// output records that the worker wrote something, and anything else change does.
func (pr *progress) output(change func(*spool.Progress)) {
	pr.update(false, func(p *spool.Progress) {
		p.Output = pr.now()
		if change != nil {
			change(p)
		}
	})
}

// addSample folds a cgroup reading in. The exit sample carries no current
// memory: by then only the supervisor is left in the cgroup.
func (pr *progress) addSample(s runtime.Sample) {
	pr.update(false, func(p *spool.Progress) {
		pr.sample = s
		p.CPUSeconds = float64(s.CPUUsec) / 1e6
		if s.MemoryBytes > 0 {
			p.MemoryMiB = int(s.MemoryBytes >> 20)
		}
		p.PeakMemoryMiB = int(s.PeakBytes >> 20)
	})
}

// flush writes a change that is still waiting.
func (pr *progress) flush() {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.dirty {
		pr.flushLocked()
	}
}

func (pr *progress) flushLocked() {
	pr.write(pr.p)
	pr.last = pr.now()
	pr.dirty = false
}

func (pr *progress) lastSample() runtime.Sample {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return pr.sample
}

// tick flushes waiting changes every interval until stop is closed, so the
// file stays current when the worker goes quiet after an unforced update.
func (pr *progress) tick(interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			pr.flush()
		case <-stop:
			return
		}
	}
}

func modelUsage(u stream.Usage) model.Usage {
	count := func(c stream.Count) *int64 {
		if !c.Set {
			return nil
		}
		n := c.N
		return &n
	}
	return model.Usage{
		InputTokens:      count(u.InputTokens),
		OutputTokens:     count(u.OutputTokens),
		CacheReadTokens:  count(u.CacheReadTokens),
		CacheWriteTokens: count(u.CacheWriteTokens),
		ReasoningTokens:  count(u.ReasoningTokens),
	}
}
