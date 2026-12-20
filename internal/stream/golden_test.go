package stream

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// The goldens are frozen reference data recorded from the tool's first
// implementation: every normalized event, the idle-line and parse-error
// counts, the tracker state, the session outcome and the final-text
// validation. Each one self-describes the fixture, harness and line limit it
// was recorded with. Time was pinned: every clock read is 500ms after the
// start, so first_event_ms is 500 whenever a line was read.

type goldenEvent struct {
	Kind            string `json:"kind"`
	Summary         string `json:"summary"`
	ToolName        string `json:"tool_name"`
	Text            string `json:"text"`
	IsError         bool   `json:"is_error"`
	Usage           *Usage `json:"usage"`
	UsageCumulative bool   `json:"usage_cumulative"`
	RawType         string `json:"raw_type"`
}

type goldenTracker struct {
	LastResultText            string `json:"last_result_text"`
	LastMessageText           string `json:"last_message_text"`
	ResultIsError             bool   `json:"result_is_error"`
	ErrorAfterOutput          bool   `json:"error_after_output"`
	LastErrorMsg              string `json:"last_error_msg"`
	OversizedEventAfterOutput bool   `json:"oversized_event_after_output"`
	TurnCompleted             *bool  `json:"turn_completed"`
}

type goldenOutcome struct {
	FinalText     string `json:"final_text"`
	ResultIsError bool   `json:"result_is_error"`
	LastErrorMsg  string `json:"last_error_msg"`
	Usage         Usage  `json:"usage"`
	TurnCount     int    `json:"turn_count"`
	ToolCalls     int    `json:"tool_calls"`
	FirstEventMS  *int64 `json:"first_event_ms"`
	LastToolName  string `json:"last_tool_name"`
	Phase         string `json:"phase"`
	LastAction    string `json:"last_action"`
}

type goldenValidation struct {
	OK        bool   `json:"ok"`
	FinalText string `json:"final_text,omitempty"`
	Error     string `json:"error,omitempty"`
	Message   string `json:"message,omitempty"`
}

type golden struct {
	Fixture      string           `json:"fixture"`
	Harness      string           `json:"harness"`
	MaxLineBytes int              `json:"max_line_bytes"`
	Events       []goldenEvent    `json:"events"`
	IdleLines    int              `json:"idle_lines"`
	ParseErrors  int              `json:"parse_errors"`
	Tracker      goldenTracker    `json:"tracker"`
	Outcome      goldenOutcome    `json:"outcome"`
	Validation   goldenValidation `json:"validation"`
}

// replayFixture runs a fixture through the consumer with the goldens' pinned
// clock (start at T, every read at T+500ms) and records the same fields.
func replayFixture(t *testing.T, dir, name, harness string, maxLineBytes int) golden {
	t.Helper()
	d, err := NewDriver(harness)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	got := golden{Fixture: name, Harness: harness, MaxLineBytes: maxLineBytes, Events: []goldenEvent{}}
	c := &Consumer{
		Driver:       d,
		MaxLineBytes: maxLineBytes,
		Now:          func() time.Time { return start.Add(500 * time.Millisecond) },
		Hooks: Hooks{
			Observe: func(ev Event, _ *Progress) {
				got.Events = append(got.Events, goldenEvent{
					Kind: string(ev.Kind), Summary: ev.Summary, ToolName: ev.ToolName, Text: ev.Text,
					IsError: ev.IsError, Usage: ev.Usage, UsageCumulative: !ev.UsageDelta, RawType: ev.RawType,
				})
			},
			Idle: func(*Progress) { got.IdleLines++ },
		},
	}
	tr, out, err := c.Consume(f, NewProgress(harness, start))
	if err != nil {
		t.Fatal(err)
	}
	got.Tracker = goldenTracker{
		LastResultText: tr.LastResultText, LastMessageText: tr.LastMessageText,
		ResultIsError: tr.ResultIsError, ErrorAfterOutput: tr.ErrorAfterOutput,
		LastErrorMsg: tr.LastErrorMsg, OversizedEventAfterOutput: tr.OversizedAfterOutput,
	}
	if harness == "codex" {
		got.Tracker.TurnCompleted = &tr.TurnCompleted
	}
	got.Outcome = goldenOutcome{
		FinalText:     out.FinalText,
		ResultIsError: out.ResultIsError,
		LastErrorMsg:  out.LastErrorMsg,
		Usage:         out.Usage,
		TurnCount:     out.TurnCount,
		ToolCalls:     out.ToolCalls,
		FirstEventMS:  out.FirstEventMS,
		LastToolName:  out.LastToolName,
		Phase:         out.Phase,
		LastAction:    out.LastAction,
	}
	final, err := tr.Validate("events.jsonl")
	switch {
	case err == nil:
		got.Validation = goldenValidation{OK: true, FinalText: final}
	case errors.Is(err, ErrIncomplete):
		got.Validation = goldenValidation{Error: "RuntimeError", Message: err.Error()}
	case errors.Is(err, ErrNoOutput):
		got.Validation = goldenValidation{Error: "ValueError", Message: err.Error()}
	default:
		t.Fatalf("unexpected validation error %v", err)
	}
	return got
}

func loadGoldens(t *testing.T) map[string]golden {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "golden", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no goldens: %v", err)
	}
	out := map[string]golden{}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var g golden
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&g); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		out[g.Fixture] = g
	}
	return out
}

// deliberateFixes lists where this implementation intentionally improves on
// the recorded output; the golden is patched to the current result before
// comparing.
var deliberateFixes = map[string]func(*golden){
	// The recorded message gave the limit in whole MiB, so a 256-byte limit
	// read "0 MiB".
	"synthetic_codex_oversized.jsonl": func(g *golden) {
		g.Validation.Message = "codex emitted an oversized stdout event exceeding 256 bytes after the last " +
			"recorded message; refusing to publish incomplete output"
	},
}

func TestGoldenReplay(t *testing.T) {
	goldens := loadGoldens(t)
	fixtures, _ := filepath.Glob(filepath.Join("testdata", "streams", "*.jsonl"))
	if len(fixtures) != len(goldens) {
		t.Errorf("%d fixtures but %d goldens: every fixture needs a recorded golden", len(fixtures), len(goldens))
	}
	names := make([]string, 0, len(goldens))
	for name := range goldens {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		want := goldens[name]
		if fix := deliberateFixes[name]; fix != nil {
			fix(&want)
		}
		t.Run(strings.TrimSuffix(name, ".jsonl"), func(t *testing.T) {
			got := replayFixture(t, filepath.Join("testdata", "streams"), name, want.Harness, want.MaxLineBytes)
			compareGolden(t, want, got)
		})
	}
}

func compareGolden(t *testing.T, want, got golden) {
	t.Helper()
	n := max(len(want.Events), len(got.Events))
	for i := range n {
		var w, g any = "<missing>", "<missing>"
		if i < len(want.Events) {
			w = want.Events[i]
		}
		if i < len(got.Events) {
			g = got.Events[i]
		}
		if !reflect.DeepEqual(w, g) {
			t.Errorf("event %d:\n got %s\nwant %s", i, dump(g), dump(w))
		}
	}
	want.Events, got.Events = nil, nil
	if !reflect.DeepEqual(want, got) {
		t.Errorf("session mismatch:\n got %s\nwant %s", dump(got), dump(want))
	}
}

func dump(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
