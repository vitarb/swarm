package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

func TestWriteNodesTable(t *testing.T) {
	t.Run("waiting attempts release slots and zero means unlimited", func(t *testing.T) {
		nodes := []api.NodeView{
			{ID: "n1", State: api.NodeReady, Attempts: 3, Waiting: 2, Info: api.NodeInfo{MaxTasks: 2}},
			{ID: "n2", State: api.NodeReady, Attempts: 1},
		}
		var buf bytes.Buffer
		writeNodesTable(&buf, nodes)
		out := strings.Join(strings.Fields(buf.String()), " ")
		for _, want := range []string{
			"n1 ready 1/2 running, 2 waiting",
			"n2 ready 1 running (unlimited slots)",
			"total 2 online 2 running (unlimited slots), 2 waiting",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
		nodes[1].State = api.NodeDraining
		buf.Reset()
		writeNodesTable(&buf, nodes)
		out = strings.Join(strings.Fields(buf.String()), " ")
		if !strings.Contains(out, "total 2 online 2/3 running, 2 waiting") {
			t.Errorf("draining host should provide no free slots:\n%s", out)
		}
	})

	t.Run("single node with host telemetry", func(t *testing.T) {
		var buf bytes.Buffer
		writeNodesTable(&buf, []api.NodeView{{
			ID: "n1", State: api.NodeReady, Attempts: 2, ReservedCPU: 2, ReservedMiB: 4096,
			Info: api.NodeInfo{
				CPU: 128, MemoryMiB: 257057, MaxTasks: 2,
				Harnesses: map[string]api.HarnessStatus{"pi": {Installed: true, Ready: true}},
			},
			Host: &api.HostUsage{
				CPUCores: 128, CPUUsedCores: 38.4, Load1: 58.0,
				MemTotalMiB: 257057, MemAvailableMiB: 204967, MemUsedMiB: 52090,
			},
		}})
		out := buf.String()
		for _, want := range []string{"n1", "cpu 38.4/128.0 (rsv 2.0)", "mem 50.9 GiB/251.0 GiB (200.2 GiB avail, rsv 4.0 GiB)", "pi"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
		if strings.Contains(out, "total") {
			t.Errorf("single node should not print total row:\n%s", out)
		}
	})

	t.Run("multi-node sums online hosts and excludes offline", func(t *testing.T) {
		var buf bytes.Buffer
		writeNodesTable(&buf, []api.NodeView{
			{
				ID: "n1", State: api.NodeReady, Attempts: 2, ReservedCPU: 2, ReservedMiB: 4096,
				Info: api.NodeInfo{CPU: 128, MemoryMiB: 262144, MaxTasks: 4},
				Host: &api.HostUsage{CPUCores: 128, CPUUsedCores: 30, MemTotalMiB: 262144, MemAvailableMiB: 204800, MemUsedMiB: 57344},
			},
			{
				ID: "n2", State: api.NodeReady, Attempts: 1, ReservedCPU: 1, ReservedMiB: 2048,
				Info: api.NodeInfo{CPU: 16, MemoryMiB: 65536, MaxTasks: 2},
				Host: &api.HostUsage{CPUCores: 16, CPUUsedCores: 4.5, MemTotalMiB: 65536, MemAvailableMiB: 49152, MemUsedMiB: 16384},
			},
			{
				ID: "n3", State: api.NodeOffline, Attempts: 0,
				Info: api.NodeInfo{CPU: 32, MemoryMiB: 131072, MaxTasks: 4},
			},
		})
		out := buf.String()
		for _, want := range []string{
			"total",
			"2 online",
			"3/6 running",
			"cpu 34.5/144.0 (rsv 3.0)",
			"mem 72.0 GiB/320.0 GiB (248.0 GiB avail, rsv 6.0 GiB)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
	})

	t.Run("unhealthy node does not display as ready or inflate schedulable slots", func(t *testing.T) {
		var buf bytes.Buffer
		writeNodesTable(&buf, []api.NodeView{
			{
				ID: "ok1", State: api.NodeReady, Attempts: 1, ReservedCPU: 1, ReservedMiB: 2048,
				Info: api.NodeInfo{CPU: 8, MemoryMiB: 16384, MaxTasks: 4},
			},
			{
				ID: "bad1", State: api.NodeReady, Attempts: 0,
				Info: api.NodeInfo{CPU: 8, MemoryMiB: 16384, MaxTasks: 4, Problems: []string{"pasta: missing"}},
			},
			{
				ID: "busy", State: api.NodeDraining, Attempts: 1,
				Info: api.NodeInfo{CPU: 8, MemoryMiB: 16384, MaxTasks: 4},
			},
		})
		out := strings.Join(strings.Fields(buf.String()), " ")
		for _, want := range []string{"bad1 unhealthy", "problem: pasta: missing", "busy draining", "total 3 online 2/5 running"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
	})
}

func TestWriteStatsTableBoardAndSummaryFunnel(t *testing.T) {
	t.Run("omits board and funnel lines when zero", func(t *testing.T) {
		var buf bytes.Buffer
		writeStatsTable(&buf, &api.StatsResponse{
			Summary: api.StatsSummary{Runs: 2, Agents: 4, AvgAgents: 2.0, Attempts: 4},
		})
		out := buf.String()
		if strings.Contains(out, "board:") || strings.Contains(out, "summaries:") {
			t.Fatalf("zero telemetry should omit board/summaries lines:\n%s", out)
		}
	})

	t.Run("renders board read telemetry and summary funnel", func(t *testing.T) {
		var buf bytes.Buffer
		writeStatsTable(&buf, &api.StatsResponse{
			Summary: api.StatsSummary{
				Runs:                  1,
				Agents:                20,
				AvgAgents:             20.0,
				Attempts:              20,
				AppliedTasks:          20,
				LocalAttempts:         15,
				LocalTokens:           2_100_000,
				CloudAttempts:         5,
				CloudTokens:           1_900_000,
				QueueWaitMedSeconds:   0,
				QueueWaitMaxSeconds:   146,
				QueueWaitSumSeconds:   646,
				WallSeconds:           726,
				WorkerSpanSeconds:     411,
				LeadTailSeconds:       315,
				BoardPosts:            6,
				BoardWarnings:         2,
				BoardDecisions:        1,
				BoardInvalidated:      1,
				BoardEligibleAttempts: 10,
				BoardExposedAttempts:  4,
				BoardExposedOmitted:   2,
				BoardReadInstrumented: 4,
				BoardReadObserved:     3,
				BoardReadUnknown:      1,
				BoardMeanBytes:        748,
				SummaryFunnel: &api.SummaryFunnel{
					Requested:          12,
					SkippedNoEvidence:  4,
					SkippedCooldown:    2,
					SkippedNoModel:     1,
					Offered:            5,
					Dispatched:         5,
					Accepted:           3,
					Abstained:          1,
					ExpiredOrPreempted: 1,
				},
			},
		})
		out := buf.String()
		for _, want := range []string{
			"economics: local 15 att (2.1M tok, 52%)  cloud 5 att (1.9M tok, 48%)  applied 20/20",
			"timing: wall 726s  workers 411s  lead_tail 315s (43%)  queue med 0s max 146s sum 646s",
			"board: posts 6 (warn 2, dec 1, inv 1)",
			"exposed 4/10 att (mean 748B, omitted 2)",
			"reads 3/4 (75%, unknown 1)",
			"summaries: req 12  offered 5  dispatched 5  accepted 3  abstained 1  expired 1  skipped 7 (no_evidence 4, cooldown 2, no_model 1)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
	})
}

func TestInspectStatFlagRequiresDiffView(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"inspect", "t1", "result", "--stat"}, &stdout, &stderr, func(string) string { return "" }, t.TempDir())
	if code != exitUsage || !strings.Contains(stderr.String(), "--stat requires the diff view") {
		t.Fatalf("inspect --stat on result view = code %d stderr=%q", code, stderr.String())
	}
}

func TestApplySkipConflictsRequiresBatchMode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", "t1", "abcdef12", "--skip-conflicts"}, &stdout, &stderr, func(string) string { return "" }, t.TempDir())
	if code != exitUsage || !strings.Contains(stderr.String(), "--skip-conflicts requires") {
		t.Fatalf("apply --skip-conflicts single = code %d stderr=%q", code, stderr.String())
	}
}
