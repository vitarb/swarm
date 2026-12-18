package install

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/vitarb/swarm/internal/config"
)

// link makes the CLI fallback in the skill work when the binary's directory
// is not on PATH, by linking it from ~/.local/bin when that is on PATH.
func (j *job) link() {
	binDir := filepath.Dir(j.Binary)
	localBin := filepath.Join(j.Home, ".local", "bin")
	path := filepath.Join(localBin, config.AppName)
	onPath := func(dir string) bool {
		return slices.ContainsFunc(filepath.SplitList(j.Getenv("PATH")), func(d string) bool {
			return d != "" && filepath.Clean(j.expand(d)) == dir
		})
	}
	target, err := os.Readlink(path)
	isLink := err == nil
	ours := isLink && (target == j.Binary || filepath.Base(target) == config.AppName || filepath.Base(target) == filepath.Base(j.Binary))

	if j.remove {
		if ours {
			j.apply("link", "removed", j.short(path), func() error { return os.Remove(path) })
		}
		return
	}
	switch {
	case target == j.Binary:
		j.say("bin", "link", fmt.Sprintf("unchanged %s -> %s", j.short(path), j.Binary))
		return
	case ours:
		// The binary moved: follow it rather than leave a stale link that
		// may come first on PATH.
	case onPath(binDir):
		return
	case !onPath(localBin):
		j.say("bin", "path", fmt.Sprintf("%s is not on PATH; add it so the skill's `%s` commands work", binDir, config.AppName))
		return
	case exists(path):
		j.say("bin", "link", fmt.Sprintf("left alone %s: not a link we made; put %s on PATH instead", j.short(path), binDir))
		return
	}
	j.apply("link", "linked", fmt.Sprintf("%s -> %s", j.short(path), j.Binary), func() error {
		if err := os.MkdirAll(localBin, 0o755); err != nil {
			return err
		}
		// Make the new link beside the old one and rename it over, so the
		// name never points nowhere.
		tmp := path + ".new"
		os.Remove(tmp)
		if err := os.Symlink(j.Binary, tmp); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	})
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// apply runs change unless this is a dry run, and reports it.
func (j *job) apply(what, verb, rest string, change func() error) bool {
	if !j.DryRun {
		if err := change(); err != nil {
			j.fail("bin", what, err)
			return false
		}
	}
	j.did("bin", what, verb, rest)
	return true
}
