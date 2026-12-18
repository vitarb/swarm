package client

import (
	"context"
	"strings"
	"testing"
)

// An agent whose socket is missing must get an error, never the Lead's role:
// as a Lead it would start a server of its own inside its sandbox and hand
// its tasks to nobody.
func TestAgentWithoutSocketIsNotALead(t *testing.T) {
	agent := map[string]string{envRun: "r1", envTask: "boss", envAttempt: "r1-1", "HOME": t.TempDir()}
	getenv := func(k string) string { return agent[k] }

	id, _, inside, err := detectAttempt(getenv, false)
	if !inside || id.task != "boss" || err == nil || !strings.Contains(err.Error(), "no connection to swarm") {
		t.Fatalf("detectAttempt = %+v inside=%v err=%v", id, inside, err)
	}
	if _, err := Open(context.Background(), Options{Dir: t.TempDir(), Getenv: getenv}); err == nil ||
		!strings.Contains(err.Error(), "no connection to swarm") {
		t.Fatalf("Open as an agent without a socket = %v", err)
	}

	// No identity and no socket: an ordinary Lead.
	if _, _, inside, err := detectAttempt(func(string) string { return "" }, false); inside || err != nil {
		t.Fatalf("a Lead was taken for an agent: inside=%v err=%v", inside, err)
	}
	// Explicit API client or SWARM_AGENT_SOCKET=off without attempt identity skips sandbox socket probe.
	if _, _, inside, err := detectAttempt(func(string) string { return "" }, true); inside || err != nil {
		t.Fatalf("hasAPI Lead was taken for an agent: inside=%v err=%v", inside, err)
	}
	if _, _, inside, err := detectAttempt(func(k string) string {
		if k == envSocket {
			return "off"
		}
		return ""
	}, false); inside || err != nil {
		t.Fatalf("off socket Lead was taken for an agent: inside=%v err=%v", inside, err)
	}
}
