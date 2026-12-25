package client

import (
	"context"
	"fmt"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

const handoffPathLimit = 5

// handoffView reads only the selected report. All other evidence comes
// directly from the run view, including paths and line counts for the patch.
func (s *Session) handoffView(ctx context.Context, f found, a *model.Attempt, limit int) (*Inspection, error) {
	t := f.task
	var b strings.Builder
	fmt.Fprintf(&b, "%s/%s  %s", f.view.Run.ID, t.Spec.ID, t.State)
	if a == nil {
		return cutEnd(b.String(), limit), nil
	}
	fmt.Fprintf(&b, "  attempt %d", a.N)
	if a.Node != "" {
		fmt.Fprintf(&b, " on %s", a.Node)
	}
	if a.Result == nil {
		fmt.Fprintf(&b, " (%s)", a.Phase)
		return cutEnd(b.String(), limit), nil
	}

	r := a.Result
	fmt.Fprintf(&b, " (%s)", r.Outcome)
	if r.Exit != nil && *r.Exit != 0 {
		fmt.Fprintf(&b, " exit %d", *r.Exit)
	}
	if r.Error != nil && r.Error.Code != model.FailExit {
		fmt.Fprintf(&b, " %s", r.Error.Code)
	}
	current := a == f.view.Run.Deciding(t)
	if !current {
		b.WriteString(" [historical]")
	}
	b.WriteByte('\n')

	if a.HasPatch() {
		p := r.Patch
		fmt.Fprintf(&b, "diff  files=%d +%d -%d  sha %s\n", p.Files, p.Insertions, p.Deletions, p.Digest)
		if len(p.Paths) > 0 {
			fmt.Fprintf(&b, "paths  %s\n", handoffPaths(p.Files, p.Paths))
		}
	}
	if len(r.Published) > 0 {
		names := make([]string, min(handoffPathLimit, len(r.Published)))
		for i := range names {
			names[i] = r.Published[i].Path
		}
		fmt.Fprintf(&b, "files  %s\n", handoffPaths(len(r.Published), names))
	}
	// Checks belong to the deciding successful attempt only. In particular,
	// never attach a retry's passing checks to an earlier failed attempt.
	var checks []Check
	if t.State == model.StateDone && current {
		checks = checksOf(f.view, t)
	}
	if len(checks) == 0 {
		b.WriteString("checks  none\n")
	} else {
		var passed, pending, required, advisory int
		for _, c := range checks {
			switch {
			case c.State == string(model.StateDone):
				passed++
			case !model.TaskState(c.State).Terminal():
				pending++
			case c.Advisory:
				advisory++
			default:
				required++
			}
		}
		fmt.Fprintf(&b, "checks  %d passed, %d pending, failures (%d required, %d advisory)\n", passed, pending, required, advisory)
	}
	b.WriteString("inspect views  status | diff | checks | files | result")
	if r.Result != "" {
		text, more, err := s.artifact(ctx, r.Result, 1024)
		if err != nil {
			return nil, s.serverErr(err)
		}
		text = strings.TrimSpace(strings.ToValidUTF8(text, ""))
		fmt.Fprintf(&b, "\nworker report  %s", text)
		if more {
			b.WriteString("… [see result]")
		}
	}
	in := cutEnd(b.String(), limit)
	if in.Truncated {
		in.Text = strings.ToValidUTF8(in.Text, "")
	}
	return in, nil
}

// Bound each list even for long paths. Quote control characters and spaces
// to keep filenames distinct from the report and system-generated fields.
func handoffPaths(total int, paths []string) string {
	var b strings.Builder
	n := 0
	for _, path := range paths[:min(len(paths), handoffPathLimit)] {
		name := fmt.Sprintf("%q", path)
		if b.Len()+len(name) > 384 {
			break
		}
		if n > 0 {
			b.WriteString(", ")
		}
		b.WriteString(name)
		n++
	}
	if total > n {
		fmt.Fprintf(&b, " (+%d more)", total-n)
	}
	return strings.TrimSpace(b.String())
}
