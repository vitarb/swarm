package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWeb(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	js := script()
	files, err := filepath.Glob("testdata/web_*.js")
	if err != nil || len(files) == 0 {
		t.Fatalf("web tests missing: %v", err)
	}
	for _, file := range files {
		t.Run(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(file), "web_"), ".js"), func(t *testing.T) {
			// Read here so the Go test cache also tracks changes to the JS tests.
			src, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(node, "-e", string(src))
			cmd.Dir = filepath.Dir(file)
			cmd.Stdin = strings.NewReader(js)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v\n%s", file, err, out)
			}
		})
	}
}
