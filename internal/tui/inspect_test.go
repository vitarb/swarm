package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func TestInspectPublishedFiles(t *testing.T) {
	id := strings.Repeat("c", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/artifacts/"+id {
			t.Errorf("unexpected request %q", req.URL.Path)
		}
		head := "# Report\n**Passed** on privatebox /home/private/repo/notes.md\n"
		io.WriteString(w, head+strings.Repeat("x", previewBytes-len(head)-1)+"界beyond preview")
	}))
	defer server.Close()
	c, err := api.New(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	r := makeRow("review", "done", true)
	r.Files = []model.File{{Path: "report.md", Digest: model.Digest(id), Size: 300000}}
	if got := wantedArtifact(Snapshot{}, r); got != "" {
		t.Fatalf("fetched a published file without opening Files: %q", got)
	}
	s := Snapshot{PinnedID: r.ID, View: client.ViewFiles}
	s.Artifact = artifact{digest: wantedArtifact(s, r)}.fetch(t.Context(), c)
	if a := s.Artifact; !a.truncated || len(a.text) >= previewBytes || !utf8.ValidString(a.text) {
		t.Fatalf("bad preview boundary: %d bytes, err %v", len(a.text), a.err)
	}
	frame := func() string {
		sc := newScrubberForHost(true, "privatebox", "privatebox")
		return strings.Join(renderInspector(s, r, sc, 57, 10), "\n")
	}
	got := frame()
	for _, want := range []string{"File 1/1", "report.md", "Truncated", ansiBright + "Passed"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, "private") || strings.Contains(got, "beyond preview") {
		t.Fatal(got)
	}
	r.Files[0].Path = "example.go"
	s.Artifact = &artifact{digest: id, text: "func check() {}\n\x1b[2J"}
	if got := frame(); !strings.Contains(got, ansiPurple+"func") || strings.Contains(got, "\x1b[2J") {
		t.Fatal(got)
	}
	for _, data := range []string{"\x00unprintable", "\xffunprintable"} {
		s.Artifact = &artifact{digest: id, text: data}
		if got := frame(); !strings.Contains(got, "Binary file") || strings.Contains(got, "unprintable") {
			t.Fatal(got)
		}
	}
}

