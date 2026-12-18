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
