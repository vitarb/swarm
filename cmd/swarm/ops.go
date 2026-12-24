package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func runRuns(c *cli, args []string) int {
	fs, lf := c.leadFlags("runs")
	all := fs.Bool("all", false, "every run on the server, not only this session's")
	stats := fs.Bool("stats", false, "show attempt-attributed reliability, duration and token telemetry")
	repoFilter := fs.String("repo", "", "filter --stats to one repo (canonical key, display label, or worktree name)")
	runFilter := fs.String("run", "", "filter --stats to one run id")
	sinceFlag := fs.String("since", "", "filter --stats to runs created since a duration (e.g. 7d, 24h) or RFC3339/YYYY-MM-DD date")
	if _, code, ok := c.parseMixed(fs, args, 0, 0); !ok {
		return code
	}
	if !*stats && (*repoFilter != "" || *runFilter != "" || *sinceFlag != "") {
		fmt.Fprintln(c.stderr, "swarm runs: --repo, --run, and --since require --stats")
		return exitUsage
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()

	if *stats {
		var since time.Time
		if *sinceFlag != "" {
			since, err = parseSince(*sinceFlag, time.Now())
			if err != nil {
				fmt.Fprintln(c.stderr, "swarm runs:", err)
				return exitUsage
			}
		}
		resp, err := s.API().StatsFiltered(ctx, *repoFilter, *runFilter, since)
		if err != nil {
			return c.fail(err)
		}
		if lf.json {
			return c.emit(resp)
		}
		writeStatsTable(c.stdout, resp)
		return exitOK
	}

	session := s.ID()
	if *all {
		session = ""
	}
	runs, err := s.API().Runs(ctx, session)
	if err != nil {
		return c.fail(err)
	}
	if !*all && len(runs) == 0 {
		if err := s.NeedCheckout(); err != nil {
			return c.fail(fmt.Errorf("%w; `swarm runs --all` lists every run", err))
		}
	}
	// A run with no tasks is what a refused first spawn leaves: not worth
	// a row.
	runs = slices.DeleteFunc(runs, func(r api.RunSummary) bool { return len(r.Tasks) == 0 })
	if lf.json {
		if runs == nil {
			runs = []api.RunSummary{}
		}
		return c.emit(runs)
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	rows := 0
	for _, r := range runs {
		counts := runCounts(r.Tasks)
		if v, err := s.API().Run(ctx, r.ID, 0, 0); err == nil {
			if counts = agentCounts(v.Run); counts == "" {
				continue
			}
		}
		rows++
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Status, r.Created.Local().Format("2006-01-02 15:04"),
			r.Repo, counts, quote(r.Goal, 50))
	}
	tw.Flush()
	if rows == 0 {
		fmt.Fprintln(c.stdout, "no runs")
	}
	return exitOK
}

func runRunsClose(c *cli, args []string) int {
	fs, lf := c.leadFlags("runs close")
	reason := fs.String("reason", "", "optional closing note")
	force := fs.Bool("force", false, "close even if tasks, gates, or checks are still non-terminal")
	runFlag := fs.String("run", "", "run id to close (same as the positional RUN)")
	pos, set, code, ok := c.parseMixedSet(fs, args, 0, 1)
	if !ok {
		return code
	}
	var runID string
	if len(pos) == 1 {
		runID = pos[0]
	}
	// Flag PRESENCE decides, like join and leave: `--run=` with a positional
	// RUN is a disagreement, not a silent pass-through.
	if set["run"] {
		if runID != "" && runID != *runFlag {
			fmt.Fprintf(c.stderr, "swarm runs close: RUN %q and --run %q disagree; pass one\n", runID, *runFlag)
			return exitUsage
		}
		runID = *runFlag
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	info, err := s.CloseRun(ctx, client.CloseRunRequest{Run: runID, Reason: *reason, Force: *force})
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(info)
	}
	fmt.Fprintf(c.stdout, "closed run %s (%s)\n", info.ID, info.Status)
	return exitOK
}

// parseSince parses a relative duration ("7d", "24h", "30m") or timestamp
// (RFC3339 or YYYY-MM-DD) into a UTC Time.
func parseSince(raw string, now time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasSuffix(raw, "d") && len(raw) > 1 {
		if days, err := strconv.Atoi(raw[:len(raw)-1]); err == nil && days >= 0 {
			return now.Add(-time.Duration(days) * 24 * time.Hour).UTC(), nil
		}
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d < 0 {
			return time.Time{}, fmt.Errorf("invalid --since %q: duration must be positive", raw)
		}
		return now.Add(-d).UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid --since %q: use a duration (7d, 24h), YYYY-MM-DD, or RFC3339", raw)
}

func writeStatsTable(w io.Writer, resp *api.StatsResponse) {
	sm := resp.Summary
	fmt.Fprintf(w, "runs: %d  agents: %d (avg %.1f/run)  attempts: %d  retries: %d (%d won)  gates: %d  accepted: %d  demotions: %d\n",
		sm.Runs, sm.Agents, sm.AvgAgents, sm.Attempts, sm.Retries, sm.RetryWins, sm.Gates, sm.AcceptedPartial, sm.Demotions)
	if line := formatStatsEconomicsLine(sm); line != "" {
		fmt.Fprintln(w, line)
	}
	if line := formatStatsTimingLine(sm); line != "" {
		fmt.Fprintln(w, line)
	}
	if line := formatStatsBoardLine(sm); line != "" {
		fmt.Fprintln(w, line)
	}
	if line := formatStatsSummaryFunnelLine(sm.SummaryFunnel); line != "" {
		fmt.Fprintln(w, line)
	}
	if len(resp.Rows) == 0 {
		fmt.Fprintln(w, "no finished agent attempts")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "REPO\tROLE\tTIER\tHARNESS\tMODEL\tATT\tDONE\t1ST%\tFAIL\tOOM\tTOUT\tCONF\tMED\tP90\tTOKENS")
	for _, r := range resp.Rows {
		role := r.Role
		if role == "" {
			role = "-"
		}
		tier := r.Tier
		if tier == "" {
			tier = "-"
		}
		mdl := r.Model
		if mdl == "" {
			mdl = "-"
		}
		firstPct := "-"
		if r.FirstAttempts > 0 {
			firstPct = fmt.Sprintf("%.0f%%", float64(r.FirstDone)*100/float64(r.FirstAttempts))
		}
		tok := "-"
		if r.TokensReported > 0 {
			tok = fmt.Sprintf("%d (%d/%d)", r.MedianTokens, r.TokensReported, r.Attempts)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%d\t%d\t%d\t%d\t%.1fs\t%.1fs\t%s\n",
			r.Repo, role, tier, r.Harness, mdl, r.Attempts, r.Done, firstPct, r.Failed, r.OOM, r.TimedOut, r.InputConflict,
			r.MedianSeconds, r.P90Seconds, tok)
	}
	tw.Flush()
}

func formatStatsEconomicsLine(sm api.StatsSummary) string {
	if sm.LocalAttempts == 0 && sm.CloudAttempts == 0 && sm.AppliedTasks == 0 {
		return ""
	}
	totalTok := sm.LocalTokens + sm.CloudTokens
	var parts []string
	if sm.LocalAttempts > 0 || sm.LocalTokens > 0 {
		if totalTok > 0 {
			pct := float64(sm.LocalTokens) * 100 / float64(totalTok)
			parts = append(parts, fmt.Sprintf("local %d att (%s tok, %.0f%%)", sm.LocalAttempts, formatCompactTokens(sm.LocalTokens), pct))
		} else {
			parts = append(parts, fmt.Sprintf("local %d att", sm.LocalAttempts))
		}
	}
	if sm.CloudAttempts > 0 || sm.CloudTokens > 0 {
		if totalTok > 0 {
			pct := float64(sm.CloudTokens) * 100 / float64(totalTok)
			parts = append(parts, fmt.Sprintf("cloud %d att (%s tok, %.0f%%)", sm.CloudAttempts, formatCompactTokens(sm.CloudTokens), pct))
		} else {
			parts = append(parts, fmt.Sprintf("cloud %d att", sm.CloudAttempts))
		}
	}
	if sm.AppliedTasks > 0 && sm.Agents > 0 {
		parts = append(parts, fmt.Sprintf("applied %d/%d", sm.AppliedTasks, sm.Agents))
	}
	if len(parts) == 0 {
		return ""
	}
	return "economics: " + strings.Join(parts, "  ")
}

func formatStatsTimingLine(sm api.StatsSummary) string {
	var parts []string
	if sm.WallSeconds > 0 {
		parts = append(parts, fmt.Sprintf("wall %.0fs", sm.WallSeconds))
	}
	if sm.WorkerSpanSeconds > 0 {
		parts = append(parts, fmt.Sprintf("workers %.0fs", sm.WorkerSpanSeconds))
	}
	if sm.LeadTailSeconds > 0 {
		if sm.WallSeconds > 0 {
			pct := sm.LeadTailSeconds * 100 / sm.WallSeconds
			parts = append(parts, fmt.Sprintf("lead_tail %.0fs (%.0f%%)", sm.LeadTailSeconds, pct))
		} else {
			parts = append(parts, fmt.Sprintf("lead_tail %.0fs", sm.LeadTailSeconds))
		}
	}
	if sm.QueueWaitMaxSeconds > 0 {
		parts = append(parts, fmt.Sprintf("queue med %.0fs max %.0fs sum %.0fs",
			sm.QueueWaitMedSeconds, sm.QueueWaitMaxSeconds, sm.QueueWaitSumSeconds))
	}
	if len(parts) == 0 {
		return ""
	}
	return "timing: " + strings.Join(parts, "  ")
}

func formatCompactTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatStatsBoardLine(sm api.StatsSummary) string {
	if sm.BoardPosts == 0 && sm.BoardExposedAttempts == 0 && sm.BoardEligibleAttempts == 0 {
		return ""
	}
	var postDetail []string
	if sm.BoardWarnings > 0 {
		postDetail = append(postDetail, fmt.Sprintf("warn %d", sm.BoardWarnings))
	}
	if sm.BoardDecisions > 0 {
		postDetail = append(postDetail, fmt.Sprintf("dec %d", sm.BoardDecisions))
	}
	if sm.BoardSuperseded > 0 {
		postDetail = append(postDetail, fmt.Sprintf("sup %d", sm.BoardSuperseded))
	}
	if sm.BoardRetracted > 0 {
		postDetail = append(postDetail, fmt.Sprintf("ret %d", sm.BoardRetracted))
	}
	if sm.BoardInvalidated > 0 {
		postDetail = append(postDetail, fmt.Sprintf("inv %d", sm.BoardInvalidated))
	}
	postsPart := fmt.Sprintf("posts %d", sm.BoardPosts)
	if len(postDetail) > 0 {
		postsPart += " (" + strings.Join(postDetail, ", ") + ")"
	}

	var expDetail []string
	if sm.BoardMeanBytes > 0 {
		expDetail = append(expDetail, fmt.Sprintf("mean %dB", sm.BoardMeanBytes))
	}
	if sm.BoardExposedOmitted > 0 {
		expDetail = append(expDetail, fmt.Sprintf("omitted %d", sm.BoardExposedOmitted))
	}
	expPart := fmt.Sprintf("exposed %d/%d att", sm.BoardExposedAttempts, sm.BoardEligibleAttempts)
	if len(expDetail) > 0 {
		expPart += " (" + strings.Join(expDetail, ", ") + ")"
	}

	var readPart string
	switch {
	case sm.BoardReadInstrumented > 0:
		pct := float64(sm.BoardReadObserved) * 100 / float64(sm.BoardReadInstrumented)
		if sm.BoardReadUnknown > 0 {
			readPart = fmt.Sprintf("reads %d/%d (%.0f%%, unknown %d)", sm.BoardReadObserved, sm.BoardReadInstrumented, pct, sm.BoardReadUnknown)
		} else {
			readPart = fmt.Sprintf("reads %d/%d (%.0f%%)", sm.BoardReadObserved, sm.BoardReadInstrumented, pct)
		}
	case sm.BoardReadUnknown > 0:
		readPart = fmt.Sprintf("reads 0/0 (unknown %d)", sm.BoardReadUnknown)
	case sm.BoardExposedAttempts > 0:
		readPart = "reads 0/0"
	}

	parts := []string{postsPart, expPart}
	if readPart != "" {
		parts = append(parts, readPart)
	}
	return "board: " + strings.Join(parts, "  ")
}

func formatStatsSummaryFunnelLine(f *api.SummaryFunnel) string {
	if f == nil || f.Requested == 0 {
		return ""
	}
	parts := []string{
		fmt.Sprintf("req %d", f.Requested),
		fmt.Sprintf("offered %d", f.Offered),
		fmt.Sprintf("dispatched %d", f.Dispatched),
		fmt.Sprintf("accepted %d", f.Accepted),
		fmt.Sprintf("abstained %d", f.Abstained),
	}
	if f.Rejected > 0 {
		parts = append(parts, fmt.Sprintf("rejected %d", f.Rejected))
	}
	if f.ExpiredOrPreempted > 0 {
		parts = append(parts, fmt.Sprintf("expired %d", f.ExpiredOrPreempted))
	}
	skipped := f.SkippedNoEvidence + f.SkippedCooldown + f.SkippedNoModel + f.SkippedEmptyExcerpt
	if skipped > 0 {
		var reasons []string
		if f.SkippedNoEvidence > 0 {
			reasons = append(reasons, fmt.Sprintf("no_evidence %d", f.SkippedNoEvidence))
		}
		if f.SkippedCooldown > 0 {
			reasons = append(reasons, fmt.Sprintf("cooldown %d", f.SkippedCooldown))
		}
		if f.SkippedNoModel > 0 {
			reasons = append(reasons, fmt.Sprintf("no_model %d", f.SkippedNoModel))
		}
		if f.SkippedEmptyExcerpt > 0 {
			reasons = append(reasons, fmt.Sprintf("empty_excerpt %d", f.SkippedEmptyExcerpt))
		}
		parts = append(parts, fmt.Sprintf("skipped %d (%s)", skipped, strings.Join(reasons, ", ")))
	}
	return "summaries: " + strings.Join(parts, "  ")
}

// agentCounts counts a run's agents by state, and its failed checks only
// when there are any: checks are not agents. A run without agents is "".
func agentCounts(run *model.Run) string {
	agents, failedChecks := map[model.TaskState]int{}, 0
	for _, t := range run.Tasks {
		switch {
		case t.Spec.Kind == model.KindAgent:
			agents[t.State]++
		case t.State.Terminal() && t.State != model.StateDone && t.State != model.StateCancelled:
			failedChecks++
		}
	}
	if len(agents) == 0 {
		return ""
	}
	out := runCounts(agents)
	if failedChecks > 0 {
		out += "; " + plural(failedChecks, "failed check")
	}
	return out
}

func runCounts(m map[model.TaskState]int) string {
	var counts []string
	for _, st := range slices.Sorted(maps.Keys(m)) {
		counts = append(counts, fmt.Sprintf("%d %s", m[st], st))
	}
	return strings.Join(counts, ", ")
}

func runNodes(c *cli, args []string) int {
	fs, lf := c.leadFlags("nodes")
	models := fs.Bool("models", false, "show advertised models by harness and current inference slot use")
	if _, code, ok := c.parseMixed(fs, args, 0, 0); !ok {
		return code
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	nodes, err := s.API().Nodes(ctx)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(nodes)
	}
	if len(nodes) == 0 {
		fmt.Fprintln(c.stdout, "no nodes have registered; `swarm server` runs this machine's node")
		return exitOK
	}
	if *models {
		writeModelsTable(c.stdout, nodes)
	} else {
		writeNodesTable(c.stdout, nodes)
	}
	return exitOK
}

func writeNodesTable(w io.Writer, nodes []api.NodeView) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	total := ui.FleetSlots(nodes)
	var cpuUsed, cpuTotal, cpuRsv float64
	var memUsed, memTotal, memAvail, memRsv int
	var anyHost bool
	for _, n := range nodes {
		var ready []string
		for _, h := range slices.Sorted(maps.Keys(n.Info.Harnesses)) {
			if n.Info.Harnesses[h].Ready {
				ready = append(ready, h)
			}
		}
		slots := formatSlots(ui.BusySlots(n), n.Waiting, n.Info.MaxTasks, n.Info.MaxTasks == 0)
		state := ui.NodeState(n)
		if n.Info.Priority != 0 {
			state = fmt.Sprintf("%s (p=%d)", state, n.Info.Priority)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", n.ID, state,
			slots, formatNodeCPU(n), formatNodeMem(n), strings.Join(ready, " "))
		var aliases []string
		for _, h := range slices.Sorted(maps.Keys(n.Info.Harnesses)) {
			hs := n.Info.Harnesses[h]
			for _, a := range slices.Sorted(maps.Keys(hs.Aliases)) {
				aliases = append(aliases, fmt.Sprintf("%s:%s=%s", h, a, hs.Aliases[a]))
			}
		}
		if len(aliases) > 0 {
			fmt.Fprintf(tw, "\taliases: %s\n", strings.Join(aliases, ", "))
		}
		if len(n.Info.ModelLimits) > 0 {
			var lims []string
			for _, m := range slices.Sorted(maps.Keys(n.Info.ModelLimits)) {
				lims = append(lims, fmt.Sprintf("%s=%d", m, n.Info.ModelLimits[m]))
			}
			fmt.Fprintf(tw, "\tmodel_limits: %s\n", strings.Join(lims, ", "))
		}
		for _, p := range n.Info.Problems {
			fmt.Fprintf(tw, "\tproblem: %s\n", p)
		}
		if n.Outdated && !n.Updating {
			fmt.Fprintf(tw, "\toutdated: running %s (differs from server)\n", n.Info.Version)
		}
		if n.State == api.NodeOffline {
			continue
		}
		cpuRsv += n.ReservedCPU
		memRsv += n.ReservedMiB
		if n.Host != nil {
			anyHost = true
			cpuUsed += n.Host.CPUUsedCores
			cpuTotal += n.Host.CPUCores
			memUsed += n.Host.MemUsedMiB
			memTotal += n.Host.MemTotalMiB
			memAvail += n.Host.MemAvailableMiB
		} else {
			cpuUsed += n.ReservedCPU
			cpuTotal += n.Info.CPU
			memUsed += n.ReservedMiB
			memTotal += n.Info.MemoryMiB
			memAvail += max(0, n.Info.MemoryMiB-n.ReservedMiB)
		}
	}
	if total.Online > 1 {
		cpuCol := fmt.Sprintf("cpu %.1f/%.1f", cpuRsv, cpuTotal)
		memCol := fmt.Sprintf("mem %s/%s", formatMiB(memRsv), formatMiB(memTotal))
		if anyHost {
			cpuCol = fmt.Sprintf("cpu %.1f/%.1f (rsv %.1f)", cpuUsed, cpuTotal, cpuRsv)
			memCol = fmt.Sprintf("mem %s/%s (%s avail, rsv %s)", formatMiB(memUsed), formatMiB(memTotal), formatMiB(memAvail), formatMiB(memRsv))
		}
		slots := formatSlots(total.Busy, total.Waiting, total.Busy+total.Free, total.Unlimited)
		fmt.Fprintf(tw, "total\t%d online\t%s\t%s\t%s\t\n", total.Online, slots, cpuCol, memCol)
	}
	tw.Flush()
}

func formatSlots(used, waiting, capacity int, unlimited bool) string {
	var s string
	switch {
	case unlimited:
		s = fmt.Sprintf("%d running (unlimited slots)", used)
	case capacity == 0:
		s = "no slots"
	default:
		s = fmt.Sprintf("%d/%d running", used, capacity)
	}
	if waiting > 0 {
		s += fmt.Sprintf(", %d waiting", waiting)
	}
	return s
}

func formatNodeCPU(n api.NodeView) string {
	if n.Host != nil && n.Host.CPUCores > 0 {
		return fmt.Sprintf("cpu %.1f/%.1f (rsv %.1f)", n.Host.CPUUsedCores, n.Host.CPUCores, n.ReservedCPU)
	}
	return fmt.Sprintf("cpu %.1f/%.1f", n.ReservedCPU, n.Info.CPU)
}

func formatNodeMem(n api.NodeView) string {
	if n.Host != nil && n.Host.MemTotalMiB > 0 {
		return fmt.Sprintf("mem %s/%s (%s avail, rsv %s)", formatMiB(n.Host.MemUsedMiB), formatMiB(n.Host.MemTotalMiB), formatMiB(n.Host.MemAvailableMiB), formatMiB(n.ReservedMiB))
	}
	return fmt.Sprintf("mem %s/%s", formatMiB(n.ReservedMiB), formatMiB(n.Info.MemoryMiB))
}

func formatMiB(n int) string {
	if n >= 1024 {
		return fmt.Sprintf("%.1f GiB", float64(n)/1024)
	}
	return fmt.Sprintf("%d MiB", n)
}

func runDrain(c *cli, args []string) int {
	fs, lf := c.leadFlags("drain")
	off := fs.Bool("off", false, "take new work again")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	if err := s.API().Drain(ctx, model.NodeID(pos[0]), api.DrainRequest{Drain: !*off}); err != nil {
		return c.fail(notFound(err, "`swarm nodes` lists them"))
	}
	if *off {
		fmt.Fprintf(c.stdout, "%s takes new work again\n", pos[0])
	} else {
		fmt.Fprintf(c.stdout, "%s is draining: it finishes what it holds and takes nothing new\n", pos[0])
	}
	return exitOK
}

func runNodesRevoke(c *cli, args []string) int {
	fs, lf := c.leadFlags("nodes revoke")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	id := model.NodeID(pos[0])
	if err := s.API().RevokeNode(ctx, id); err != nil {
		return c.fail(notFound(err, "`swarm nodes` lists them"))
	}
	if lf.json {
		return c.emit(map[string]any{"node": id, "revoked": true})
	}
	fmt.Fprintf(c.stdout, "revoked node %s\n", id)
	return exitOK
}

// runEvents prints a run's events as JSON lines. With --follow it keeps
// long-polling until the run is closed; --exec runs a command per event with
// the event on its stdin, which is how lifecycle hooks are written.
func runEvents(c *cli, args []string) int {
	fs, lf := c.leadFlags("events")
	follow := fs.Bool("follow", false, "keep printing new events until the run closes")
	receipts := fs.Bool("receipts", false, "emit finished attempt receipts with the original event seq")
	execCmd := fs.String("exec", "", "run this shell command once per event, with the event on stdin")
	after := fs.Uint64("after", 0, "start after this seq")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	run, seq, closed := model.RunID(pos[0]), *after, false
	var stream client.ReceiptStream
	if *receipts {
		// --after filters output only. Earlier events define the attempt's
		// model, task, timestamps and whether a result can still win.
		seq = 0
	}
	for {
		wait := time.Duration(0)
		if *follow {
			wait = 55 * time.Second
		}
		resp, err := s.API().Events(ctx, run, seq, wait)
		if err != nil {
			if ctx.Err() != nil {
				return exitOK
			}
			return c.fail(notFound(err, "`swarm runs` lists this checkout's, `swarm runs --all` every one"))
		}
		for _, ev := range resp.Events {
			seq = ev.Seq
			closed = closed || ev.Type() == model.EvRunClosed
			var row any = ev
			if *receipts {
				receipt, err := stream.Apply(ev)
				if err != nil {
					return c.fail(err)
				}
				if receipt == nil || ev.Seq <= *after {
					continue
				}
				row = receipt
			}
			line, err := json.Marshal(row)
			if err != nil {
				return c.fail(err)
			}
			if _, err := fmt.Fprintf(c.stdout, "%s\n", line); err != nil {
				return c.fail(err)
			}
			if *execCmd != "" {
				c.hook(*execCmd, line)
			}
		}
		if !*follow || (closed && (*receipts || len(resp.Events) == 0)) {
			return exitOK
		}
	}
}

// notFound adds where the right names are listed to the server's "no such"
// refusal.
func notFound(err error, next string) error {
	var ae *api.Error
	if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
		return fmt.Errorf("%w; %s", err, next)
	}
	return err
}

// hook runs one --exec command. A failing hook is reported and the stream
// goes on: one bad event must not stop the rest.
func (c *cli) hook(command string, event []byte) {
	cmd := exec.Command("sh", "-c", command)
	cmd.Stdin = bytes.NewReader(append(event, '\n'))
	cmd.Stdout, cmd.Stderr = c.stdout, c.stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(c.stderr, "swarm events: --exec: %v\n", err)
	}
}
