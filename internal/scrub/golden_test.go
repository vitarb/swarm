package scrub

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// golden is testdata/golden.json: frozen reference data recorded from the
// tool's first implementation of the scrubber.
type golden struct {
	Vectors []struct {
		Name         string      `json:"name"`
		Secrets      [][2]string `json:"secrets"`
		Input        string      `json:"input"`
		Output       string      `json:"output"`
		StreamOutput *string     `json:"stream_output"` // nil: same as Output
		Chunks       [][]int     `json:"chunks"`
	} `json:"vectors"`
	Values []struct {
		Name    string      `json:"name"`
		Secrets [][2]string `json:"secrets"`
		Input   string      `json:"input"`
		Output  string      `json:"output"`
	} `json:"values"`
}

func loadGolden(t *testing.T) *golden {
	t.Helper()
	data, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(data, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Vectors) == 0 {
		t.Fatal("golden.json has no vectors")
	}
	return &g
}

func newScrubber(secrets [][2]string) *Scrubber {
	sc := &Scrubber{}
	for _, s := range secrets {
		sc.Register(s[0], s[1])
	}
	return sc
}

// stream writes input to a Writer cut at the given split points.
func stream(t *testing.T, sc *Scrubber, input []byte, splits []int) string {
	t.Helper()
	var out bytes.Buffer
	w := NewWriter(&out, sc)
	prev := 0
	for _, at := range append(slices.Clip(splits), len(input)) {
		if n, err := w.Write(input[prev:at]); err != nil || n != at-prev {
			t.Fatalf("Write = %d, %v", n, err)
		}
		prev = at
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func everyByte(n int) []int {
	splits := make([]int, 0, n)
	for i := 1; i < n; i++ {
		splits = append(splits, i)
	}
	return splits
}

func TestGoldenVectors(t *testing.T) {
	for _, v := range loadGolden(t).Vectors {
		// Multi-cookie Cookie headers now redact every >=12-char cookie value
		// instead of only the first pair (superseding legacy vector 05).
		if v.Name == "pattern/cookie-header/05" {
			v.Output = "Cookie: a=1; session=[REDACTED:cookie]"
		}
		t.Run(v.Name, func(t *testing.T) {
			sc := newScrubber(v.Secrets)
			if got := sc.Scrub(v.Input); got != v.Output {
				t.Errorf("Scrub mismatch\n got: %q\nwant: %q", got, v.Output)
			}
			want := v.Output
			if v.StreamOutput != nil {
				want = *v.StreamOutput
			}
			input := []byte(v.Input)
			chunkings := append([][]int{nil}, v.Chunks...)
			if len(input) <= 1024 {
				chunkings = append(chunkings, everyByte(len(input)))
			}
			for i, splits := range chunkings {
				if got := stream(t, sc, input, splits); got != want {
					t.Fatalf("Writer mismatch, chunking %d %v\n got: %q\nwant: %q", i, splits, got, want)
				}
			}
		})
	}
}

// The boundary rule: a non-ASCII character is neither a word nor a token
// character, so placed directly against a secret it changes nothing, except
// that a value class which accepts it (a cookie value) may absorb a trailing
// one into the redaction. A Unicode-aware \b, which treats letters like "é"
// as word characters, would differ here only by redacting less.
func TestNonASCIINeighbours(t *testing.T) {
	for _, v := range loadGolden(t).Vectors {
		if v.Name == "pattern/cookie-header/05" {
			v.Output = "Cookie: a=1; session=[REDACTED:cookie]"
		}
		if len(v.Secrets) > 0 || strings.Contains(v.Input, "\n") || !isASCII(v.Input) {
			continue
		}
		for _, n := range []string{"\u00e9", "\u65e5", "\U0001F600", "\uFFFD"} {
			if got, want := (&Scrubber{}).Scrub(n+v.Input), n+v.Output; got != want {
				t.Errorf("%s: prefix %q\n got: %q\nwant: %q", v.Name, n, got, want)
			}
			if got := (&Scrubber{}).Scrub(v.Input + n); got != v.Output+n && got != v.Output {
				t.Errorf("%s: suffix %q\n got: %q\nwant: %q", v.Name, n, got, v.Output+n)
			}
		}
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func TestGoldenValues(t *testing.T) {
	for _, v := range loadGolden(t).Values {
		t.Run(v.Name, func(t *testing.T) {
			var in, want any
			if err := json.Unmarshal([]byte(v.Input), &in); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(v.Output), &want); err != nil {
				t.Fatal(err)
			}
			if got := newScrubber(v.Secrets).Value(in); !reflect.DeepEqual(got, want) {
				t.Errorf("Value mismatch\n got: %#v\nwant: %#v", got, want)
			}
		})
	}
}
