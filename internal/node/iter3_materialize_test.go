package node

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// TestMaterializeGroupedConflictsAndInputIndex verifies S2 (/inputs/_conflicts/)
// and S3 (/inputs/_index.json) end-to-end when two parallel slices conflict on
// a shared hotspot file while each also contributes non-conflicting files.
func TestMaterializeGroupedConflictsAndInputIndex(t *testing.T) {
	e := newEnv(t, false)
	n := e.node("n1")
	spec := testSpec()
	spec.Workspace.GitBaseline = true
	spec.Checks = []model.CheckSpec{{Name: "unit", Command: "true", Required: true, Resources: spec.Defaults.Resources}}
	run := e.createRun(spec)

	// f1 merges cleanly; f2 and f3 both conflict on shared.txt while adding clean files.
	e.declare(run, agent("f1", "FAKE_WRITE:shared.txt:line1-f1\nFAKE_WRITE:f1.go:package p\nFAKE_PUBLISH:f1.md:ok\n"))
	e.declare(run, agent("f2", "FAKE_WRITE:shared.txt:line1-f2\nFAKE_WRITE:f2.go:package p\nFAKE_PUBLISH:f2.md:ok\n"))
	e.declare(run, agent("f3", "FAKE_WRITE:shared.txt:line1-f3\nFAKE_WRITE:f3.go:package p\n"))
	for _, id := range []model.TaskID{"f1", "f2", "f3"} {
		v := e.waitState(run, id, model.StateDone, model.StateFailed)
		if v.Run.Task(id).State != model.StateDone {
			t.Fatalf("%s did not finish done: %s", id, v.Run.Task(id).State)
		}
	}

	release := filepath.Join(t.TempDir(), "release")
	acc := agent("accept", "TEST_HOLD:"+release+"\n")
	acc.Stage = "accept"
	acc.From = []model.TaskID{"f1", "f2", "f3"}
	acc.FromConflict = "ref"
	e.declare(run, acc)

	id := e.newestAttempt(run, "accept", api.StageRunning)
	d := n.attemptDir(id)

	// 1. Verify /inputs/_conflicts/manifest.json groups shared.txt across f2 and f3.
	rawManifest, err := os.ReadFile(filepath.Join(d.Inputs(), "_conflicts", "manifest.json"))
	if err != nil {
		t.Fatalf("missing _conflicts/manifest.json: %v", err)
	}
	var cm conflictManifest
	if err := json.Unmarshal(rawManifest, &cm); err != nil {
		t.Fatalf("invalid manifest.json: %v", err)
	}
	if !slices.Equal(cm.ByPath["shared.txt"], []string{"f2", "f3"}) {
		t.Fatalf("manifest by_path[shared.txt] = %v, want [f2 f3]", cm.ByPath["shared.txt"])
	}
	if len(cm.Slices) != 2 {
		t.Fatalf("manifest slices = %d, want 2: %+v", len(cm.Slices), cm.Slices)
	}
	for _, sl := range cm.Slices {
		if !slices.Equal(sl.ConflictedPaths, []string{"shared.txt"}) {
			t.Errorf("%s conflicted_paths = %v, want [shared.txt]", sl.Task, sl.ConflictedPaths)
		}
		wantClean := sl.Task + ".go"
		if !slices.Equal(sl.CleanPaths, []string{wantClean}) {
			t.Errorf("%s clean_paths = %v, want [%s]", sl.Task, sl.CleanPaths, wantClean)
		}
		if !sl.CleanPatchApplyable {
			t.Errorf("%s clean_patch_applyable = false, want true", sl.Task)
		}
		confBytes, err := os.ReadFile(filepath.Join(d.Inputs(), "_conflicts", sl.Task, "conflicts.patch"))
		if err != nil || !strings.Contains(string(confBytes), "shared.txt") || strings.Contains(string(confBytes), wantClean) {
			t.Errorf("%s conflicts.patch unexpected (err=%v):\n%s", sl.Task, err, string(confBytes))
		}
		cleanDisk := filepath.Join(d.Inputs(), "_conflicts", sl.Task, "clean.patch")
		cleanBytes, err := os.ReadFile(cleanDisk)
		if err != nil || !strings.Contains(string(cleanBytes), wantClean) || strings.Contains(string(cleanBytes), "shared.txt") {
			t.Errorf("%s clean.patch unexpected (err=%v):\n%s", sl.Task, err, string(cleanBytes))
		}
		// Prove clean.patch actually applies cleanly to the materialized workspace.
		cmd := exec.Command("git", "-C", d.Work(), "apply", "--check", cleanDisk)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("git apply --check %s failed: %v (%s)", cleanDisk, err, string(out))
		}
	}

	// 2. Verify /inputs/_index.json captures merged vs demoted, shared_paths, and mounted specs.
	rawIdx, err := os.ReadFile(filepath.Join(d.Inputs(), "_index.json"))
	if err != nil {
		t.Fatalf("missing _index.json: %v", err)
	}
	var idx inputIndex
	if err := json.Unmarshal(rawIdx, &idx); err != nil {
		t.Fatalf("invalid _index.json: %v", err)
	}
	if idx.BaseDiff != "git diff swarm-base..HEAD" {
		t.Errorf("index base_diff = %q, want git diff swarm-base..HEAD", idx.BaseDiff)
	}
	if idx.ConflictsManifest != "/inputs/_conflicts/manifest.json" {
		t.Errorf("index conflicts_manifest = %q", idx.ConflictsManifest)
	}
	if !slices.Equal(idx.SharedPaths, []string{"shared.txt"}) {
		t.Errorf("index shared_paths = %v, want [shared.txt]", idx.SharedPaths)
	}
	if len(idx.Inputs) != 3 {
		t.Fatalf("index inputs len = %d, want 3", len(idx.Inputs))
	}
	if idx.Inputs[0].Task != "f1" || idx.Inputs[0].Status != "merged" || idx.Inputs[0].Prompt != "/inputs/f1/prompt.md" || idx.Inputs[0].Result != "/inputs/f1/result.md" {
		t.Errorf("index inputs[0] = %+v", idx.Inputs[0])
	}
	if idx.Inputs[1].Task != "f2" || idx.Inputs[1].Status != "demoted" || !slices.Equal(idx.Inputs[1].ConflictedPaths, []string{"shared.txt"}) {
		t.Errorf("index inputs[1] = %+v", idx.Inputs[1])
	}

	// 3. Verify rendered prompt references _index.json, _conflicts/manifest.json, batching, and AutoChecks.
	promptBytes, err := os.ReadFile(d.Prompt())
	if err != nil {
		t.Fatalf("read prompt: %v", err)
	}
	promptStr := string(promptBytes)
	for _, want := range []string{
		"/inputs/_index.json",
		"/inputs/_conflicts/manifest.json",
		"Batch independent reads/searches in parallel",
		"post-run auto-checks: unit",
	} {
		if !strings.Contains(promptStr, want) {
			t.Errorf("accept prompt missing %q:\n%s", want, promptStr)
		}
	}

	// Release held agent so test teardown completes cleanly.
	if err := os.WriteFile(release, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.waitState(run, "accept", model.StateDone, model.StateFailed)
}