func TestInspectArtifactRead(t *testing.T) {
	large := strings.Repeat("a", 64)
	missing := strings.Repeat("b", 64)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/artifacts/"+large, func(w http.ResponseWriter, r *http.Request) {
		// No Content-Length. A remote server can stream a very large diff.
		w.(http.Flusher).Flush()
		io.WriteString(w, strings.Repeat("x", previewBytes)+"past limit")
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	c, err := api.New(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	a := artifact{digest: large}.fetch(t.Context(), c)
	if a.err != nil || !a.truncated || len(a.text) != previewBytes || a.digest != large {
		t.Fatalf("unexpected preview, %d bytes truncated=%t err=%v", len(a.text), a.truncated, a.err)
	}
	r := makeRow("docs", "done", true)
	r.Result = large
	if got := strings.Join(renderInspector(Snapshot{Artifact: a}, r, Scrubber{}, 80, 8), ""); !strings.Contains(got, "Truncated") {
		t.Fatal("no indication that output was truncated")
	}
	if a := (artifact{digest: missing}).fetch(t.Context(), c); a.err == nil || a.text != "" {
		t.Error("missing artifact looked like a successful result")
	}
}

func TestInspectSwitchCancelsInFlightPreview(t *testing.T) {
	a, b := makeRow("a1", "done", true), makeRow("a2", "done", true)
	a.Result, b.Result = strings.Repeat("c", 64), strings.Repeat("d", 64)
	started := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/artifacts/"+a.Result, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "incomplete")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	})
	mux.HandleFunc("GET /v1/artifacts/"+b.Result, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "second agent")
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	c, err := api.New(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}

	var loader previewLoader
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithTimeout(t.Context(), 2*apiTimeout)
	defer cancel()
	snap := Snapshot{Page: &ui.Page{Agents: []ui.Row{a, b}}, SelectedID: a.ID}
	loader.update(ctx, &wg, c, &snap, snap.layout(Options{}, 120, 40))
	first := loader.done
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first preview never started")
	}
	snap.SelectedID = b.ID
	loader.update(ctx, &wg, c, &snap, snap.layout(Options{}, 120, 40))
	select {
	case old := <-first:
		if !errors.Is(old.err, context.Canceled) || old.text != "" {
			t.Fatalf("switching agents left a partial or uncanceled preview %+v", old)
		}
	case <-ctx.Done():
		t.Fatal("switch did not cancel the old request")
	}
	select {
	case got := <-loader.done:
		if got.err != nil || got.digest != b.Result || got.text != "second agent" {
			t.Fatalf("wrong preview after selection change %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("no preview for second agent")
	}
}

func TestInspectDecisionAndViewOverrides(t *testing.T) {
	r := makeRow("worker", "done", true)
	r.Patch = &client.Patch{SHA: "patch", Files: 2, Insertions: 3, Deletions: 1}
	r.Result = "final"
	r.Checks = []ui.CheckRow{
		{Check: client.Check{Name: "lint", State: "failed", Advisory: true}, Log: "lint-log"},
		{Check: client.Check{Name: "test", State: "failed", Exit: new(1)}, Log: "test-log"},
	}
	snap := Snapshot{Streams: map[string]*AgentStream{r.ID: {LatestCode: []string{"old snippet"}}}}
	assertPreview := func(digest, body string, want ...string) {
		t.Helper()
		if got := wantedArtifact(snap, r); got != digest {
			t.Fatalf("view %q wants %q, expected %q", snap.View, got, digest)
		}
		snap.Artifact = &artifact{digest: digest, text: body}
		got := strings.Join(renderInspector(snap, r, Scrubber{}, 80, 10), "")
		for _, s := range want {
			if !strings.Contains(got, s) {
				t.Errorf("missing %q in %q", s, got)
			}
		}
		if strings.Contains(got, "old snippet") {
			t.Fatal("stale code displaced final output")
		}
	}
	assertPreview("test-log", "FAIL dispatch", "required", "exit 1", "Apply blocked", "FAIL dispatch")
	snap.View = client.ViewChecks
	snap.CheckIndex = 0
	assertPreview("lint-log", "extra warnings", "advisory", "extra warnings")
	snap.View = client.ViewResult
	if got := strings.Join(renderInspector(snap, r, Scrubber{}, 80, 10), ""); !strings.Contains(got, "Loading") || strings.Contains(got, "extra warnings") {
		t.Fatal("an artifact survived switching views")
	}
	assertPreview("final", "fixed a bug", "fixed a bug")
	snap.View = client.ViewDiff
	assertPreview("patch", "-old\n+new", "2 files", ansiGreen+"+", ansiPurple+"new", ansiRed+"-", ansiText+"old")
	snap.View = ""
	r.Checks[1] = ui.CheckRow{Check: client.Check{Name: "test", State: "running"}}
	r.Settled = false
	assertPreview("", "", "test", "running")
	r.Checks[1].State = "done"
	r.Settled = true
	r.Attention = ui.AttnUnapplied
	assertPreview("final", "review the tests", "review the tests")
	// The explicit review shortcut takes the user straight to the patch.
	monitor := newRunner(Config{})
	monitor.page = &ui.Page{Agents: []ui.Row{r}, Attention: []ui.Attention{{Agent: r.ID, Kind: r.Attention}}}
	press(monitor, 'a')
	snap.View = monitor.sel.view
	assertPreview("patch", "+new", ansiBgAdd+ansiGreen+"+", ansiPurple+"new")
	snap.View = ""
	r.Applied = true
	r.Attention = ""
	assertPreview("final", "all changes applied", "all changes applied")
}

func TestInspectQuestionsAndScroll(t *testing.T) {
	sc := newScrubberForHost(true, "privatebox", "privatebox")
	r := makeRow("worker", "running", false)
	r.Node = "privatebox"
	r.Questions = []client.Message{
		{ID: "m1", Body: "not selected"},
		{ID: "m2", To: "lead:main", Body: "Use privatebox?\nFile /home/alice/project/main.go\n\x1b[2Jnext line\n" + strings.Repeat("界", 64) + "\nlast line"},
	}
	snap := Snapshot{PinnedID: r.ID, MessageID: "m2"}
	const w, h = 40, 6
	frame := func() string {
		t.Helper()
		lines := renderInspector(snap, r, sc, w, h)
		if len(lines) > h {
			t.Fatalf("rendered %d rows for height %d", len(lines), h)
		}
		for _, line := range lines {
			if visibleLen(line) != w {
				t.Fatalf("bad width for %q", line)
			}
		}
		got := strings.Join(lines, "\n")
		for _, leak := range []string{"privatebox", "/home/alice", "\x1b[2J", "not selected"} {
			if strings.Contains(got, leak) {
				t.Fatalf("leaked %q in %q", leak, got)
			}
		}
		return got
	}
	if got := frame(); !strings.Contains(got, "to lead:main") || !strings.Contains(got, "main.go") || !strings.Contains(got, "Use local?") || strings.Contains(got, "last line") {
		t.Fatalf("incorrect top of question %q", got)
	}
	snap.Scroll = inspectorScroll(keyEnd, snap, r, sc, w, h)
	if got := frame(); !strings.Contains(got, "last line") || strings.Contains(got, "Use local?") {
		t.Fatalf("incorrect end of question %q", got)
	}
	snap.View = client.ViewLog
	snap.Scroll = 0
	st := &AgentStream{}
	for i := range 20 {
		st.Events = append(st.Events, api.LogEvent{Kind: "tool_start", Summary: fmt.Sprintf("tool #%02d on privatebox", i)})
	}
	snap.Streams = map[string]*AgentStream{r.ID: st}
	if got := frame(); !strings.Contains(got, "tool #19") || strings.Contains(got, "tool #00") {
		t.Fatalf("unexpected log start %q", got)
	}
	snap.Scroll = inspectorScroll(keyEnd, snap, r, sc, w, h)
	if got := frame(); !strings.Contains(got, "tool #00") || strings.Contains(got, "tool #19") {
		t.Fatalf("unexpected log end %q", got)
	}
	r.Attempt = "new"
	st.AttemptID = "previous"
	if got := frame(); strings.Contains(got, "tool #") {
		t.Fatal("new attempt retained previous log")
	}
}

func TestInspectLiveAndWaiting(t *testing.T) {
	r := makeRow("worker", "running", false)
	r.Activity = &client.Activity{Doing: "go test ./lease", Quiet: 11}
	child := makeRow("indexer", "running", false)
	child.Parent = r.ID
	st := &AgentStream{
		LatestFile: "lease.go",
		LatestCode: []string{"func renew() {}"},
		Events:     []api.LogEvent{{Kind: "tool_start", Summary: r.Activity.Doing}},
	}
	snap := Snapshot{Page: &ui.Page{Agents: []ui.Row{child}}, Streams: map[string]*AgentStream{r.ID: st}}
	frame := func() string { return strings.Join(renderInspector(snap, r, Scrubber{}, 80, 8), "\n") }
	if got := frame(); !strings.Contains(got, "quiet 11s") || !strings.Contains(got, "renew") || strings.Count(got, r.Activity.Doing) != 1 {
		t.Fatalf("incomplete or duplicate activity %q", got)
	}
	r.Activity.Waiting = true
	if got := frame(); !strings.Contains(got, child.ID) || strings.Contains(got, "renew") {
		t.Fatalf("child wait hidden by stale edit %q", got)
	}
	r.Activity = nil
	r.Settled = true
	r.State = "failed"
	r.Why = "worker exited 2"
	if got := frame(); !strings.Contains(got, r.Why) || strings.Contains(got, "renew") {
		t.Fatalf("failure hidden by stale edit %q", got)
	}
}

func TestInspectCompactDiff(t *testing.T) {
	r := makeRow("worker", "done", true)
	r.Patch = &client.Patch{SHA: "patch", Files: 1, Insertions: 1, Deletions: 1}
	hash := strings.Repeat("a", 40)
	body := "diff --git a/file.go b/file.go\nindex " + hash + ".." + hash + " 100644\n--- a/file.go\n+++ b/file.go\n@@ -1 +1 @@\n--- deleted\n+++ added"
	s := Snapshot{Artifact: &artifact{digest: "patch", text: body}}
	frame := func() string { return strings.Join(renderInspector(s, r, Scrubber{}, 100, 10), "\n") }
	preview := frame()
	if strings.Contains(preview, hash) || strings.Count(preview, "file.go") != 1 || !strings.Contains(preview, "1 file  +1") {
		t.Fatalf("verbose or incorrect preview metadata %q", preview)
	}
	plain := sgr.ReplaceAllString(preview, "")
	if !strings.Contains(plain, "--- deleted") || !strings.Contains(plain, "+++ added") || !strings.Contains(preview, ansiBgDelete+ansiRed+"-") || !strings.Contains(preview, ansiBgAdd+ansiGreen+"+") {
		t.Fatal("compact preview removed hunk contents")
	}
	s.PinnedID, s.View = r.ID, client.ViewDiff
	if got := frame(); !strings.Contains(got, hash+".."+hash) || !strings.Contains(got, "--- a/file.go") || !strings.Contains(got, "+++ b/file.go") {
		t.Fatalf("focused diff dropped metadata %q", got)
	}
}

func TestInspectWordBoundaries(t *testing.T) {
	r := makeRow("worker", "running", false)
	r.Questions = []client.Message{{Body: "How many minutes before late arrivals?"}}
	s := Snapshot{PinnedID: r.ID}
	frame := func() string { return strings.Join(renderInspector(s, r, Scrubber{}, 20, 20), "\n") }
	if got := frame(); !strings.Contains(got, "before late") || !strings.Contains(got, "arrivals?") {
		t.Fatalf("question split a word: %q", got)
	}
	s.View = client.ViewLog
	s.Streams = map[string]*AgentStream{r.ID: {Events: []api.LogEvent{{Kind: "message", Summary: "hello world"}}}}
	if got := frame(); !strings.Contains(got, "world") {
		t.Fatalf("log split a word: %q", got)
	}
	r.Result = "result"
	s.View = client.ViewResult
	s.Artifact = &artifact{digest: r.Result, text: "Review the patch together\nA\u0301 💻 界\n\nLongWordLongWordLongWord"}
	if got := frame(); !strings.Contains(got, ansiText+"together") || !strings.Contains(got, "A\u0301 💻 界") || !strings.Contains(got, "LongWordLongWordLo") {
		t.Fatalf("result wrapping: %q", got)
	}
	if rows := wrapProse("👩‍💻e\u0301界\n\nDone", 2); strings.Join(rows, "|") != "👩‍💻|e\u0301|界||Do|ne" {
		t.Fatalf("broken graphemes or empty lines: %q", rows)
	}
}

var sgr = regexp.MustCompile("\x1b\\[[0-9;]*m")

func TestMarkdownInAgentReportAndLog(t *testing.T) {
	const text = "**Result: `go test` passed** and `**literal**`"
	const want = "Result: go test passed and **literal**"
	r := makeRow("worker", "running", false)
	s := Snapshot{View: client.ViewLog, Streams: map[string]*AgentStream{r.ID: {Events: []api.LogEvent{
		{Kind: "message", Summary: text},
		{Kind: "tool_start", Summary: "echo `pwd`"},
	}}}}
	for name, rows := range map[string][]string{
		"report": markdown(text, 80, 1),
		"log":    renderInspector(s, r, Scrubber{}, 80, 8),
	} {
		out := strings.Join(rows, "\n")
		if !strings.Contains(sgr.ReplaceAllString(out, ""), want) || !strings.Contains(out, ansiGreen+"go test") || !strings.Contains(out, ansiBright+" passed") {
			t.Errorf("%s lost nested code or bold style", name)
		}
		if name == "log" && !strings.Contains(out, "echo `pwd`") {
			t.Fatal("tool invocation interpreted as Markdown")
		}
	}
}

func TestDiffColorsCodeWithoutChangingPatch(t *testing.T) {
	const patch = "@@ -1 +1 @@\n-return old()\n+return newValue(42)\n+// **literal**"
	r := makeRow("worker", "done", true)
	r.Patch = &client.Patch{SHA: "patch"}
	s := Snapshot{View: client.ViewDiff, Artifact: &artifact{digest: "patch", text: patch}}
	rows := inspectorBody(s, r, Scrubber{}, 40, 10)
	var plain []string
	for _, row := range rows[1:] {
		plain = append(plain, strings.TrimRight(sgr.ReplaceAllString(row, ""), " "))
	}
	if strings.Join(plain, "\n") != patch || !strings.Contains(rows[2], ansiBgDelete) || !strings.Contains(rows[3], ansiBgAdd) ||
		!strings.Contains(rows[3], ansiPurple+"return") || !strings.Contains(rows[3], ansiOrange+"42") {
		t.Fatal("diff lost source text, change markers, or syntax highlighting")
	}
}

func TestAgentMarkdown(t *testing.T) {
	const text = "## Delivery notes\n\n- **Tests passed** for `parser.go` and /home/alice/project/api.go\n> Review `界`\n```go\nfunc run() {\n  print(\"**raw**\")\n}\n```\n\x1b[2JDone"
	r := makeRow("worker", "done", true)
	r.Result = "result"
	s := Snapshot{PinnedID: r.ID, View: client.ViewResult, Artifact: &artifact{digest: r.Result, text: text}}
	sc := newScrubberForHost(true, "privatehost")
	result := strings.Join(renderInspector(s, r, sc, 55, 30), "\n")
	for _, want := range []string{ansiCyan + "Delivery notes", "•", ansiBright + "Tests passed", ansiGreen + "parser.go", "api.go", "│", ansiPurple + "func", "**raw**", "Done"} {
		if !strings.Contains(result, want) {
			t.Errorf("missing %q in rendered answer", want)
		}
	}
	for _, raw := range []string{"## ", "**Tests", "`parser.go`", "```", "/home/", "\x1b[2J"} {
		if strings.Contains(result, raw) {
			t.Errorf("unrendered markup or unsafe text %q", raw)
		}
	}
	s.View = client.ViewChecks
	r.Checks = []ui.CheckRow{{Log: r.Result}}
	if out := strings.Join(renderInspector(s, r, sc, 55, 30), "\n"); !strings.Contains(out, "**Tests passed**") {
		t.Fatal("check output must stay literal")
	}
}

func TestMarkdownWrapsAcrossStylesAndViews(t *testing.T) {
	r := makeRow("worker", "running", false)
	r.Questions = []client.Message{{Body: "- **Review this change carefully** now"}}
	s := Snapshot{PinnedID: r.ID}
	rows := renderInspector(s, r, Scrubber{}, 20, 12)
	frame := strings.Join(rows, "\n")
	if !strings.Contains(frame, ansiBright+"change carefully") || !strings.Contains(sgr.ReplaceAllString(frame, ""), "\n   change carefully") {
		t.Errorf("bold span or hanging indent lost on wrap: %s", frame)
	}
	preview := strings.Join(snippet("Latest", "NOTES.md", []string{"# Work", "- Try `swarm top`"}, Scrubber{}, 36, 5), "\n")
	if strings.Contains(preview, "# Work") || !strings.Contains(preview, ansiGreen+"swarm top") {
		t.Errorf("unformatted Markdown in live tile: %q", preview)
	}
}

func TestMarkdownDocumentReflowsParagraphs(t *testing.T) {
	lines := []string{"# Guide", "First line", "and *second `leg`*  ", "New line", "- A wrapped", "  list item", "```go", "  one()", "  two()", "```", "2 * 3 * 4"}
	rows := snippet("Latest", "guide.md", lines, Scrubber{}, 40, 16)
	var plain []string
	for _, line := range rows[1:] {
		plain = append(plain, strings.TrimRight(sgr.ReplaceAllString(line, ""), " "))
	}
	if got := strings.Join(plain, "|"); got != " Guide| First line and second leg| New line| • A wrapped list item| go|   one()|   two()| 2 * 3 * 4" {
		t.Fatalf("unexpected line breaks or markup: %q", got)
	}
}

func TestInspectSourceAlignment(t *testing.T) {
	r := makeRow("worker", "done", true)
	r.Result, r.Patch = "result", &client.Patch{SHA: "patch", Files: 1}
	r.Checks = []ui.CheckRow{{Log: "check"}}
	const source = "fmt.Println(someIdentifier)"
	for _, tc := range []struct{ view, text, want string }{
		{client.ViewResult, "```go\n  " + source + "\n```", "  " + source[:16]},
		{client.ViewDiff, "+    " + source, "+    " + source[:13]},
		{client.ViewChecks, "  42    " + source, "  42    " + source[:10]},
	} {
		s := Snapshot{PinnedID: r.ID, View: tc.view}
		s.Artifact = &artifact{digest: wantedArtifact(s, r), text: tc.text}
		got := strings.Join(renderInspector(s, r, Scrubber{}, 20, 20), "\n")
		if !strings.Contains(sgr.ReplaceAllString(got, ""), "\n "+tc.want+" \n") {
			t.Errorf("%s changed source alignment: %q", tc.view, got)
		}
	}
}

func TestInspectFocusCounts(t *testing.T) {
	r := makeRow("worker", "running", false)
	r.Turns, r.ToolErrors = 1, 1
	r.Activity = &client.Activity{Doing: "reviewing"}
	st := &AgentStream{ToolCalls: 1, Events: []api.LogEvent{
		{Kind: "tool_start", Summary: "read file"},
		{Kind: "tool_start", Summary: "open config"},
		{Kind: "message", Summary: "reviewing"},
	}}
	s := Snapshot{PinnedID: r.ID, Streams: map[string]*AgentStream{r.ID: st}}
	got := strings.Join(renderInspector(s, r, Scrubber{}, 80, 10), "\n")
	if !strings.Contains(got, "1 turn  ·  1 tool  ·  1 tool error"+ansiReset) || strings.Count(got, "reviewing") != 1 ||
		!strings.Contains(got, "open config") || !strings.Contains(got, "read file") {
		t.Fatalf("focused activity: %q", got)
	}
}

func TestInspectLiveCheckAndFailedEvidence(t *testing.T) {
	t.Run("live running check tails LogOutput and strips ANSI", func(t *testing.T) {
		body := "\x1b[31mFAIL\x1b[0m pkg/foo\nrunning next\n"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/attempts/chk-1/logs/output" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			w.Header().Set(api.HeaderLogSize, fmt.Sprint(len(body)))
			io.WriteString(w, body)
		}))
		defer srv.Close()
		c, err := api.New(srv.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		r := makeRow("worker", "done", false)
		r.Checks = []ui.CheckRow{{Check: client.Check{Name: "test", State: "running"}, Attempt: "chk-1"}}
		s := Snapshot{PinnedID: r.ID, View: client.ViewChecks}
		digest := wantedArtifact(s, r)
		if digest != "check:chk-1" {
			t.Fatalf("wantedArtifact = %q, want check:chk-1", digest)
		}
		s.Artifact = artifact{digest: digest}.fetch(t.Context(), c)
		got := sgr.ReplaceAllString(strings.Join(renderInspector(s, r, Scrubber{}, 80, 12), "\n"), "")
		if !strings.Contains(got, "FAIL pkg/foo") || strings.Contains(got, "[31m") {
			t.Fatalf("live check output failed to render or strip ANSI: %q", got)
		}
	})

	t.Run("focused failed agent shows errors, stderr, token breakdown, and partial result hint", func(t *testing.T) {
		r := makeRow("worker", "failed", true)
		r.Why = "exit 1"
		r.Result = strings.Repeat("f", 64)
		r.Tokens, r.TokenReported = 67739, true
		r.Usage = &api.TokenUsage{InputTokens: 9042, CacheReadTokens: 52778, OutputTokens: 5919}
		st := &AgentStream{
			Events: []api.LogEvent{
				{Kind: "tool_start", Summary: "go test ./..."},
				{Kind: "error", Error: true, Summary: "compilation failed"},
			},
			Stderr: []string{"fatal: missing symbol foo"},
		}
		s := Snapshot{PinnedID: r.ID, Streams: map[string]*AgentStream{r.ID: st}}
		got := sgr.ReplaceAllString(strings.Join(renderInspector(s, r, Scrubber{}, 90, 18), "\n"), "")
		for _, want := range []string{
			"67.7k tok", "85% cached input", "compilation failed", "Stderr tail",
			"fatal: missing symbol foo", "Partial result recorded",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in failed focus view:\n%s", want, got)
			}
		}
	})

	t.Run("lost check renders lost status and terminal check beats historical lost", func(t *testing.T) {
		status, _ := checkStatus(ui.CheckRow{Check: client.Check{Name: "test", State: "running"}, Lost: true})
		if status != "lost" {
			t.Fatalf("lost check status = %q, want lost", status)
		}
		doneStatus, _ := checkStatus(ui.CheckRow{Check: client.Check{Name: "test", State: "done"}, Lost: true})
		if doneStatus != "passed" {
			t.Fatalf("terminal check with historical lost = %q, want passed", doneStatus)
		}
	})

	t.Run("large completed check artifact preserves tail output and accurate notice", func(t *testing.T) {
		head := strings.Repeat("verbose setup line\n", 18000) // > 256 KiB
		tail := "FAIL TestCriticalAssertion\nassertion failed at line 42\n"
		full := []byte(head + tail)
		sha := strings.Repeat("e", 64)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(string(full)))
		}))
		defer srv.Close()
		c, err := api.New(srv.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		a := artifact{digest: sha, mode: previewCheck}.fetch(t.Context(), c)
		if a.err != nil || !a.truncated || !a.tail {
			t.Fatalf("tail artifact meta = %+v", a)
		}
		if !strings.Contains(a.text, "FAIL TestCriticalAssertion") {
			t.Fatalf("tail preview lost failure output at end of check log")
		}
		r := makeRow("worker", "done", true)
		r.Checks = []ui.CheckRow{{Check: client.Check{Name: "test", State: "failed"}, Log: sha}}
		s := Snapshot{PinnedID: r.ID, View: client.ViewChecks, Artifact: a}
		got := sgr.ReplaceAllString(strings.Join(renderInspector(s, r, Scrubber{}, 90, 12), "\n"), "")
		if !strings.Contains(got, "Truncated · last 256 KiB") {
			t.Fatalf("expected accurate last-256-KiB truncation notice, got:\n%s", got)
		}
	})
}

