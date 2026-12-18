package supervisor

import (
	"os"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/node/spool"
)

func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestFinish(t *testing.T) {
	t.Parallel()
	d := newDir(t, cmdJob("", "true"))
	start := time.Now()
	if code := Finish(d, env(map[string]string{"SERVICE_RESULT": "exit-code", "EXIT_CODE": "exited", "EXIT_STATUS": "3"})); code != 0 {
		t.Fatalf("Finish returned %d", code)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("took %v", took)
	}
	var f spool.Final
	if err := spool.ReadJSON(d.Final(), &f); err != nil {
		t.Fatal(err)
	}
	// Unconfined: the cgroup is the test's, not the attempt's.
	if want := (spool.Final{ServiceResult: "exit-code", ExitCode: "exited", ExitStatus: "3"}); f != want {
		t.Errorf("final %+v, want %+v", f, want)
	}
}

func TestFinishWithoutJob(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(spool.Dir){
		"garbled job": func(d spool.Dir) { writeFile(t, d.Job(), "{") },
		"no job":      func(d spool.Dir) { os.Remove(d.Job()) },
		// The supervisor never ran: not even spool/ exists.
		"nothing": func(d spool.Dir) { os.RemoveAll(string(d)); os.Mkdir(string(d), 0o700) },
	} {
		t.Run(name, func(t *testing.T) {
			d := newDir(t, cmdJob("", "true"))
			prepare(d)
			if code := Finish(d, env(map[string]string{"SERVICE_RESULT": "signal", "EXIT_CODE": "killed", "EXIT_STATUS": "KILL"})); code != 0 {
				t.Fatalf("Finish returned %d", code)
			}
			var f spool.Final
			if err := spool.ReadJSON(d.Final(), &f); err != nil {
				t.Fatal(err)
			}
			// This test's cgroup is no swarm unit, so its figures are not read.
			if want := (spool.Final{ServiceResult: "signal", ExitCode: "killed", ExitStatus: "KILL"}); f != want {
				t.Errorf("final %+v, want %+v", f, want)
			}
		})
	}
}

func TestFinishIdempotent(t *testing.T) {
	t.Parallel()
	d := newDir(t, cmdJob("", "true"))
	e := env(map[string]string{"SERVICE_RESULT": "success", "EXIT_CODE": "exited", "EXIT_STATUS": "0"})
	Finish(d, e)
	first := readFile(t, d.Final())
	if code := Finish(d, e); code != 0 {
		t.Fatalf("second Finish returned %d", code)
	}
	if second := readFile(t, d.Final()); second != first {
		t.Errorf("second run wrote %q, first %q", second, first)
	}
	entries, _ := os.ReadDir(d.Spool())
	if len(entries) != 1 {
		t.Errorf("spool holds %d entries, want final.json alone", len(entries))
	}
}
