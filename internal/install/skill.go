package install

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vitarb/swarm/internal/config"
)

// SkillDrift describes a managed installed SKILL.md whose contents differ from
// the current binary's rendered skill text.
type SkillDrift struct {
	Harness      string `json:"harness"`
	Path         string `json:"path"`
	InstalledSHA string `json:"installed_sha"`
	ExpectedSHA  string `json:"expected_sha"`
}

// CheckSkillDrift inspects installed skill files read-only across present
// harnesses and returns every managed SKILL.md that differs from renderSkill().
func CheckSkillDrift(o Options) []SkillDrift {
	if o.Home == "" {
		return nil
	}
	if o.Getenv == nil {
		o.Getenv = func(string) string { return "" }
	}
	if o.LookPath == nil {
		o.LookPath = PathLookup(o.Getenv)
	}
	j := newJob(o, false)
	want := renderSkill()
	wantSum := sha256.Sum256([]byte(want))
	wantHex := hex.EncodeToString(wantSum[:])[:12]
	var out []SkillDrift
	for _, h := range Harnesses {
		if !j.present(h) {
			continue
		}
		p := filepath.Join(j.harnessDir(h), "skills", config.AppName, "SKILL.md")
		data, exists, err := readOptional(p)
		if err != nil || !exists || !isOurSkill(data) {
			continue
		}
		if string(data) == want {
			continue
		}
		gotSum := sha256.Sum256(data)
		out = append(out, SkillDrift{
			Harness:      h,
			Path:         j.short(p),
			InstalledSHA: hex.EncodeToString(gotSum[:])[:12],
			ExpectedSHA:  wantHex,
		})
	}
	return out
}

//go:embed assets/SKILL.md
var skillText string

// skillMarker is how we recognise a skill file as ours. It names the command
// that wrote it, so a user who finds it knows where it came from.
var skillMarker = fmt.Sprintf("<!-- written by `%s install`; `%s uninstall` removes it -->", config.AppName, config.AppName)

// renderSkill substitutes the application name for "swarm" where the text
// names the skill or the CLI, and puts our marker after the frontmatter.
func renderSkill() string {
	s := strings.Replace(skillText, "\nname: swarm\n", "\nname: "+config.AppName+"\n", 1)
	s = strings.ReplaceAll(s, "`swarm ", "`"+config.AppName+" ")
	// The frontmatter ends at the second "---" line.
	if i := strings.Index(s[3:], "\n---\n"); strings.HasPrefix(s, "---\n") && i >= 0 {
		end := 3 + i + len("\n---\n")
		return s[:end] + "\n" + skillMarker + "\n" + s[end:]
	}
	return skillMarker + "\n\n" + s
}

func isOurSkill(data []byte) bool {
	return strings.Contains(string(data), "<!-- written by `"+config.AppName+" install`")
}

func (j *job) skill(h, path string) {
	old, exists, err := readOptional(path)
	if err != nil {
		j.fail(h, "skill", err)
		return
	}
	ours := exists && isOurSkill(old)
	if j.remove {
		switch {
		case !exists:
			j.say(h, "skill", "absent "+j.short(path))
		case !ours:
			j.say(h, "skill", fmt.Sprintf("left alone %s: not written by %s install", j.short(path), config.AppName))
		default:
			if !j.DryRun {
				if err := os.Remove(path); err != nil {
					j.fail(h, "skill", err)
					return
				}
				os.Remove(filepath.Dir(path)) // only if empty: a user's extra files stay
			}
			j.did(h, "skill", "removed", j.short(path))
		}
		return
	}
	want := renderSkill()
	switch {
	case exists && !ours && !j.Force:
		j.say(h, "skill", fmt.Sprintf("left alone %s: not written by %s install (--force replaces it)", j.short(path), config.AppName))
	case exists && string(old) == want:
		j.say(h, "skill", "unchanged "+j.short(path))
	default:
		if !j.DryRun {
			if err := writeAtomic(path, []byte(want), 0o644); err != nil {
				j.fail(h, "skill", err)
				return
			}
		}
		j.did(h, "skill", "wrote", j.short(path))
	}
}
