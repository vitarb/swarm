package supervisor

import (
	"io"
	"strings"

	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/scrub"
)

// readOutput copies a check's or the setup command's combined output,
// scrubbed, into the output log; the last non-empty line is its progress.
// It returns the last keep lines.
func (r *run) readOutput(rd io.Reader, output io.Writer, keep int) []string {
	sink := &lineSink{log: output, chars: r.lim.lineChars, keep: keep, onLine: func(line string) {
		r.prog.output(func(p *spool.Progress) {
			if strings.TrimSpace(line) != "" {
				p.LastAction = bound(line, r.lim.actionChars)
			}
		})
	}}
	copyLines(rd, scrub.NewWriter(sink, r.sc), 4*r.lim.lineChars)
	return sink.tail
}
