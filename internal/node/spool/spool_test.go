package spool

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/runtime"
)

func TestJobRoundTrip(t *testing.T) {
	d := Dir(t.TempDir())
	if err := d.Create(); err != nil {
		t.Fatal(err)
	}
	job := Job{
		Attempt: "r-1-1", Kind: model.KindAgent, Harness: "claude",
		Sandbox: runtime.Sandbox{
			Workspace: d.Work(), Home: d.Home(), Socket: d.Socket(),
			Binds: []runtime.Bind{{Source: "/opt/x", Target: "/opt/y"}},
			Env:   map[string]string{"A": "b"}, CPUs: 1.5, Argv: []string{"claude", "--print"},
		},
		Stdin: d.Prompt(), Secrets: []string{"tok"},
		Resources: model.Resources{CPU: 1.5, MemoryMiB: 2048, PIDs: 256, TimeoutSeconds: 60},
	}
	if err := WriteJSON(d.Job(), job); err != nil {
		t.Fatal(err)
	}
	var got Job
	if err := ReadJSON(d.Job(), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, job) {
		t.Errorf("job changed in a round trip:\n got %+v\nwant %+v", got, job)
	}
	if st, _ := os.Stat(d.Job()); st.Mode().Perm() != 0o600 {
		t.Errorf("job.json mode %v, want 0600: it lists secrets", st.Mode().Perm())
	}
	left, _ := filepath.Glob(filepath.Join(string(d), ".*"))
	if len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

func TestReadMissing(t *testing.T) {
	d := Dir(t.TempDir())
	var r Result
	if err := ReadJSON(d.Result(), &r); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want fs.ErrNotExist", err)
	}
}

func TestLogNamesAreFiles(t *testing.T) {
	d := Dir("/x")
	for _, name := range []string{api.LogStream, api.LogStderr, api.LogSamples, api.LogOutput} {
		if got, want := d.Log(name), "/x/spool/"+name; got != want {
			t.Errorf("Log(%s) = %s, want %s", name, got, want)
		}
	}
}
