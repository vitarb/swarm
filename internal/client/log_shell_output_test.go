package client

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
)

func TestRenderLogShellOutputAndVerboseMode(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	fastMS := int64(250)
	slowMS := int64(2400)
	errMS := int64(1200)
	encode := func(e api.LogEvent) string {
		b, _ := json.Marshal(e)
		return string(b) + "\n"
	}
	raw := "" +
		encode(api.LogEvent{T: t0, Kind: "init", Summary: "started"}) +
		encode(api.LogEvent{T: t0.Add(1 * time.Second), Kind: "tool_end", Tool: "read", Summary: "read completed", DurationMS: &fastMS}) +
		encode(api.LogEvent{T: t0.Add(3 * time.Second), Kind: "tool_end", Tool: "bash", Summary: "bash completed", DurationMS: &slowMS, Output: "line1\nline2\nline3"}) +
		encode(api.LogEvent{T: t0.Add(5 * time.Second), Kind: "tool_end", Tool: "bash", Summary: "bash failed", Error: true, DurationMS: &errMS, Output: "e1\ne2\ne3\ne4"})

	// Default mode: hides fast non-shell tool_end, shows compact 1-line tail for successful shell,
	// and shows ALL captured tail lines for failed shell + durations.
	def := renderLog([]byte(raw))
	if strings.Contains(def, "read completed") {
		t.Fatalf("default log should hide fast non-shell tool_end:\n%s", def)
	}
	if !strings.Contains(def, "(2.4s)") || !strings.Contains(def, "| line3") || strings.Contains(def, "| line1") {
		t.Fatalf("default log should show duration and 1-line tail for successful shell:\n%s", def)
	}
	if !strings.Contains(def, "(1.2s)") || !strings.Contains(def, "| e1") || !strings.Contains(def, "| e4") {
		t.Fatalf("default log should show all captured lines for failed shell:\n%s", def)
	}

	// Verbose mode: shows fast non-shell tool_end AND all 3 captured lines of successful shell!
	verb := renderLogWithOptions([]byte(raw), true)
	if !strings.Contains(verb, "read completed (250ms)") {
		t.Fatalf("verbose log should show fast non-shell duration:\n%s", verb)
	}
	if !strings.Contains(verb, "| line1") || !strings.Contains(verb, "| line2") || !strings.Contains(verb, "| line3") {
		t.Fatalf("verbose log should show all successful shell tail lines:\n%s", verb)
	}
}