func TestInspectCheckRefreshLifecycle(t *testing.T) {
	row := makeRow("build", "done", false)
	row.Checks = []ui.CheckRow{{Check: client.Check{Name: "test", State: "running"}, Attempt: "test-1"}}
	r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.PathValue("attempt") != "test-1" || req.PathValue("name") != api.LogOutput {
			t.Errorf("unexpected check request %s", req.URL)
		}
		w.Header().Set(api.HeaderLogSize, "2")
		io.WriteString(w, "ok")
	}, row)
	press(r, 'c')
	var p previewLoader
	var wg sync.WaitGroup
	defer wg.Wait()
	now := time.Now()
	refresh := func(elapsed time.Duration, want bool) {
		t.Helper()
		s := r.snapshot(now.Add(elapsed))
		p.update(t.Context(), &wg, r.cfg.API, &s, s.layout(Options{}, 80, 24))
		if got := p.done != nil; got != want {
			t.Errorf("at %s requested check output = %t, want %t", elapsed, got, want)
		}
		if p.done != nil {
			p.finish(<-p.done, s.Now)
		}
	}
	refresh(0, true)
	refresh(DefaultLogInterval/2, false)
	refresh(DefaultLogInterval, true)
	// The final capture may have no digest. Read the last output only once.
	r.page.Agents[0].Settled = true
	r.page.Agents[0].Checks[0].State = "failed"
	refresh(DefaultLogInterval, true)
	refresh(time.Minute, false)
}

