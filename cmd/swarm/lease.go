package main

import (
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func runLease(c *cli, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(c.stderr, "usage: swarm lease <acquire|list|renew|release> [flags]")
		return exitOK
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "acquire":
		return runLeaseAcquire(c, rest)
	case "list", "ls":
		return runLeaseList(c, rest)
	case "renew":
		return runLeaseRenew(c, rest)
	case "release", "rm":
		return runLeaseRelease(c, rest)
	default:
		fmt.Fprintf(c.stderr, "swarm lease: unknown subcommand %q (want acquire, list, renew, release)\n", sub)
		return exitUsage
	}
}

func runLeaseAcquire(c *cli, args []string) int {
	fs, lf := c.leadFlags("lease acquire")
	var req api.AcquireLeaseRequest
	var node, runID string
	var ttlStr string
	fs.StringVar(&node, "node", "", "target node id (required)")
	fs.StringVar(&req.Model, "model", "", "model selector or alias on the target node")
	fs.IntVar(&req.Slots, "slots", 0, "number of model scheduling slots to reserve (>= 1)")
	fs.BoolVar(&req.ExclusiveNode, "exclusive-node", false, "acquire an atomic idle-node maintenance lock (no model/slots)")
	fs.StringVar(&runID, "run", "", "optional open run id to bind immediately")
	fs.StringVar(&req.Holder, "holder", "", "descriptive holder label (e.g. benchmark, local-model)")
	fs.StringVar(&req.Reason, "reason", "", "reason for reserving capacity")
	fs.StringVar(&ttlStr, "ttl", "300s", "reservation TTL duration (e.g. 180s, 5m; 10s..1h)")
	if _, code, ok := c.parseMixed(fs, args, 0, 0); !ok {
		return code
	}
	dur, err := parseLeaseTTL(ttlStr)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm lease acquire:", err)
		return exitUsage
	}
	req.Node = model.NodeID(node)
	req.Run = model.RunID(runID)
	req.TTLSeconds = int(dur / time.Second)
	if !req.ExclusiveNode && req.Slots == 0 {
		req.Slots = 1
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	l, err := s.AcquireLease(ctx, req)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(l)
	}
	if l.ExclusiveNode {
		fmt.Fprintf(c.stdout, "lease %s  node=%s  exclusive-node  expires=%s\n", l.ID, l.Node, l.ExpiresAt.Format(time.RFC3339))
	} else {
		fmt.Fprintf(c.stdout, "lease %s  node=%s  model=%s  slots=%d  run=%s  expires=%s\n", l.ID, l.Node, l.Model, l.Slots, l.Run, l.ExpiresAt.Format(time.RFC3339))
	}
	return exitOK
}

func runLeaseList(c *cli, args []string) int {
	fs, lf := c.leadFlags("lease list")
	if _, code, ok := c.parseMixed(fs, args, 0, 0); !ok {
		return code
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	ls, err := s.Leases(ctx)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		if ls == nil {
			ls = []api.Lease{}
		}
		return c.emit(ls)
	}
	if len(ls) == 0 {
		fmt.Fprintln(c.stdout, "no active leases")
		return exitOK
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNODE\tTARGET\tRUN\tHOLDER\tEXPIRES_IN\tREASON")
	now := time.Now()
	for _, l := range ls {
		target := fmt.Sprintf("%s×%d", l.Model, l.Slots)
		if l.ExclusiveNode {
			target = "exclusive-node"
		}
		rem := max(time.Duration(0), time.Until(l.ExpiresAt).Round(time.Second))
		if !l.ExpiresAt.After(now) {
			rem = 0
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", l.ID, l.Node, target, l.Run, l.Holder, rem, l.Reason)
	}
	_ = tw.Flush()
	return exitOK
}

func runLeaseRenew(c *cli, args []string) int {
	fs, lf := c.leadFlags("lease renew")
	var ttlStr string
	fs.StringVar(&ttlStr, "ttl", "300s", "new TTL duration from now (e.g. 180s, 5m; 10s..1h)")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	dur, err := parseLeaseTTL(ttlStr)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm lease renew:", err)
		return exitUsage
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	l, err := s.RenewLease(ctx, pos[0], int(dur/time.Second))
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(l)
	}
	fmt.Fprintf(c.stdout, "lease %s  renewed  expires=%s\n", l.ID, l.ExpiresAt.Format(time.RFC3339))
	return exitOK
}

func runLeaseRelease(c *cli, args []string) int {
	fs, lf := c.leadFlags("lease release")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	if err := s.ReleaseLease(ctx, pos[0]); err != nil {
		return c.fail(err)
	}
	if !lf.json {
		fmt.Fprintf(c.stdout, "released lease %s\n", pos[0])
	}
	return exitOK
}

func parseLeaseTTL(raw string) (time.Duration, error) {
	if d, err := time.ParseDuration(raw); err == nil {
		return d, nil
	}
	// Accept plain integer seconds too for ergonomic CLI usage.
	var secs int
	if _, err := fmt.Sscanf(raw, "%d", &secs); err == nil && fmt.Sprintf("%d", secs) == raw {
		return time.Duration(secs) * time.Second, nil
	}
	return 0, fmt.Errorf("invalid --ttl %q (use duration like 180s or 5m)", raw)
}
