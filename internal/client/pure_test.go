package client

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestDetectSession(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	root := "/home/u/src/proj"
	byDir := DetectSession(env(), root, "home")
	if !strings.HasPrefix(byDir, "dir-") || len(byDir) != 16 || !model.ValidName(byDir) {
		t.Errorf("directory session %q", byDir)
	}
	if DetectSession(env(), root+"/", "home") != byDir || DetectSession(env(), "/elsewhere", "home") == byDir {
		t.Error("the directory session must follow the cleaned root path on one node")
	}
	cases := []struct {
		env      func(string) string
		session  string
		instance string
		file     string // the cursor file's name
	}{
		{env(), byDir, "", byDir + ".json"},
		{env("SWARM_SESSION", "mine", "CLAUDE_CODE_SESSION_ID", "c"), "mine", "c", "mine~c.json"},
		// The harness's id names the instance, never the session: a Lead
		// and a terminal in one checkout share its agents.
		{env("CLAUDE_CODE_SESSION_ID", "3F2A-9C1B-AAAA"), byDir, "3f2a-9c1b-aaaa", byDir + "~3f2a-9c1b-aaaa.json"},
		{env("CODEX_THREAD_ID", "thread:42/x"), byDir, "thread-42-x", byDir + "~thread-42-x.json"},
		{env("CLAUDE_CODE_SESSION_ID", "c", "CODEX_THREAD_ID", "x"), byDir, "c", byDir + "~c.json"},
		{env("CLAUDE_SESSION_ID", "old", "SWARM_LEAD_SESSION", "old"), byDir, "", byDir + ".json"},
		{env("SWARM_SESSION", "  ", "CODEX_THREAD_ID", "___"), byDir, "", byDir + ".json"},
		{env("SWARM_SESSION", strings.Repeat("a", 100)), strings.Repeat("a", 63), "", strings.Repeat("a", 63) + ".json"},
	}
	for _, c := range cases {
		s := &Session{id: DetectSession(c.env, root, "home"), instance: DetectInstance(c.env), state: "/st"}
		if s.id != c.session || s.instance != c.instance || s.cursorFile() != filepath.Join("/st", c.file) {
			t.Errorf("session %q instance %q file %q, want %q %q %q", s.id, s.instance, s.cursorFile(), c.session, c.instance, c.file)
		}
	}
}

