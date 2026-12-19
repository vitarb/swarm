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

	// Two-commit swarm-base orientation for merged upstream inputs (writable & read-only).
	gotTwo := briefWithOptions(as, nil, briefOptions{hasSwarmBase: true})
	wantTwo := `Git in /workspace has 2 synthetic commits (swarm-base=source b10995f13abc (+ dirty tree), HEAD=merged): git diff swarm-base..HEAD for upstream; git diff HEAD and git status --short for yours.`
	if !strings.Contains(gotTwo, wantTwo) {
		t.Fatalf("two-commit brief mismatch:\ngot:\n%s\nwant substring:\n%s", gotTwo, wantTwo)
	}

	// Read-only variant omits "your edits" wording.
	as.Task.ReadOnly = true
	gotTwoRO := briefWithOptions(as, nil, briefOptions{hasSwarmBase: true})
	wantTwoRO := `Git in /workspace has 2 synthetic commits (swarm-base=source b10995f13abc (+ dirty tree), HEAD=merged): inspect upstream changes with git diff swarm-base..HEAD or /inputs/.`
	if !strings.Contains(gotTwoRO, wantTwoRO) {
		t.Fatalf("two-commit read-only brief mismatch:\ngot:\n%s\nwant substring:\n%s", gotTwoRO, wantTwoRO)
	}

	as.From = nil
	as.Base.Dirty = false
	gotRO := brief(as)
	wantRO := `Git HEAD in /workspace is a synthetic one-commit baseline derived from source b10995f13abc; prior git history is unavailable (inspect upstream patches under /inputs/).`
	if !strings.Contains(gotRO, wantRO) {
		t.Fatalf("read-only brief mismatch:\ngot:\n%s\nwant substring:\n%s", gotRO, wantRO)
	}

	// Scratch or GitBaseline=false must omit the sentence.
	as.Workspace.GitBaseline = false
	if strings.Contains(briefWithOptions(as, nil, briefOptions{hasSwarmBase: true}), "synthetic") {
		t.Fatalf("GitBaseline=false emitted synthetic baseline line")
	}
}
