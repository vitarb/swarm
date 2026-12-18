package node

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestBriefSyntheticGitBaselineOrientation(t *testing.T) {
	as := api.Assignment{
		Task:      model.TaskSpec{ID: "accept-1"},
		Base:      model.Base{Head: "b10995f13abcdef0123456789abcdef012345678", Dirty: true},
		Workspace: model.Workspace{GitBaseline: true},
		From:      []api.ResultRef{{Task: "int-1"}},
	}
	got := brief(as)
	want := `Git HEAD in /workspace is a synthetic one-commit baseline derived from source b10995f13abc (+ dirty tree) and merged inputs; prior git history is unavailable (use git diff HEAD and git status --short for your edits, and /inputs/ for upstream patches).`
	if !strings.Contains(got, want) {
		t.Fatalf("brief missing synthetic git baseline orientation:\ngot:\n%s\nwant substring:\n%s", got, want)
	}

	// Read-only variant omits "your edits" wording.
	as.Task.ReadOnly = true
	as.From = nil
	as.Base.Dirty = false
	gotRO := brief(as)
	wantRO := `Git HEAD in /workspace is a synthetic one-commit baseline derived from source b10995f13abc; prior git history is unavailable (inspect upstream patches under /inputs/).`
	if !strings.Contains(gotRO, wantRO) {
		t.Fatalf("read-only brief mismatch:\ngot:\n%s\nwant substring:\n%s", gotRO, wantRO)
	}

	// Scratch or GitBaseline=false must omit the sentence.
	as.Workspace.GitBaseline = false
	if strings.Contains(brief(as), "synthetic one-commit baseline") {
		t.Fatalf("GitBaseline=false emitted synthetic baseline line")
	}
}