// TestPruneCursors: files untouched for 30 days go, newer ones and the
// current one stay.
func TestPruneCursors(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	ages := map[string]time.Duration{
		"old.json": 31 * 24 * time.Hour, "old~lead.json": 40 * 24 * time.Hour, ".old.json.123": 31 * 24 * time.Hour,
		"mine.json": 90 * 24 * time.Hour, "recent~x.json": 29 * 24 * time.Hour,
	}
	for name, age := range ages {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	pruneCursors(dir, filepath.Join(dir, "mine.json"), now)
	var left []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if strings.Join(left, " ") != "mine.json recent~x.json" {
		t.Errorf("left %v", left)
	}
	pruneCursors(filepath.Join(dir, "missing"), "", now) // no directory yet: nothing to do
}

func TestNextID(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("a1", "")
	b.agent("a3", "")
	b.agent("fix", "")
	b.agent("a3.1", "a3")
	other := newRunBuilder(t)
	other.agent("a7", "")
	s := &Session{me: model.AddrLead}
	if got := s.nextIDWith([]*api.RunView{b.view()}, nil); got != "a4" {
		t.Errorf("lead: got %s, want a4", got)
	}
	if got := s.nextIDWith([]*api.RunView{b.view(), other.view()}, nil); got != "a8" {
		t.Errorf("across runs: got %s, want a8", got)
	}
	if got := s.nextIDWith(nil, nil); got != "a1" {
		t.Errorf("empty: got %s, want a1", got)
	}
	in := &Session{attempt: &attemptID{run: "r1", task: "a3"}, me: "a3"}
	if got := in.nextIDWith([]*api.RunView{b.view()}, nil); got != "a3.2" {
		t.Errorf("attempt: got %s, want a3.2", got)
	}
	longParent := model.TaskID(strings.Repeat("p", 63))
	longSess := &Session{attempt: &attemptID{run: "r1", task: longParent}, me: string(longParent)}
	if got := longSess.nextIDWith(nil, nil); !model.ValidName(string(got)) || !strings.HasSuffix(string(got), ".1") {
		t.Errorf("long parent generated invalid id: %q", got)
	}
}

func TestSHAMatches(t *testing.T) {
	full := string(digestOf("x"))
	cases := []struct {
		in   string
		want bool
	}{
		{full, true},
		{strings.ToUpper(full), true},
		{" " + full[:8] + " ", true},
		{full[:12], true},
		{full[:7], false},
		{"", false},
		{full[1:9], false},
		{full + "0", false},
		{"zzzzzzzz", false},
		{full[:8] + "g", false},
	}
	for _, c := range cases {
		if got := shaMatches(c.in, full); got != c.want {
			t.Errorf("shaMatches(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	if shaMatches("", "") {
		t.Error("an empty sha matched an empty patch")
	}
}

func TestRenderLog(t *testing.T) {
	ev := func(sec int, kind, tool, summary string, isErr bool) string {
		b, _ := json.Marshal(api.LogEvent{T: t0.Add(time.Duration(sec) * time.Second), Kind: kind, Tool: tool, Summary: summary, Error: isErr})
		return string(b) + "\n"
	}
	log := ev(0, "init", "", "model fake", false) +
		ev(3, "tool_start", "Bash", "go test ./...\nsecond line", false) +
		ev(65, "tool_end", "Bash", "exit 1", true) +
		ev(66, "tool_start", "Read", "main.go", false) +
		ev(67, "tool_end", "Read", "Tool completed", false) +
		"not json\n\n" +
		ev(3725, "result", "", "FAKE_OK", false)
	got := renderLog([]byte(log))
	want := []string{
		"    +0s  start       model fake",
		"    +3s  tool        Bash  go test ./...",
		" +1m05s  tool failed Bash  exit 1",
		" +1m06s  tool        Read  main.go",
		"not json",
		" +1h02m  result      FAKE_OK",
	}
	if strings.TrimRight(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
	if renderLog(nil) != "" {
		t.Error("an empty log renders as text")
	}
}

func TestCutStart(t *testing.T) {
	text := "line one\nline two\nline three\n"
	if got := cutStart(text, 15); got != "line three\n" {
		t.Errorf("got %q", got)
	}
	in := cutEnd(text, 9)
	if in.Text != "line one\n" || !in.Truncated || in.Bytes != int64(len(text)) {
		t.Errorf("cutEnd: %+v", in)
	}
}

func TestCursorFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "s.json")
	b := newRunBuilder(t)
	b.agent("a1", "")
	b.agent("a2", "")
	a1 := b.run.Tasks["a1"]

	c := loadCursors(path) // missing: empty
	if c.reported("r1", a1) || c.Seen["r1"] != 0 {
		t.Fatal("a fresh cursor reports something as seen")
	}
	if err := updateCursors(path, func(cur *cursors) {
		cur.markReported("r1", a1)
		cur.see("r1", 7)
	}); err != nil {
		t.Fatal(err)
	}

	// A second process saved meanwhile; both survive.
	if err := updateCursors(path, func(cur *cursors) {
		cur.markReported("r1", b.run.Tasks["a2"])
		cur.see("r1", 5)
	}); err != nil {
		t.Fatal(err)
	}
	got := loadCursors(path)
	if !got.reported("r1", a1) || !got.reported("r1", b.run.Tasks["a2"]) || got.Seen["r1"] != 7 {
		t.Errorf("merged cursors %+v", got)
	}

	// A retry adds an attempt: the agent is due for a report again.
	b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeFailed, nil)
	if got.reported("r1", b.run.Tasks["a1"]) {
		t.Error("an agent with a new attempt still counts as reported")
	}

	// A corrupt file starts afresh instead of failing every wait.
	if err := os.WriteFile(path, []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := loadCursors(path); len(c.Reported) != 0 {
		t.Errorf("corrupt file read as %+v", c)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if e.Name() != "s.json" && e.Name() != "s.json.lock" {
			t.Errorf("temporary files left behind: %v", entries)
			break
		}
	}
}

func TestTitleOf(t *testing.T) {
	if got := titleOf("\n  Fix the parser  \nthen more"); got != "Fix the parser" {
		t.Errorf("got %q", got)
	}
	if got := titleOf(strings.Repeat("x", 200)); len([]rune(got)) != titleLen {
		t.Errorf("title of %d runes", len([]rune(got)))
	}
}

func TestApplicableForcePartialPatch(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("fix", "")
	att := b.attempt("fix", model.PhaseRunning)
	patch := &model.Patch{
		Digest:     digestOf("partial"),
		Commit:     model.GitHash(strings.Repeat("a", 40)),
		Tree:       model.GitHash(strings.Repeat("b", 40)),
		Bytes:      42,
		Files:      1,
		Insertions: 3,
	}
	b.finish(att, model.OutcomeTimedOut, func(af *model.AttemptFinished) { af.Patch = patch })
	v := b.view()
	f := found{view: v, task: v.Run.Tasks["fix"]}
	ag := projectAgent(v, f.task, nil, model.AddrLead, "", time.Now(), HintsCLI)

	// Default apply refuses timed_out, but hints --force and the partial SHA.
	if _, _, _, err := applicable(f, ag, "", HintsCLI, false); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("force=false err = %v, want refusal with --force hint", err)
	}
	// Force apply accepts the terminal partial patch.
	_, got, _, err := applicable(f, ag, "", HintsCLI, true)
	if err != nil || got.Digest != patch.Digest {
		t.Fatalf("force=true got (%v, %v), want digest %s", got, err, patch.Digest)
	}

	// Even with force=true, an active running task is still refused.
	b2 := newRunBuilder(t)
	b2.agent("live", "")
	b2.attempt("live", model.PhaseRunning)
	v2 := b2.view()
	f2 := found{view: v2, task: v2.Run.Tasks["live"]}
	ag2 := projectAgent(v2, f2.task, nil, model.AddrLead, "", time.Now(), HintsCLI)
	if _, _, _, err := applicable(f2, ag2, "", HintsCLI, true); err == nil {
		t.Fatal("force=true allowed applying a running task")
	}
}

func TestEvaluateStallDetection(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("hung", "")
	a1 := b.attempt("hung", model.PhaseRunning)
	b.agent("asking", "")
	a2 := b.attempt("asking", model.PhaseRunning)
	v := b.view()
	v.Live = map[model.AttemptID]api.Live{
		a1: {Progress: api.Progress{Phase: "tool", LastAction: "bash: sleep", IdleSeconds: 185}},
		a2: {Waiting: true, Progress: api.Progress{Phase: "waiting", IdleSeconds: 300}},
	}
	s := &Session{me: model.AddrLead, hints: HintsCLI, now: time.Now}
	byRun := map[model.RunID]*api.RunView{v.Run.ID: v}
	scope := map[model.RunID]bool{v.Run.ID: true}
	watch := []model.RunID{v.Run.ID}
	ops := map[model.RunID]opContext{v.Run.ID: {run: v.Run.ID, actor: model.AddrLead}}
	targets := []target{{v.Run.ID, "hung"}, {v.Run.ID, "asking"}}
	cur := cursors{}

	// Disabled (stallSeconds=0): neither triggers early wakeup.
	res0, _, done0 := s.evaluate(t.Context(), byRun, scope, watch, targets, false, true, false, 0, &cur, ops)
	if done0 || len(res0.Stalled) != 0 {
		t.Fatalf("stall=0: done=%v stalled=%+v", done0, res0.Stalled)
	}
	// Enabled (stallSeconds=120): only non-waiting hung worker wakes wait.
	res1, _, done1 := s.evaluate(t.Context(), byRun, scope, watch, targets, false, true, false, 120, &cur, ops)
	if !done1 || len(res1.Stalled) != 1 || res1.Stalled[0].ID != "hung" {
		t.Fatalf("stall=120: done=%v stalled=%+v", done1, res1.Stalled)
	}

	// Quiet parent with an active child must NOT be flagged stalled.
	b2 := newRunBuilder(t)
	b2.agent("mgr", "")
	ap := b2.attempt("mgr", model.PhaseRunning)
	b2.agent("kid", "mgr")
	b2.attempt("kid", model.PhaseRunning)
	v2 := b2.view()
	v2.Live = map[model.AttemptID]api.Live{
		ap: {Progress: api.Progress{Phase: "tool", LastAction: "bash: swarm wait kid", IdleSeconds: 210}},
	}
	byRun2 := map[model.RunID]*api.RunView{v2.Run.ID: v2}
	scope2 := map[model.RunID]bool{v2.Run.ID: true}
	watch2 := []model.RunID{v2.Run.ID}
	ops2 := map[model.RunID]opContext{v2.Run.ID: {run: v2.Run.ID, actor: model.AddrLead}}
	res2, _, done2 := s.evaluate(t.Context(), byRun2, scope2, watch2, []target{{v2.Run.ID, "mgr"}}, false, true, false, 120, &cur, ops2)
	if done2 || len(res2.Stalled) != 0 {
		t.Fatalf("mgr with active child falsely stalled: done=%v stalled=%+v", done2, res2.Stalled)
	}

	// Permanently blocked child (waiting on a failed input) must NOT suppress stall on parent.
	b3 := newRunBuilder(t)
	b3.agent("mgr", "")
	ap3 := b3.attempt("mgr", model.PhaseRunning)
	b3.agent("dead-in", "")
	b3.finish(b3.attempt("dead-in", model.PhaseRunning), model.OutcomeFailed, nil)
	b3.agent("blocked-kid", "mgr", "dead-in")
	v3 := b3.view()
	v3.Live = map[model.AttemptID]api.Live{
		ap3: {Progress: api.Progress{Phase: "tool", LastAction: "bash: swarm wait blocked-kid", IdleSeconds: 210}},
	}
	byRun3 := map[model.RunID]*api.RunView{v3.Run.ID: v3}
	scope3 := map[model.RunID]bool{v3.Run.ID: true}
	watch3 := []model.RunID{v3.Run.ID}
	ops3 := map[model.RunID]opContext{v3.Run.ID: {run: v3.Run.ID, actor: model.AddrLead}}
	res3, _, done3 := s.evaluate(t.Context(), byRun3, scope3, watch3, []target{{v3.Run.ID, "mgr"}}, false, true, false, 120, &cur, ops3)
	if !done3 || len(res3.Stalled) != 1 || res3.Stalled[0].ID != "mgr" {
		t.Fatalf("mgr with permanently blocked child should stall: done=%v stalled=%+v", done3, res3.Stalled)
	}
}

func TestWaitStallCooldown(t *testing.T) {
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	now := base

	runSuite := func(t *testing.T, newSession func() *Session, persistentDisk bool) {
		t.Helper()
		b := newRunBuilder(t)
		b.agent("a", "")
		attA1 := b.attempt("a", model.PhaseRunning)
		b.agent("b", "")
		attB1 := b.attempt("b", model.PhaseRunning)
		v := b.view()
		v.Live = map[model.AttemptID]api.Live{
			attA1: {Progress: api.Progress{Phase: "tool", LastAction: "bash: test", IdleSeconds: 240}},
			attB1: {Progress: api.Progress{Phase: "tool", LastAction: "bash: build", IdleSeconds: 10}},
		}
		byRun := map[model.RunID]*api.RunView{v.Run.ID: v}
		scope := map[model.RunID]bool{v.Run.ID: true}
		watch := []model.RunID{v.Run.ID}
		ops := map[model.RunID]opContext{v.Run.ID: {run: v.Run.ID, actor: model.AddrLead}}
		owned := map[model.RunID]bool{v.Run.ID: true}
		targets := []target{{v.Run.ID, "a"}, {v.Run.ID, "b"}}

		step := func(s *Session, explicit bool, stallSec int, ownedMap map[model.RunID]bool) (*WaitResult, bool) {
			cur := s.loadSessionCursors()
			res, deliv, done := s.evaluate(t.Context(), byRun, scope, watch, targets, explicit, true, false, stallSec, &cur, ops)
			if done {
				if err := s.commit(res, byRun, deliv, ops, ownedMap); err != nil {
					t.Fatalf("commit: %v", err)
				}
			}
			return res, done
		}

		// t=240s: first stall alert wakes immediately.
		now = base.Add(240 * time.Second)
		s1 := newSession()
		res, done := step(s1, false, 240, owned)
		if !done || len(res.Stalled) != 1 || res.Stalled[0].ID != "a" {
			t.Fatalf("t=240s: want wake on a, got done=%v stalled=%+v", done, res.Stalled)
		}

		// t=241s: immediate re-wait (even from a new CLI session sharing cursor file, or explicit IDs) must NOT spin.
		now = base.Add(241 * time.Second)
		v.Live[attA1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: test", IdleSeconds: 241}}
		s2 := s1
		if persistentDisk {
			s2 = newSession()
		}
		if res, done = step(s2, false, 240, owned); done {
			t.Fatalf("t=241s implicit: expected suppression during cooldown, got wake stalled=%+v", res.Stalled)
		}
		if res, done = step(s2, true, 240, owned); done {
			t.Fatalf("t=241s explicit: expected suppression during cooldown, got wake stalled=%+v", res.Stalled)
		}

		// t=300s: unrelated message wakes wait; res.Stalled still shows a, but must NOT shift a's 480s deadline.
		now = base.Add(300 * time.Second)
		v.Live[attA1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: test", IdleSeconds: 300}}
		v.Run.Messages = append(v.Run.Messages, model.Message{
			Seq: 1, Time: now,
			MessagePosted: model.MessagePosted{
				ID: "m1", Kind: model.MsgQuestion, From: "b", To: model.AddrLead, Recipients: []string{model.AddrLead}, Body: "hi",
			},
		})
		res, done = step(s2, false, 240, owned)
		if !done || len(res.Messages) != 1 || len(res.Stalled) != 1 {
			t.Fatalf("t=300s message: want msg+stalled visibility, got done=%v msgs=%d stalled=%d", done, len(res.Messages), len(res.Stalled))
		}

		// t=400s: b becomes stalled independently; waking on b must NOT shift a's 480s deadline.
		now = base.Add(400 * time.Second)
		v.Live[attA1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: test", IdleSeconds: 400}}
		v.Live[attB1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: build", IdleSeconds: 240}}
		res, done = step(s2, false, 240, owned)
		if !done || len(res.Stalled) != 2 {
			t.Fatalf("t=400s b stalls: want wake with both visible, got done=%v stalled=%d", done, len(res.Stalled))
		}

		// t=479s: 1s before a's re-alert deadline -> still suppressed.
		now = base.Add(479 * time.Second)
		v.Live[attA1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: test", IdleSeconds: 479}}
		v.Live[attB1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: build", IdleSeconds: 319}}
		if _, done = step(s2, false, 240, owned); done {
			t.Fatalf("t=479s: expected suppression 1s before a deadline")
		}

		// t=480s: a hits exact 240s cooldown -> wakes again, while b stays on its own 640s schedule.
		now = base.Add(480 * time.Second)
		v.Live[attA1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: test", IdleSeconds: 480}}
		v.Live[attB1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: build", IdleSeconds: 320}}
		if res, done = step(s2, false, 240, owned); !done || len(res.Stalled) != 2 {
			t.Fatalf("t=480s: expected periodic re-wake for a, got done=%v stalled=%d", done, len(res.Stalled))
		}

		// t=481s: immediately suppressed again for both a and b.
		now = base.Add(481 * time.Second)
		v.Live[attA1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: test", IdleSeconds: 481}}
		v.Live[attB1] = api.Live{Progress: api.Progress{Phase: "tool", LastAction: "bash: build", IdleSeconds: 321}}
		if _, done = step(s2, false, 240, owned); done {
			t.Fatalf("t=481s: expected suppression right after a re-wake")
		}

		// Retry of a creates a new attempt -> immediately invalidates prior attempt's cooldown.
		b.finish(attA1, model.OutcomeFailed, nil)
		attA2 := b.attempt("a", model.PhaseRunning)
		v = b.view()
		v.Live = map[model.AttemptID]api.Live{
			attA2: {Progress: api.Progress{Phase: "tool", LastAction: "bash: retry", IdleSeconds: 240}},
			attB1: {Progress: api.Progress{Phase: "tool", LastAction: "bash: build", IdleSeconds: 325}},
		}
		byRun[v.Run.ID] = v
		now = base.Add(485 * time.Second)
		if res, done = step(s2, false, 240, owned); !done || len(res.Stalled) != 2 {
			t.Fatalf("retry of a: expected immediate stall alert on new attempt, got done=%v stalled=%d", done, len(res.Stalled))
		}

		// Clock rollback: future cursor timestamp must be treated as invalid and replaced on wake.
		now = base.Add(100 * time.Second)
		if res, done = step(s2, false, 240, owned); !done {
			t.Fatalf("clock rollback: expected future cursor timestamp to be invalidated and wake")
		}
		if _, done = step(s2, false, 240, owned); done {
			t.Fatalf("after clock rollback replacement: expected suppression at same timestamp")
		}

		// Threshold shortening: lowering stallSeconds from 240 to 60 wakes once 60s elapsed since last report.
		now = base.Add(160 * time.Second)
		if _, done = step(s2, false, 60, owned); !done {
			t.Fatalf("threshold shortening to 60s at +60s: expected wake")
		}

		// Concurrent wait monotonicity: an older report must not overwrite a newer valid report or newer attempt.
		curCheck := s2.loadSessionCursors()
		tTask := v.Run.Tasks["a"]
		curCheck.markStallReported(v.Run.ID, tTask, attA2, base.Add(120*time.Second), now)
		if got := curCheck.ReportedStalls[reportKey(v.Run.ID, "a")]; !got.ReportedAt.Equal(base.Add(160 * time.Second)) {
			t.Fatalf("older timestamp clobbered newer valid timestamp: got %v", got)
		}
		curCheck.markStallReported(v.Run.ID, tTask, attA1, base.Add(160*time.Second), now)
		if got := curCheck.ReportedStalls[reportKey(v.Run.ID, "a")]; got.Attempt != attA2 {
			t.Fatalf("older attempt clobbered newer retry attempt: got %v", got)
		}
	}

	t.Run("disk_persisted_sessions", func(t *testing.T) {
		stateDir := t.TempDir()
		runSuite(t, func() *Session {
			return &Session{id: "s1", state: stateDir, me: model.AddrLead, hints: HintsCLI, now: func() time.Time { return now }}
		}, true)
	})

	t.Run("in_memory_mcp_session", func(t *testing.T) {
		runSuite(t, func() *Session {
			return &Session{id: "mcp1", state: "", me: model.AddrLead, hints: HintsMCP, now: func() time.Time { return now }}
		}, false)
	})

	t.Run("foreign_unowned_wait_writes_no_cursor", func(t *testing.T) {
		stateDir := t.TempDir()
		b := newRunBuilder(t)
		b.agent("x", "")
		ax := b.attempt("x", model.PhaseRunning)
		v := b.view()
		v.Live = map[model.AttemptID]api.Live{
			ax: {Progress: api.Progress{Phase: "tool", IdleSeconds: 300}},
		}
		s := &Session{id: "foreign", state: stateDir, me: model.AddrLead, hints: HintsCLI, now: func() time.Time { return base }}
		byRun := map[model.RunID]*api.RunView{v.Run.ID: v}
		scope := map[model.RunID]bool{v.Run.ID: true}
		watch := []model.RunID{v.Run.ID}
		ops := map[model.RunID]opContext{v.Run.ID: {run: v.Run.ID, actor: model.AddrLead}}
		cur := s.loadSessionCursors()
		res, deliv, done := s.evaluate(t.Context(), byRun, scope, watch, []target{{v.Run.ID, "x"}}, false, true, false, 240, &cur, ops)
		if !done || len(res.Stalled) != 1 {
			t.Fatalf("foreign wait should still wake: done=%v stalled=%d", done, len(res.Stalled))
		}
		if err := s.commit(res, byRun, deliv, ops, map[model.RunID]bool{}); err != nil {
			t.Fatalf("commit foreign: %v", err)
		}
		if _, err := os.Stat(s.cursorFile()); !os.IsNotExist(err) {
			t.Fatalf("foreign wait must not create cursor file, got err=%v", err)
		}
	})
}
