package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/scaletest"
	"github.com/vitarb/swarm/internal/ui"
)

// TestScalePTY exercises the real terminal loop, key decoder, long poll and
// log tailers. Run with -count=5 -v without -race for comparable p95s. The
// correctness gates are structural so they apply on slow hosts and with -race.
func TestScalePTY(t *testing.T) {
	const count = 2000
	cfg := scaletest.Scenario{Agents: count, AllRunning: true, Flat: true}
	view := cfg.View(0)

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, err := api.New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/ui/", ui.Handler(c, ui.Options{}))
	nodes := cfg.Nodes()
	mux.HandleFunc("GET /v1/nodes", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(nodes)
	})
	var mu sync.Mutex
	var frames, logs int
	markWaiting := make(chan struct{})
	var waiting bool
	requests := func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return frames, logs
	}
	mux.HandleFunc("GET /v1/runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseUint(r.URL.Query().Get(api.ParamAfter), 10, 64)
		// A fresh revision is always available. The dashboard watch sets
		// the refresh rate just as it would for a busy real cluster.
		// Change progress on both pages while paging between them.
		v := *view
		v.Version = after + 1
		v.Live = maps.Clone(view.Live)
		mu.Lock()
		select {
		case <-markWaiting:
			waiting = true
		default:
		}
		waitingNow := waiting
		mu.Unlock()
		action := "initial"
		if after > 0 {
			action = fmt.Sprintf("refresh-%d", v.Version)
		}
		for _, task := range view.Run.Order[:12] {
			id := view.Run.Tasks[task].Current().ID
			l := v.Live[id]
			l.Waiting = task == "agent-0007" && waitingNow
			l.Progress.LastAction = action
			v.Live[id] = l
		}
		if json.NewEncoder(w).Encode(v) == nil {
			mu.Lock()
			frames++
			mu.Unlock()
		}
	})
	reads := map[string]int{}
	suffix := ` \u001b[32mwork\u001b[0m ` + strings.Repeat("x", 4096) + `"}` + "\n"
	mux.HandleFunc("GET /v1/attempts/{attempt}/logs/{name}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("attempt")
		mu.Lock()
		reads[id]++
		logs++
		mu.Unlock()
		line := `{"kind":"message","summary":"tail-` + id + suffix
		offset, _ := strconv.Atoi(r.URL.Query().Get(api.ParamOffset))
		w.Header().Set(api.HeaderLogSize, strconv.Itoa(offset+len(line)))
		_, _ = io.WriteString(w, line)
	})

	master, slave := openTestPTY(t)
	defer slave.Close()
	resize := func(cols, rows uint16) {
		t.Helper()
		if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols}); err != nil {
			t.Fatal(err)
		}
	}
	resize(120, 40)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{API: c, RunID: string(view.Run.ID), In: slave, Out: slave,
			Interval: 100 * time.Millisecond})
	}()
	defer func() {
		cancel()
		master.Close() // unblock writes even on a failed assertion
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("monitor exit: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("monitor failed to shut down")
		}
	}()

	// Match output from the PTY, including writes split across reads. Time each key until
	// the last tile on the new page appears.
	expect := func(key string, want ...string) time.Duration {
		t.Helper()
		start := time.Now()
		if _, err := master.WriteString(key); err != nil {
			t.Fatal(err)
		}
		if err := master.SetReadDeadline(start.Add(8 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		var buf [8192]byte
		for _, marker := range want {
			for !bytes.Contains(b.Bytes(), []byte(marker)) {
				n, err := master.Read(buf[:])
				if err != nil {
					frames, logs := requests()
					t.Fatalf("key %q waiting for %q: %v (frames=%d, log reads=%d), terminal tail %q",
						key, marker, err, frames, logs, b.Bytes()[max(0, b.Len()-256):])
				}
				b.Write(buf[:n])
			}
		}
		return time.Since(start)
	}
	// Wait for the actual log tails before checking the subscription set.
	// Log readers and the run watch advance independently.
	var tails []string
	for _, task := range view.Run.Order[:6] {
		tails = append(tails, "tail-"+string(view.Run.Tasks[task].Current().ID))
	}
	expect("", tails...)
	// A busy terminal can coalesce revisions. Require a rendered response
	// to a nonzero cursor, without depending on one particular revision.
	expect("", "refresh-")
	mu.Lock()
	firstPage := maps.Clone(reads)
	mu.Unlock()
	if len(firstPage) != 6 {
		t.Errorf("six visible tiles requested logs for %d attempts", len(firstPage))
	}
	for _, task := range view.Run.Order[:6] {
		a := view.Run.Tasks[task].Current()
		if firstPage[string(a.ID)] == 0 {
			t.Fatalf("missing active tile %s", task)
		}
	}

	// Hide the timeline so a matching label can only come from a live tile.
	expect("g", "1–6 of 2000")
	startFrames, startLogs := requests()
	var samples []time.Duration
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for range 20 {
		<-tick.C
		samples = append(samples, expect("\x1b[C", "agent-0012"))
		<-tick.C
		samples = append(samples, expect("\x1b[D", "agent-0006"))
	}
	endFrames, endLogs := requests()
	slices.Sort(samples)
	t.Logf("%d agents, %d key-to-tile samples, run updates=%d, log reads=%d, p95=%v",
		count, len(samples), endFrames-startFrames, endLogs-startLogs, samples[(95*len(samples)-1)/100])

	// A tty opened with O_NOCTTY has no foreground group to receive
	// SIGWINCH. Deliver it explicitly after changing its kernel geometry.
	for _, size := range []struct {
		cols, rows uint16
		span       string
	}{
		{80, 24, "1–4 of 2000"}, {200, 60, "1–6 of 2000"},
	} {
		resize(size.cols, size.rows)
		if err := unix.Kill(os.Getpid(), unix.SIGWINCH); err != nil {
			t.Fatal(err)
		}
		expect("", size.span)
	}
	expect("\x1b[6~", "agent-0012")
	// Worker 7, selected on page two, stops executing. Worker 13 should
	// fill the free slot without sending the operator back to page one.
	// Publish the change at a poll boundary. A response already in flight
	// still contains worker 7 and cannot show the replacement.
	select {
	case markWaiting <- struct{}{}:
	case <-time.After(8 * time.Second):
		t.Fatal("monitor did not request another run update")
	}
	expect("", "agent-0013")
	// End must switch subscriptions and render the final attempt's log.
	last := view.Run.Tasks[view.Run.Order[count-1]].Current()
	expect("\x1b[F", "tail-"+string(last.ID))
	expect("\x1b[H", "agent-0001")
	// A search across the full run must mount the result's live log too.
	target := view.Run.Tasks["agent-1799"].Current()
	expect("/agent-1799\r", "tail-"+string(target.ID))
	expect("q", "\x1b[?1049l")
}

func openTestPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	master := os.NewFile(uintptr(fd), "ptmx")
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		master.Close()
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		t.Fatal(err)
	}
	return master, slave
}
