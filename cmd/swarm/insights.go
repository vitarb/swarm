package main

import (
	"fmt"
	"strings"

	"github.com/vitarb/swarm/internal/api"
)

func runInsights(c *cli, args []string) int {
	fs, lf := c.leadFlags("insights")
	days := fs.Int("days", 7, "lookback window in days (clamped to server retention_hours)")
	if _, code, ok := c.parseMixed(fs, args, 0, 0); !ok {
		return code
	}
	if *days <= 0 {
		fmt.Fprintln(c.stderr, "swarm insights: --days must be positive")
		return exitUsage
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	resp, err := s.API().Insights(ctx, *days)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(resp)
	}
	printInsights(c, resp)
	return exitOK
}

func runAlertsAck(c *cli, args []string) int {
	fs, lf := c.leadFlags("alerts ack")
	all := fs.Bool("all", false, "acknowledge all currently active high-severity alerts")
	pos, code, ok := c.parseMixed(fs, args, 0, -1)
	if !ok {
		return code
	}
	if !*all && len(pos) == 0 {
		fmt.Fprintln(c.stderr, "swarm alerts ack: give one or more alert IDs or pass --all")
		return exitUsage
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	resp, err := s.API().AckAlerts(ctx, api.AckAlertsRequest{IDs: pos, All: *all})
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(resp)
	}
	if len(resp.Acked) == 0 {
		fmt.Fprintln(c.stdout, "no active alerts to acknowledge")
		return exitOK
	}
	for _, id := range resp.Acked {
		fmt.Fprintf(c.stdout, "acked %s\n", id)
	}
	return exitOK
}

func printInsights(c *cli, resp *api.InsightsResponse) {
	fmt.Fprintf(c.stdout, "insights: %dd window (policy rev %d, replay coverage %d/%d runs)\n",
		resp.Days, resp.PolicyRev, resp.ReplayCoverage.LoadedRuns, resp.ReplayCoverage.StoredRuns)
	if len(resp.Findings) == 0 {
		fmt.Fprintln(c.stdout, "no findings; fleet and recent runs look healthy")
		return
	}
	for _, f := range resp.Findings {
		sev := strings.ToUpper(f.Severity)
		follow := ""
		if f.FollowUpStatus != "" {
			follow = " [" + f.FollowUpStatus + "]"
		}
		if f.Acked {
			follow += " [acked]"
		}
		fmt.Fprintf(c.stdout, "\n[%s] %s%s (%s)\n", sev, f.Category, follow, f.ID)
		fmt.Fprintf(c.stdout, "  %s\n", f.Summary)
		if f.SampleCoverage != "" {
			fmt.Fprintf(c.stdout, "  coverage: %s\n", f.SampleCoverage)
		}
		if len(f.Evidence) > 0 {
			var refs []string
			for _, ev := range f.Evidence {
				ref := string(ev.Run)
				if ev.Attempt != "" {
					ref = string(ev.Attempt)
				}
				if ev.Detail != "" {
					ref += " (" + ev.Detail + ")"
				}
				refs = append(refs, ref)
			}
			fmt.Fprintf(c.stdout, "  evidence: %s\n", strings.Join(refs, "; "))
		}
		if f.Caveat != "" {
			fmt.Fprintf(c.stdout, "  caveat:   %s\n", f.Caveat)
		}
		if f.Recommendation != "" {
			fmt.Fprintf(c.stdout, "  action:   %s\n", f.Recommendation)
		}
	}
}
