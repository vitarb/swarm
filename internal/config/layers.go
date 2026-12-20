package config

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

//go:embed swarm.default.toml
var defaultTOML []byte

// leaf is one effective key: its value (normalized by kind) and who set it.
type leaf struct {
	key    string   // dotted form, the map key in Config.leaves
	path   []string // unquoted parts
	value  any
	origin Origin
}

// MachineFile is the machine configuration path: $SWARM_CONFIG, else
// $XDG_CONFIG_HOME/<AppName>/swarm.toml, else ~/.config/<AppName>/swarm.toml.
// It is empty when none of those variables is set.
func MachineFile(env func(string) string) string {
	if p := env("SWARM_CONFIG"); p != "" {
		return p
	}
	return xdgPath(env, "XDG_CONFIG_HOME", ".config", "swarm.toml")
}

// StateDir is swarm's state directory: $SWARM_STATE_DIR, else
// $XDG_STATE_HOME/<AppName>, else ~/.local/state/<AppName>.
func StateDir(env func(string) string) string {
	if p := env("SWARM_STATE_DIR"); p != "" {
		return p
	}
	return xdgPath(env, "XDG_STATE_HOME", filepath.Join(".local", "state"), "")
}

func xdgPath(env func(string) string, xdgVar, homeRel, file string) string {
	base := env(xdgVar)
	if base == "" {
		home := env("HOME")
		if home == "" {
			return ""
		}
		base = filepath.Join(home, homeRel)
	}
	return filepath.Join(base, AppName, file)
}

// FindProjectFile walks up from start to the repository root (the first
// directory holding .git) and returns the first swarm.toml on the way, or ""
// if there is none.
func FindProjectFile(start string) string {
	dir := filepath.Clean(start)
	for {
		p := filepath.Join(dir, "swarm.toml")
		if _, err := os.Stat(p); err == nil {
			return p
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// merge decodes one layer's TOML, checks it against the schema and lets each
// key it sets win over lower layers.
func (c *Config) merge(o Origin, data []byte) error {
	var m map[string]any
	if _, err := toml.Decode(string(data), &m); err != nil {
		return fmt.Errorf("%s: %w", o.where(), err)
	}
	return c.walkAll(o, m)
}

// mergeOverride applies one "dotted.key=value" call override. The value is
// TOML; anything that does not parse as TOML is taken as a plain string, so
// `defaults.harness=codex` works unquoted.
func (c *Config) mergeOverride(kv string) error {
	key, value, ok := strings.Cut(kv, "=")
	key = strings.TrimSpace(key)
	if !ok || key == "" {
		return fmt.Errorf("call override %q: expected key=value", kv)
	}
	if strings.ContainsAny(kv, "\r\n") {
		return fmt.Errorf("call override %q: must be one line", kv)
	}
	var m map[string]any
	if _, err := toml.Decode(key+" = "+value, &m); err != nil {
		if _, err := toml.Decode(key+" = "+tomlString(strings.TrimSpace(value)), &m); err != nil {
			return fmt.Errorf("call override %q: invalid key: %w", kv, err)
		}
	}
	return c.walkAll(Origin{Layer: LayerCall}, m)
}

// walkAll checks a whole layer and reports every problem in it at once, so
// that a file with several mistakes is fixed in one pass.
func (c *Config) walkAll(o Origin, m map[string]any) error {
	var bad []string
	c.walk(o, schema, m, nil, &bad)
	switch len(bad) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("%s: %s", o.where(), bad[0])
	}
	return fmt.Errorf("%s:\n  %s", o.where(), strings.Join(bad, "\n  "))
}

// walk checks the decoded table m, found at path, against the schema table t,
// records every leaf it sets and adds what is wrong to bad.
func (c *Config) walk(o Origin, t *entry, m map[string]any, path []string, bad *[]string) {
	for _, name := range slices.Sorted(maps.Keys(m)) {
		p := append(slices.Clip(path), name)
		key := joinKey(p)
		v := m[name]
		_, isTable := v.(map[string]any)
		e := t.child(name)
		switch {
		case e == nil && isTable:
			*bad = append(*bad, "unknown table ["+key+"]"+didYouMean(t, path, name, true))
			continue
		case e == nil:
			*bad = append(*bad, "unknown key "+key+didYouMean(t, path, name, false))
			continue
		case e.kind == kTable && !isTable:
			*bad = append(*bad, fmt.Sprintf("%s: expected a table, got %s", key, typeName(v)))
			continue
		case e.kind == kTable:
			if slices.Contains(machineSections, p[0]) && (o.Layer == LayerProject || o.Layer == LayerCall) && len(v.(map[string]any)) == 0 {
				*bad = append(*bad, fmt.Sprintf("%s: [%s] is machine configuration; set it in the machine file", key, p[0]))
				continue
			}
			if t.named {
				if len(p) == 2 && p[0] == "checks" {
					if _, seen := c.checks[name]; !seen {
						c.checks[name] = o // even an empty table declares a check
					}
				} else if len(p) == 2 && p[0] == "roles" {
					if _, seen := c.roles[name]; !seen {
						c.roles[name] = o // even an empty table declares a role
					}
				} else if len(p) == 2 && p[0] == "flows" {
					if _, seen := c.flows[name]; !seen {
						c.flows[name] = o // even an empty table declares a flow preset
					}
				} else if len(p) == 3 && p[0] == "server" && p[1] == "models" {
					if _, seen := c.serverModels[name]; !seen {
						c.serverModels[name] = o // track even empty [server.models."..."] tables so validation rejects them
					}
				}
			}
			c.walk(o, e, v.(map[string]any), p, bad)
			continue
		}
		if slices.Contains(machineSections, p[0]) && (o.Layer == LayerProject || o.Layer == LayerCall) {
			*bad = append(*bad, fmt.Sprintf("%s: [%s] is machine configuration; set it in the machine file", key, p[0]))
			continue
		}
		val, err := normalize(e.kind, v)
		if err != nil {
			*bad = append(*bad, fmt.Sprintf("%s: %v", key, err))
			continue
		}
		c.leaves[key] = leaf{key: key, path: p, value: val, origin: o}
	}
}

// didYouMean names the member of t closest to an unknown name, when one is
// close: a typo or two away, or the name is an abbreviation of it (cmd for
// command, timeout for timeout_seconds).
func didYouMean(t *entry, path []string, name string, table bool) string {
	limit := 2
	if len(name) <= 4 {
		limit = 1 // gpt is not a typo of pi
	}
	best, bestD := "", limit+1
	for _, f := range t.fields {
		if (f.kind == kTable) != table {
			continue
		}
		d := distance(name, f.name)
		if d > limit && abbreviates(name, f.name) {
			d = limit
		}
		if d < bestD {
			best, bestD = f.name, d
		}
	}
	if best == "" {
		return ""
	}
	k := joinKey(append(slices.Clip(path), best))
	if table {
		k = "[" + k + "]"
	}
	return " (did you mean " + k + "?)"
}

// abbreviates reports whether short is long with letters left out, starting
// with the same letter.
func abbreviates(short, long string) bool {
	if len(short) < 3 || short[0] != long[0] {
		return false
	}
	i := 0
	for j := 0; i < len(short) && j < len(long); j++ {
		if short[i] == long[j] {
			i++
		}
	}
	return i == len(short)
}

// distance is the Levenshtein edit distance between a and b.
func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
