package scrub

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// What the streaming form guarantees, and so what these tests check:
//
//   - It sees only the sequence of lines, so its output must not depend on
//     how the input is cut into Write calls, and it is always valid UTF-8.
//   - Without private key markers it is Scrub applied line by line; matches
//     spanning "\n" are not seen (the documented limitation).
//   - On a single line it equals Scrub, unless the line leaves a key open:
//     then it writes Scrub(text before the key) + tag, while Scrub sees text
//     and tag together and a pattern may match across the joint ("Cookie:
//     a=xyz" + tag is a 12-character cookie value only in the one-shot form).

var fragments = []string{
	"-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----",
	"-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----",
	"MIIFAKEbody", "sk-ant-FAKEfakeFAKEfake", "ghp_A1A1A1A1A1A1A1A1A1A1", "AKIAFAKEFAKEFAKE1234",
	"API_KEY=FAKEvalue1234", "'password': '", "Authorization: Bearer FAKEtoken12345",
	"Cookie: a=", "https://u:FAKEpass@example.com", "FAKE-fuzz-literal-01", "FAKE-fuzz-",
	"literal-01", "eyJ", "aaaaaaaaaa", ".", "-", "_", "=", ":", " ", "\t", "　", "\r",
	"\n", "\n", "é", "日本", "\U0001f600", "ı", "\xff", "\xe2\x82", "\xed\xa0\x80",
}

func randomInput(rng *rand.Rand) []byte {
	var b []byte
	for range rng.IntN(60) {
		b = append(b, fragments[rng.IntN(len(fragments))]...)
	}
	return b
}

func randomSplits(rng *rand.Rand, n int) []int {
	var splits []int
	for at := 0; n > 0; {
		at += 1 + rng.IntN(1+n/3)
		if at >= n {
			break
		}
		splits = append(splits, at)
	}
	return splits
}

func fuzzScrubber() *Scrubber {
	sc := &Scrubber{}
	sc.Register("FAKE-fuzz-literal-01", "fuzz")
	return sc
}

// checkStream asserts the guarantees above for one input and one chunking.
func checkStream(t *testing.T, sc *Scrubber, input []byte, splits []int) {
	t.Helper()
	whole := stream(t, sc, input, nil)
	if !utf8.ValidString(whole) {
		t.Fatalf("invalid UTF-8 out for %q: %q", input, whole)
	}
	if got := stream(t, sc, input, splits); got != whole {
		t.Fatalf("output depends on chunking %v for %q\n got: %q\nwant: %q", splits, input, got, whole)
	}
	if !bytes.Contains(input, []byte("-----BEGIN")) {
		var want strings.Builder
		for _, line := range bytes.SplitAfter(input, []byte("\n")) {
			body, nl := bytes.CutSuffix(line, []byte("\n"))
			want.WriteString(sc.Scrub(string(body)))
			if nl {
				want.WriteString("\n")
			}
		}
		if whole != want.String() {
			t.Fatalf("Writer differs from per-line Scrub for %q\n got: %q\nwant: %q", input, whole, want.String())
		}
	}
	if !bytes.Contains(input, []byte("\n")) && openKey(strings.ToValidUTF8(string(input), "\uFFFD")) < 0 {
		if want := sc.Scrub(string(input)); whole != want {
			t.Fatalf("single line: Writer differs from Scrub for %q\n got: %q\nwant: %q", input, whole, want)
		}
	}
}

func TestStreamSeededRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261208, 1))
	sc := fuzzScrubber()
	for range 300 {
		input := randomInput(rng)
		if rng.IntN(3) == 0 {
			input = bytes.ReplaceAll(input, []byte("\n"), nil) // more single-line cases
		}
		checkStream(t, sc, input, randomSplits(rng, len(input)))
	}
}

func FuzzStream(f *testing.F) {
	f.Add([]byte("API_KEY=FAKEvalue1234\n-----BEGIN PRIVATE KEY-----\nMIIFAKE\n-----END PRIVATE KEY-----\n"), uint64(1))
	f.Add([]byte("Cookie: a=xyz-----BEGIN PRIVATE KEY-----"), uint64(2))
	f.Add([]byte("\xe2\x82FAKE-fuzz-literal-01\xff sk-ant-FAKEfakeFAKEfake"), uint64(3))
	f.Fuzz(func(t *testing.T, input []byte, seed uint64) {
		checkStream(t, fuzzScrubber(), input, randomSplits(rand.New(rand.NewPCG(seed, 0)), len(input)))
	})
}

type failWriter struct{ n int }

func (w *failWriter) Write(p []byte) (int, error) {
	if w.n == 0 {
		return 0, errors.New("disk full")
	}
	w.n--
	return len(p), nil
}

func TestWriterErrors(t *testing.T) {
	w := NewWriter(&failWriter{n: 1}, &Scrubber{})
	if n, err := w.Write([]byte("one\ntwo\nthree")); err == nil || n != 4 {
		t.Fatalf("Write = %d, %v; want 4 and the underlying error", n, err)
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("Write after a failed Write succeeded")
	}
	if err := w.Close(); err == nil {
		t.Fatal("Close after a failed Write succeeded")
	}

	var out bytes.Buffer
	w = NewWriter(&out, &Scrubber{})
	if _, err := w.Write([]byte("tail")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil || out.String() != "tail" {
		t.Fatalf("Close = %v, output %q", err, out.String())
	}
	if _, err := w.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Write after Close = %v, want ErrClosed", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
}

// One Scrubber shared by goroutines that register and scrub at once, which
// the type documents as safe. Run under -race.
func TestScrubberConcurrent(t *testing.T) {
	sc := &Scrubber{}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			secret := "FAKE-concurrent-0" + string(rune('A'+g))
			sc.Register(secret, "c")
			var out bytes.Buffer
			w := NewWriter(&out, sc)
			for range 200 {
				if _, err := w.Write([]byte("x " + secret + " sk-ant-FAKEfakeFAKEfake\n")); err != nil {
					t.Error(err)
					return
				}
			}
			if err := w.Close(); err != nil {
				t.Error(err)
			}
			if strings.Contains(out.String(), secret) || strings.Contains(out.String(), "sk-ant") {
				t.Errorf("goroutine %d leaked a secret", g)
			}
		})
	}
	wg.Wait()
}
