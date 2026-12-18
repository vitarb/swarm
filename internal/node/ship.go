package node

import (
	"context"
	"io"
	"os"
	"strings"

	"github.com/vitarb/swarm/internal/api"
)

// logNames are the spool logs shipped to the server.
var logNames = []string{api.LogStream, api.LogStderr, api.LogSamples, api.LogOutput}

// shipper uploads each log's new bytes by offset. Logs only grow, and the
// server skips bytes it already holds, so shipping is safe to repeat.
type shipper struct {
	a *attempt
	// resume asks the server where each log stands before the first
	// upload, for an attempt picked up by a restarted agent.
	resume bool
	off    map[string]int64 // bytes the server holds
	known  map[string]bool  // off is known for this log
}

// finishLogs retries the final upload through an outage. Give up only on
// shutdown or a persistent refusal by the server.
func finishLogs(ctx context.Context, ship func(context.Context) error) error {
	delay := backoffMin
	for i := 0; ; i++ {
		err := ship(ctx)
		if err == nil || ctx.Err() != nil || (permanent(err) && i >= 2) {
			return err
		}
		sleep(ctx, delay)
		delay = min(2*delay, backoffMax)
	}
}

// ship sends what each log gained since the last call. It returns the first
// error and carries on with the other logs.
func (s *shipper) ship(ctx context.Context) error {
	var first error
	keep := func(err error) {
		if first == nil {
			first = err
		}
	}
	for _, name := range logNames {
		path := s.a.dir.Log(name)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if !s.known[name] && s.resume {
			size, err := s.put(ctx, name, 0, strings.NewReader(""))
			if err != nil {
				keep(err)
				continue
			}
			s.off[name] = size
		}
		s.known[name] = true
		off := s.off[name]
		if info.Size() <= off {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			keep(err)
			continue
		}
		var size int64
		if _, err = f.Seek(off, io.SeekStart); err == nil {
			size, err = s.put(ctx, name, off, io.LimitReader(f, info.Size()-off))
		}
		f.Close()
		if err != nil {
			if hasCode(err, api.CodeConflict) {
				// The server holds less than we thought: ask it next time.
				s.known[name], s.resume = false, true
			}
			keep(err)
			continue
		}
		s.off[name] = size
	}
	return first
}

func (s *shipper) put(ctx context.Context, name string, off int64, body io.Reader) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return s.a.n.client.PutLog(ctx, s.a.id, name, off, body)
}
