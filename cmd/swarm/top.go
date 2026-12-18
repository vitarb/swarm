package main

import (
	"context"
	"fmt"
	"os"

	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/tui"
)

// runTop watches a run through the dashboard API, including over SSH.
func runTop(c *cli, args []string) int {
	fs := c.flags("top")
	lf := &leadFlags{}
	fs.StringVar(&lf.session, "session", "", "limit the monitor to a named session (default: SWARM_SESSION or all sessions)")
	fs.StringVar(&lf.dir, "dir", "", "limit the monitor to the session detected in this checkout")
	runID := fs.String("run", "", "open a run by ID (Esc returns to Runs)")
	all := fs.Bool("all", false, "watch all sessions even when a session or directory is specified")
	panesOnly := fs.Bool("panes-only", false, "show live tiles without the sidebar or footer")
	modelLabel := fs.String("model", "", "optional model label shown in the top bar")
	scrub := fs.Bool("scrub", false, "mask hosts and private paths, hide generated text and skip generation")
	interval := fs.Duration("interval", tui.DefaultLogInterval, "poll interval for agent logs")
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	if *interval <= 0 {
		fmt.Fprintf(c.stderr, "swarm top: --interval must be positive, got %s\n", *interval)
		return exitUsage
	}

	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()

	// Match the dashboard's server-wide scope. The implicit checkout ID
	// used by Lead commands hides named runs, even in the same repository.
	session := ""
	if !*all && (lf.session != "" || lf.dir != "" || model.NameFrom(c.env("SWARM_SESSION")) != "") {
		session = s.ID()
	}
	var in *os.File
	if f, ok := stdin.(*os.File); ok {
		in = f
	}
	err = tui.Run(ctx, tui.Config{
		API:       s.API(),
		LocalNode: string(s.NodeID()),
		RunID:     *runID,
		Session:   session,
		Interval:  *interval,
		Out:       c.stdout,
		In:        in,
		Options: tui.Options{
			PanesOnly:  *panesOnly,
			ModelLabel: *modelLabel,
			Scrub:      *scrub,
		},
	})
	if err != nil && err != context.Canceled {
		return c.fail(err)
	}
	return exitOK
}
