package client

import (
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

func TestLeadHarness(t *testing.T) {
	for _, tc := range []struct {
		name string
		host string
		env  map[string]string
		want string
	}{
		{"terminal", "", nil, ""},
		{"identity only", "", map[string]string{"SWARM_INSTANCE": "codex", "SWARM_SESSION": "claude"}, ""},
		{"claude", "", map[string]string{"CLAUDE_CODE_SESSION_ID": "c"}, "claude"},
		{"codex", "", map[string]string{"CODEX_THREAD_ID": "thread:42/x"}, "codex"},
		{"agy", "", map[string]string{"AGY_CONVERSATION_ID": "a"}, "agy"},
		{"ambiguous", "", map[string]string{"CODEX_THREAD_ID": "x", "AGY_CONVERSATION_ID": "a"}, ""},
		{"managed overrides inherited session", "pi", map[string]string{"CODEX_THREAD_ID": "x"}, "pi"},
		{"lead only suppresses fallback", "opencode", map[string]string{"CLAUDE_CODE_SESSION_ID": "c"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string { return tc.env[key] }
			s, err := Open(t.Context(), Options{
				Dir: t.TempDir(), API: &api.Client{}, Getenv: getenv, LeadHarness: tc.host,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if got := s.LeadHarness(); got != tc.want {
				t.Errorf("lead harness = %q, want %q", got, tc.want)
			}
		})
	}
}
