package store

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"

	"github.com/vitarb/swarm/internal/model"
)

func openBolt(t *testing.T, path string) *Bolt {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestBoltReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swarm.db")
	s := openBolt(t, path)
	mustAppend(t, s, "r1", ev(1, "a"))
	mustAppend(t, s, "r1", ev(2, ""))
	mustAppend(t, s, "r2", ev(1, ""))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = openBolt(t, path)
	got, err := s.Events("r1", 0)
	if err != nil || len(got) != 2 || got[0].Key != "a" {
		t.Fatalf("after reopen: %+v, %v", got, err)
	}
	if seq, dup, err := s.Append("r1", ev(3, "a")); err != nil || !dup || seq != 1 {
		t.Errorf("key forgotten across reopen: %d, %v, %v", seq, dup, err)
	}
	mustAppend(t, s, "r1", ev(3, ""))
}

func TestBoltSecondOpenFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swarm.db")
	openBolt(t, path)
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("a second Open of a locked file succeeded")
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func TestBoltCompactShrinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swarm.db")
	s := openBolt(t, path)
	big := strings.Repeat("x", 16<<10)
	for i := uint64(1); i <= 600; i++ { // ~10 MB
		e := ev(i, "")
		e.Body.(*model.MessagePosted).Body = big
		mustAppend(t, s, "big", e)
	}
	mustAppend(t, s, "small", ev(1, "k"))
	mustAppend(t, s, "small", ev(2, ""))
	before := fileSize(t, path)

	if err := s.Delete("big"); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	after := fileSize(t, path)
	if after > before/10 {
		t.Fatalf("file %d bytes before, %d after compaction", before, after)
	}
	if _, err := os.Stat(path + ".compact"); !os.IsNotExist(err) {
		t.Errorf("scratch file left behind: %v", err)
	}
	got, err := s.Events("small", 0)
	if err != nil || len(got) != 2 {
		t.Fatalf("small run after compaction: %v, %v", got, err)
	}
	mustAppend(t, s, "small", ev(3, ""))

	// The compacted file is the one a restart reads.
	s.Close()
	s = openBolt(t, path)
	if got, err := s.Events("small", 0); err != nil || len(got) != 3 {
		t.Fatalf("after reopen: %v, %v", got, err)
	}
	if ids, _ := s.Runs(); len(ids) != 1 {
		t.Errorf("Runs after reopen = %v", ids)
	}
}

func TestBoltNodeRecordsPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swarm.db")
	s := openBolt(t, path)
	mustAppend(t, s, "r1", ev(1, "k"))
	if err := s.SaveNode("n1", []byte(`{"info":{"epoch":3},"lastSeen":"2026-03-04T05:06:07Z"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveNode("n2", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = openBolt(t, path)
	nodes, err := s.Nodes()
	if err != nil || len(nodes) != 2 || string(nodes["n1"]) != `{"info":{"epoch":3},"lastSeen":"2026-03-04T05:06:07Z"}` {
		t.Fatalf("nodes after reopen: %v, %v", nodes, err)
	}
	if err := s.DeleteNode("n1"); err != nil {
		t.Fatal(err)
	}
	if nodes, _ := s.Nodes(); len(nodes) != 1 || nodes["n2"] == nil {
		t.Fatalf("nodes after delete: %v", nodes)
	}
	// The reserved bucket never looks like a run, before or after compaction.
	if ids, _ := s.Runs(); len(ids) != 1 || ids[0] != "r1" {
		t.Fatalf("runs = %v", ids)
	}
}

func TestBoltRejectsBodylessEvent(t *testing.T) {
	s := openBolt(t, filepath.Join(t.TempDir(), "swarm.db"))
	if _, _, err := s.Append("r1", model.Event{Seq: 1}); err == nil {
		t.Fatal("event without a body accepted")
	}
	if ids, _ := s.Runs(); len(ids) != 0 {
		t.Fatalf("a failed append created a run: %v", ids)
	}
}

const crashEnv = "SWARM_STORE_CRASH_HELPER"

// TestBoltCrashSafety kills a process that is appending as fast as it can and
// checks that every event it saw acknowledged is in the file.
func TestBoltCrashSafety(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swarm.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestBoltCrashHelper$")
	cmd.Env = append(os.Environ(), crashEnv+"="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var acked uint64
	lines := bufio.NewScanner(out)
	for acked < 200 && lines.Scan() {
		if n, err := strconv.ParseUint(lines.Text(), 10, 64); err == nil {
			acked = n
		}
	}
	cmd.Process.Kill()
	cmd.Wait()
	if acked < 200 {
		t.Fatalf("helper acknowledged only %d events", acked)
	}

	s := openBolt(t, path)
	got, err := s.Events("r1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if uint64(len(got)) < acked {
		t.Fatalf("%d events acknowledged, %d survived", acked, len(got))
	}
	for i, e := range got {
		if e.Seq != uint64(i+1) {
			t.Fatalf("event %d has seq %d", i, e.Seq)
		}
	}
	// The log continues where it stopped.
	mustAppend(t, s, "r1", ev(uint64(len(got))+1, ""))
}

// TestBoltCrashHelper is the process TestBoltCrashSafety kills. It prints the
// seq of every acknowledged append and never closes the store.
func TestBoltCrashHelper(t *testing.T) {
	path := os.Getenv(crashEnv)
	if path == "" {
		t.Skip("helper process for TestBoltCrashSafety")
	}
	s, err := Open(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for seq := uint64(1); ; seq++ {
		if _, _, err := s.Append("r1", ev(seq, fmt.Sprintf("k%d", seq))); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println(seq)
	}
}

func TestBoltRejectsIncompatibleFormat(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version *string
		want    string
	}{
		{"unversioned", nil, "unversioned"},
		{"missing version", new(""), "unversioned"},
		{"future version", new("999"), "999"},
		{"malformed version", new("oops"), "oops"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.db")
			db, err := bolt.Open(path, fileMode, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Update(func(tx *bolt.Tx) error {
				if _, err := tx.CreateBucket(bucketNodes); err != nil || tc.version == nil {
					return err
				}
				b, err := tx.CreateBucket(bucketFormat)
				if err != nil || *tc.version == "" {
					return err
				}
				return b.Put(keyVersion, []byte(*tc.version))
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// A rejected open must also release bbolt's exclusive lock.
			for range 2 {
				s, err := Open(path)
				if err == nil {
					s.Close()
					t.Fatal("accepted incompatible event store")
				}
				for _, want := range []string{path, tc.want, "SWARM_STATE_DIR"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("missing %q in %v", want, err)
					}
				}
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("rejected open changed the database: %v", err)
			}
		})
	}
}

func TestBoltFormatInterruptedInitialization(t *testing.T) {
	// Simulate a crash after bbolt initializes the file but before the
	// transaction writing Swarm's format marker commits.
	path := filepath.Join(t.TempDir(), "events.db")
	db, err := bolt.Open(path, fileMode, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openBolt(t, path)
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := s.view(func(tx *bolt.Tx) error {
		if b := tx.Bucket(bucketFormat); b == nil || string(b.Get(keyVersion)) != formatVersion {
			t.Error("missing format marker")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Append("_format", ev(1, "")); !errors.Is(err, model.ErrInvalid) {
		t.Errorf("append to metadata bucket: %v", err)
	}
	if err := s.Delete("_format"); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete metadata bucket: %v", err)
	}
}

func TestBoltMalformedRunBucketsRejectWithoutPanic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	s := openBolt(t, path)
	if err := s.update(func(tx *bolt.Tx) error {
		if _, err := tx.CreateBucket([]byte("r-no-sub")); err != nil {
			return err
		}
		rb, err := tx.CreateBucket([]byte("r-empty-events"))
		if err != nil {
			return err
		}
		if _, err := rb.CreateBucket(bucketKeys); err != nil {
			return err
		}
		_, err = rb.CreateBucket(bucketEvents)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Events("r-no-sub", 0); err == nil || !strings.Contains(err.Error(), "missing events bucket") {
		t.Fatalf("missing events bucket: got %v", err)
	}
	if _, _, err := s.Append("r-no-sub", ev(1, "k1")); err == nil || !strings.Contains(err.Error(), "missing events or keys bucket") {
		t.Fatalf("append missing buckets: got %v", err)
	}
	if _, err := s.Events("r-empty-events", 0); err == nil || !strings.Contains(err.Error(), "empty event log") {
		t.Fatalf("empty full event log: got %v", err)
	}
	// Incremental read (after > 0) on an existing run with no new events still succeeds with empty slice.
	if got, err := s.Events("r-empty-events", 1); err != nil || len(got) != 0 {
		t.Fatalf("incremental read: got %v, err=%v", got, err)
	}
}
