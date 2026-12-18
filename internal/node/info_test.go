package node

import (
	"context"
	"testing"

	"github.com/vitarb/swarm/internal/config"
)

func TestDescribePriorityAliasesAndModelLimits(t *testing.T) {
	cfg := config.Node{
		Priority:  10,
		MaxTasks:  4,
		CPU:       16,
		MemoryMiB: 32768,
		Harness: config.ByHarness[config.NodeHarness]{
			Pi: config.NodeHarness{
				Aliases: map[string]string{
					"qwen4":    "qwen4-local/qwen4-35b-mxfp8",
					"deepseek": "deepseek-local/deepseek-v4.1-flash-1214",
				},
			},
		},
		Model: map[string]config.ModelLimit{
			"deepseek":                    {MaxConcurrent: 1},
			"qwen4-local/qwen4-35b-mxfp8": {MaxConcurrent: 4},
			"qwen4":                       {MaxConcurrent: 3}, // stricter than 4
		},
	}
	n := &Node{
		o: Options{
			Config:     cfg,
			Unconfined: true,
			Getenv:     func(string) string { return "" },
		},
		epoch: 1,
	}
	info := n.describe(context.Background())
	if info.Priority != 10 {
		t.Fatalf("info.Priority = %d, want 10", info.Priority)
	}
	if got := info.Harnesses["pi"].Aliases["qwen4"]; got != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("pi alias qwen4 = %q", got)
	}
	// Alias-keyed deepseek cap canonicalizes onto the concrete selector.
	if got := info.ModelLimits["deepseek-local/deepseek-v4.1-flash-1214"]; got != 1 {
		t.Fatalf("concrete deepseek cap = %d, want 1", got)
	}
	// Stricter alias cap (3) beats looser concrete cap (4).
	if got := info.ModelLimits["qwen4-local/qwen4-35b-mxfp8"]; got != 3 {
		t.Fatalf("concrete qwen4 cap = %d, want 3", got)
	}
}
