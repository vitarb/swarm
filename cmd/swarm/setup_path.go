package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vitarb/swarm/internal/install"
)

type pathPlan struct {
	File    string `json:"file,omitempty"`
	Fix     string `json:"fix,omitempty"`
	Problem string `json:"problem,omitempty"`
}

// Check the PATH the user will have once the staged binary exists. An
// executable in an earlier directory still wins, even after installation.
func planPath(c *cli, binary string) pathPlan {
	dir := filepath.Dir(binary)
	home := c.env("HOME")
	local := filepath.Join(home, ".local", "bin")
	shell := filepath.Base(c.env("SHELL"))
	var p pathPlan
	if shell == "fish" {
		quoted := shellQuote(dir)
		if dir == local {
			quoted = `"$HOME/.local/bin"`
		}
		p.Fix = "fish_add_path --path --move " + quoted
	} else if dir == local {
		p.Fix = `export PATH="$HOME/.local/bin:$PATH"`
	} else {
		p.Fix = "export PATH=" + shellQuote(dir) + `:"$PATH"`
	}
	found, _ := install.PathLookup(c.env)("swarm")
	if found != "" {
		want, a := os.Stat(binary)
		have, b := os.Stat(found)
		if a == nil && b == nil && os.SameFile(want, have) {
			return pathPlan{}
		}
	}
	for _, entry := range filepath.SplitList(c.env("PATH")) {
		if filepath.Clean(entry) == dir {
			return pathPlan{}
		}
		if found != "" && filepath.Join(entry, "swarm") == found {
			p.Problem = fmt.Sprintf("PATH selects %s instead of %s", found, binary)
			return p
		}
	}

	// Only the standard user installation gets an automatic profile edit.
	if dir != local || !filepath.IsAbs(home) {
		return p
	}
	var file string
	switch shell {
	case "bash":
		file = filepath.Join(home, ".bashrc")
	case "zsh":
		base := c.env("ZDOTDIR")
		if base == "" {
			base = home
		}
		file = filepath.Join(base, ".zshrc")
	case "fish":
		base := c.env("XDG_CONFIG_HOME")
		if base == "" {
			base = filepath.Join(home, ".config")
		}
		file = filepath.Join(base, "fish", "config.fish")
	default:
		return p
	}
	if text, _, err := install.ReadProfile(file); err == nil && !strings.Contains(string(text), pathMarker) {
		p.File = file
	}
	return p
}

const pathMarker = "# >>> swarm PATH >>>"

func pathBlock(path string) string {
	cmd := `case ":${PATH:-}:" in
  *":$HOME/.local/bin:"*) ;;
  *) export PATH="$HOME/.local/bin${PATH:+:$PATH}" ;;
esac`
	if filepath.Base(path) == "config.fish" {
		cmd = `fish_add_path --path --move "$HOME/.local/bin"`
	}
	return pathMarker + "\n" + cmd + "\n# <<< swarm PATH <<<\n"
}

func addPath(path string) error {
	data, exists, err := install.ReadProfile(path)
	if err != nil {
		return err
	}
	block := pathBlock(path)
	if strings.Contains(string(data), block) {
		return nil
	}
	if strings.Contains(string(data), pathMarker) {
		return fmt.Errorf("edited Swarm PATH block in %s, leaving it unchanged", path)
	}
	// A separator belongs to the block in every pre-existing file, even
	// an empty one. A block alone means the installer created the file.
	if exists {
		data = append(data, '\n')
	}
	return install.WriteProfile(path, append(data, block...), 0600)
}

func removePath(path string) error {
	data, _, err := install.ReadProfile(path)
	if err != nil || !strings.Contains(string(data), pathMarker) {
		return err
	}
	block := pathBlock(path)
	if string(data) == block {
		return os.Remove(path)
	}
	text := string(data)
	if !strings.HasPrefix(text, block) {
		block = "\n" + block
	}
	before, after, ok := strings.Cut(text, block)
	if !ok {
		return fmt.Errorf("edited Swarm PATH block in %s, leaving it unchanged", path)
	}
	return install.WriteProfile(path, []byte(before+after), 0600)
}
