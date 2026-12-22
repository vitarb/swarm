package supervisor

import (
	"slices"
	"testing"
)

func TestUnwrapSandboxWrappersAndCollectDescendants(t *testing.T) {
	// Synthetic process tree:
	//   100 pasta
	//     101 bwrap
	//       102 bwrap
	//         103 claude          <- harness root (must NOT be signalled)
	//           104 sh            <- child tool shell (signalled after leaf)
	//             105 go          <- leaf child tool (signalled first)
	//               106 compile   <- deepest leaf (signalled very first)
	//           107 rg            <- sibling child tool
	procs := map[int]*procNode{
		100: {pid: 100, ppid: 1, name: "pasta", children: []int{101}},
		101: {pid: 101, ppid: 100, name: "bwrap", children: []int{102}},
		102: {pid: 102, ppid: 101, name: "bwrap", children: []int{103}},
		103: {pid: 103, ppid: 102, name: "claude", children: []int{104, 107}},
		104: {pid: 104, ppid: 103, name: "sh", children: []int{105}},
		105: {pid: 105, ppid: 104, name: "go", children: []int{106}},
		106: {pid: 106, ppid: 105, name: "compile"},
		107: {pid: 107, ppid: 103, name: "rg"},
	}

	roots := unwrapSandboxWrappers(procs, 100)
	if !slices.Equal(roots, []int{103}) {
		t.Fatalf("unwrapSandboxWrappers = %v, want [103]", roots)
	}
	var targets []int
	for _, r := range roots {
		collectDescendantsPostOrder(procs, r, &targets)
	}
	want := []int{106, 105, 104, 107}
	if !slices.Equal(targets, want) {
		t.Fatalf("targets = %v, want %v", targets, want)
	}

	// Harness with no child subprocesses produces zero targets (never signals harness).
	idle := map[int]*procNode{
		200: {pid: 200, ppid: 1, name: "codex"},
	}
	idleRoots := unwrapSandboxWrappers(idle, 200)
	if !slices.Equal(idleRoots, []int{200}) {
		t.Fatalf("idle roots = %v, want [200]", idleRoots)
	}
	var idleTargets []int
	for _, r := range idleRoots {
		collectDescendantsPostOrder(idle, r, &idleTargets)
	}
	if len(idleTargets) != 0 {
		t.Fatalf("idle targets = %v, want empty", idleTargets)
	}
}
