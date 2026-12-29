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
	// A link may be user-managed even when its target points at this binary.
	// Only follow a moved binary or uninstall the link we previously created.
	receipt := filepath.Join(localBin, "."+config.AppName+"-link")
	previous, recorded, err := ReadProfile(receipt)
	if err != nil {
		j.fail("bin", "link", err)
		return
	}
	target, err := os.Readlink(path)
	ours := err == nil && recorded && string(previous) == target

	if j.remove {
		if ours {
			j.apply("link", "removed", j.short(path), func() error {
				if err := os.Remove(path); err != nil {
					return err
				}
				return os.Remove(receipt)
			})
		}
		return
	}
	switch {
	case target == j.Binary:
		j.say("bin", "link", fmt.Sprintf("unchanged %s -> %s", j.short(path), j.Binary))
		return
	case ours:
		// Follow a moved binary, even if its new directory is on PATH.
	case onPath(binDir):
		return
	case !onPath(localBin):
		j.say("bin", "path", fmt.Sprintf("%s is not on PATH; add it so the skill's `%s` commands work", binDir, config.AppName))
		return
	case recorded || !os.IsNotExist(err):
		j.say("bin", "link", fmt.Sprintf("left alone %s: not a link we made; put %s on PATH instead", j.short(path), binDir))
		return
	}
	j.apply("link", "linked", fmt.Sprintf("%s -> %s", j.short(path), j.Binary), func() error {
		if err := os.MkdirAll(localBin, 0o755); err != nil {
			return err
		}
		if !ours {
			if err := os.Symlink(j.Binary, path); err != nil {
				return err
			}
			if err := WriteProfile(receipt, []byte(j.Binary), 0600); err != nil {
				os.Remove(path)
				return err
			}
			return nil
		}
		tmp, err := os.MkdirTemp(localBin, "."+config.AppName+"-link-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		staged := filepath.Join(tmp, config.AppName)
		if err := os.Symlink(j.Binary, staged); err != nil {
			return err
		}
		if err := os.Rename(staged, path); err != nil {
			return err
		}
		return WriteProfile(receipt, []byte(j.Binary), 0600)
	})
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
