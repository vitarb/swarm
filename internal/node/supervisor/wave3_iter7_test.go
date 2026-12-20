package supervisor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
	"github.com/vitarb/swarm/internal/scrub"
	"github.com/vitarb/swarm/internal/stream"
)

func TestSupervisorShellOutputDoubleScrubAndCapShedding(t *testing.T) {
	dir := spool.Dir(t.TempDir())
	if err := dir.Create(); err != nil {
		t.Fatal(err)
	}
	// Emit 1) a shell output containing a registered secret (must be scrubbed),
	// 2) enough large events to push stream log past 75% of a small test cap,
	// 3) a subsequent successful shell output (must be shed),
	// 4) a subsequent failed shell output (must be kept!).
	secret := "SUPER_SECRET_TOKEN_XYZ987"
	scriptLines := []string{
		`{"type":"tool_execution_start","toolCallId":"s1","toolName":"bash","args":{"command":"echo secret"}}`,
		`{"type":"tool_execution_end","toolCallId":"s1","toolName":"bash","isError":false,"result":{"content":[{"type":"text","text":"token=` + secret + `"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("x", 600) + `"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("y", 600) + `"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("z", 600) + `"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("a", 600) + `"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("b", 600) + `"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("c", 600) + `"}]}}`,
		`{"type":"tool_execution_start","toolCallId":"s2","toolName":"bash","args":{"command":"echo shed"}}`,
		`{"type":"tool_execution_end","toolCallId":"s2","toolName":"bash","isError":false,"result":{"content":[{"type":"text","text":"SHOULD_BE_SHED"}]}}`,
		`{"type":"tool_execution_start","toolCallId":"s3","toolName":"bash","args":{"command":"false"}}`,
		`{"type":"tool_execution_end","toolCallId":"s3","toolName":"bash","isError":true,"result":{"content":[{"type":"text","text":"KEEP_FAILED_TAIL"}]}}`,
		`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"done"}]}]}`,
	}
	streamFile := filepath.Join(string(dir), "in.jsonl")
	if err := os.WriteFile(streamFile, []byte(strings.Join(scriptLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	job := spool.Job{
		Attempt:    "a1",
		Kind:       model.KindAgent,
		Harness:    "pi",
		Unconfined: true,
		Secrets:    []string{secret},
		Sandbox: runtime.Sandbox{
			Workspace: dir.Work(),
			Home:      dir.Home(),
			Inbox:     dir.Inbox(),
			Argv:      []string{"/bin/cat", streamFile},
		},
	}
	if err := spool.WriteJSON(dir.Job(), job); err != nil {
		t.Fatal(err)
	}
	lim := defaultLimits
	lim.streamLog = 1900 // small cap so 75% (1425B) triggers after 6 messages (~1500B), leaving room for s2 & s3!
	lim.progressEvery = time.Hour
	if code := supervise(context.Background(), dir, lim); code != 0 {
		t.Fatalf("supervise exit = %d", code)
	}
	raw, err := os.ReadFile(dir.Log(api.LogStream))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("secret leaked into stream log:\n%s", raw)
	}
	var toolEnds []api.LogEvent
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var ev api.LogEvent
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Kind == "tool_end" {
			toolEnds = append(toolEnds, ev)
		}
	}
	if len(toolEnds) < 3 {
		t.Fatalf("expected 3 tool_end events before cap, got %d:\n%s", len(toolEnds), raw)
	}
	if !strings.Contains(toolEnds[0].Output, "[REDACTED") {
		t.Fatalf("first shell output not scrubbed: %+v", toolEnds[0])
	}
	if toolEnds[1].Output != "" {
		t.Fatalf("successful shell output past 75%% cap was not shed: %+v", toolEnds[1])
	}
	if !strings.Contains(toolEnds[2].Output, "KEEP_FAILED_TAIL") {
		t.Fatalf("failed shell output past 75%% cap was unexpectedly shed: %+v", toolEnds[2])
	}
}

func TestJudgeAgentRefusalClassification(t *testing.T) {
	runJudge := func(exit int, out stream.Outcome) spool.Result {
		r := &run{
			dir:     spool.Dir(t.TempDir()),
			lim:     defaultLimits,
			sc:      &scrub.Scrubber{},
			job:     spool.Job{Harness: "codex"},
			outcome: out,
			tracker: &stream.Tracker{Harness: "codex", TurnCompleted: exit == 0 && !out.ResultIsError, LastResultText: out.FinalText},
		}
		_ = r.dir.Create()
		r.judgeAgent(exit, false)
		return r.res
	}

	// 1. Codex Daybreak usage-policy refusal (even beyond 200-rune summary) -> FailRefusal, Infra: false.
	res := runJudge(1, stream.Outcome{
		LastErrorMsg:    "invalid_prompt: ...",
		LastErrorDetail: "Your input was flagged as potentially violating our usage policy. Please try again with a different prompt.",
	})
	if res.Error == nil || res.Error.Code != model.FailRefusal || res.Error.Infra {
		t.Fatalf("Daybreak exit refusal = %+v, want FailRefusal Infra=false", res.Error)
	}

	// 2. ResultIsError safety refusal -> FailRefusal, Infra: false.
	res2 := runJudge(0, stream.Outcome{
		ResultIsError:   true,
		LastErrorMsg:    "PROHIBITED_CONTENT",
		LastErrorDetail: "Request blocked by safety filters (PROHIBITED_CONTENT)",
	})
	if res2.Error == nil || res2.Error.Code != model.FailRefusal || res2.Error.Infra {
		t.Fatalf("safety ResultIsError = %+v, want FailRefusal Infra=false", res2.Error)
	}

	// 3. HTTP 401/403 auth or rate-limit errors must NOT be classified as FailRefusal.
	resAuth := runJudge(1, stream.Outcome{
		LastErrorMsg:    "HTTP 403 Unauthorized: usage policy token invalid",
		LastErrorDetail: "HTTP 403 Unauthorized: usage policy token invalid",
	})
	if resAuth.Error == nil || resAuth.Error.Code != model.FailExit {
		t.Fatalf("HTTP 403 misclassified as %+v, want FailExit", resAuth.Error)
	}

	// 4. Clean exit whose prose mentions "violating our usage policy" -> OutcomeDone (never refusal!).
	resProse := runJudge(0, stream.Outcome{
		FinalText: "Documented how Daybreak returns 'violating our usage policy' on security prompts.",
	})
	if resProse.Outcome != model.OutcomeDone || resProse.Error != nil {
		t.Fatalf("clean prose misclassified: outcome=%s err=%+v", resProse.Outcome, resProse.Error)
	}
}