func TestInspectPriorAttemptEvidence(t *testing.T) {
	now := time.Now()
	prior := &model.Attempt{
		ID: "old", Node: "first", SpecRev: 1, Phase: model.PhaseFinished, Model: "provider/resolved",
		Started: now.Add(-24 * time.Second), Finished: now.Add(-7 * time.Second),
		Result: &model.AttemptFinished{Outcome: model.OutcomeFailed, Metrics: model.Metrics{Turns: 3, ToolCalls: 2},
			Usage: model.Usage{InputTokens: new(int64(108)), CacheReadTokens: new(int64(83)), OutputTokens: new(int64(12))}},
	}
	task := &model.Task{
		State: model.StateRunning, SpecRev: 2,
		Spec:       model.TaskSpec{ID: "build", Kind: model.KindAgent, Model: "retry-model", Harness: "pi"},
		PriorSpecs: []model.SpecRevision{{Seq: 1, Spec: model.TaskSpec{Harness: "codex", Model: "alias", Effort: "high"}}},
		Attempts:   []*model.Attempt{prior, {ID: "new", Node: "next", SpecRev: 2, Phase: model.PhaseRunning}},
	}
	page := ui.Project(&api.RunView{
		Run:  &model.Run{Status: model.StatusOpen, Order: []model.TaskID{"build"}, Tasks: map[model.TaskID]*model.Task{"build": task}},
		Live: map[model.AttemptID]api.Live{"new": {Progress: api.Progress{Turns: 8, Usage: model.Usage{InputTokens: new(int64(999))}}}},
	}, now)
	r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.PathValue("attempt") != "old" {
			t.Errorf("unexpected attempt %s", req.URL)
		}
		body := `{"kind":"message","summary":"started build"}`
		if req.PathValue("name") == api.LogStderr {
			body = "missing dependency"
		}
		w.Header().Set(api.HeaderLogSize, fmt.Sprint(len(body)))
		io.WriteString(w, body)
	}, page.Agents...)
	press(r, 'l')
	press(r, '[')
	s := r.snapshot(now)
	var p previewLoader
	var wg sync.WaitGroup
	defer wg.Wait()
	p.update(t.Context(), &wg, r.cfg.API, &s, s.layout(Options{}, 100, 20))
	if p.done == nil {
		t.Fatal("prior log not requested")
	}
	s.Artifact = <-p.done
	got := sgr.ReplaceAllString(Render(s, Options{}, 100, 20), "")
	for _, want := range []string{"@first", "resolved:high", "17s", "120 tok", "25 in", "3 turns", "2 tools", "started build", "missing dependency"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in prior attempt", want)
		}
	}
	if strings.Contains(got, "retry-model") || strings.Contains(got, "999") || strings.Contains(got, "8 turns") {
		t.Errorf("retry details shown on failed attempt:\n%s", got)
	}
}
