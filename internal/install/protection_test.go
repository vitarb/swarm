package install

import (
	"os"
	"testing"
)

func TestForeignSymlinkUntouched(t *testing.T) {
	for _, target := range []string{"/different/swarm", testBinary} {
		t.Run(target, func(t *testing.T) {
			r := newRig(t)
			r.mkdir(".local/bin")
			r.vars["PATH"] = r.path(".local/bin")
			link := r.path(".local/bin/swarm")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			r.install()
			r.uninstall()
			if got, err := os.Readlink(link); err != nil || got != target {
				t.Errorf("foreign link changed: got %q %v", got, err)
			}
		})
	}
}

func TestConfigSymlinkUntouched(t *testing.T) {
	r := newRig(t)
	r.mkdir(".codex")
	r.write("external", "")
	path := r.path(codexFile)
	if err := os.Symlink(r.path("external"), path); err != nil {
		t.Fatal(err)
	}
	r.install(only("codex"))
	if _, err := os.Readlink(path); err != nil {
		t.Errorf("config symlink replaced: %v", err)
	}
}

func TestCustomAgyHookUntouched(t *testing.T) {
	r := newRig(t)
	path := ".gemini/config/hooks.json"
	custom := `{"swarm":{"PreInvocation":[{"type":"command","command":"echo mine"}]}}`
	r.write(path, custom)
	r.install(only("agy"))
	if got := r.read(path); got != custom {
		t.Errorf("overwrote custom hook: %s", got)
	}
	r.uninstall(only("agy"))
	if got := r.read(path); got != custom {
		t.Errorf("removed custom hook: %s", got)
	}
}

func TestCustomMCPFieldsUntouched(t *testing.T) {
	r := newRig(t)
	for path, original := range map[string]string{
		agyFile:      `{"mcpServers":{"swarm":{"command":"` + testBinary + `","args":["mcp"],"tools":{"custom":{}}}}}`,
		piFile:       `{"mcpServers":{"swarm":{"command":"` + testBinary + `","args":["mcp"],"exposure":"other"}}}`,
		opencodeFile: `{"mcp":{"servers":{"swarm":{"type":"local","command":["` + testBinary + `","mcp"],"timeout":{"custom":1}}}}}`,
	} {
		r.write(path, original)
		r.install()
		r.uninstall()
		if r.missing(path) || r.read(path) != original {
			t.Errorf("custom MCP configuration in %s was changed", path)
		}
	}
}

func TestSymlinkedParentBlocked(t *testing.T) {
	r := newRig(t)
	r.mkdir("external")
	if err := os.Symlink(r.path("external"), r.path(".codex")); err != nil {
		t.Fatal(err)
	}
	if out, ok := r.install(only("codex"), force); ok {
		t.Fatalf("accepted symlinked profile: %s", out)
	}
	if entries, err := os.ReadDir(r.path("external")); err != nil || len(entries) != 0 {
		t.Fatalf("redirected profile writes: %v %v", entries, err)
	}
}

func TestRequireAllPreservesInvalidCodexProfile(t *testing.T) {
	r := newRig(t)
	for _, config := range []string{
		"invalid = =",
		"[mcp_servers.swarm]\ncommand = 'custom'\n",
		codexBegin + "\ninvalid = =\n" + codexEnd + "\n",
	} {
		r.write(codexFile, config)
		strict := func(o *Options) { o.RequireAll = true }
		if out, ok := r.uninstall(only("codex"), strict); ok || r.read(codexFile) != config {
			t.Fatalf("accepted invalid or unmanaged profile: %s", out)
		}
	}
}
