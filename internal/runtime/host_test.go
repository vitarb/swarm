package runtime

import (
	"strings"
	"testing"
)

func TestMissingSandboxTools(t *testing.T) {
	// Even when bwrap is missing, a first install needs to know about pasta.
	t.Setenv("PATH", t.TempDir())
	findings := probeSandbox(t.Context(), "", "")
	if len(findings) != 2 || findings[0].Name != "bwrap" || findings[0].Package != "bubblewrap" || findings[1].Name != "pasta" || findings[1].Package != "passt" {
		t.Fatalf("missing packages: %+v", findings)
	}
	if f := checkGit(t.Context()); f.Level != LevelFail || f.Package != "git" {
		t.Fatalf("missing git: %+v", f)
	}
}

func TestNamespaceRemediation(t *testing.T) {
	hint := userNSHint("Operation not permitted")
	if !strings.Contains(hint, "userns") || strings.Contains(hint, "userns=0") {
		t.Fatalf("recommend a scoped policy: %s", hint)
	}
}
