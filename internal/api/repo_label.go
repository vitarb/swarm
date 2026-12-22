package api

import (
	"slices"
	"strings"
)

// RepoIdentity uniquely identifies a repository bucket for stats, UI, and TUI
// grouping without conflating a canonical RepoKey with a legacy or scratch
// repository basename.
type RepoIdentity struct {
	HasKey bool
	Value  string // canonical RepoKey when HasKey is true; Repo or "scratch" otherwise
}

// RepoIdentityOf returns the tagged canonical repository identity for a run.
func RepoIdentityOf(repo, repoKey string, scratch bool) RepoIdentity {
	if rk := strings.TrimSpace(repoKey); rk != "" {
		return RepoIdentity{HasKey: true, Value: rk}
	}
	if scratch {
		return RepoIdentity{Value: "scratch"}
	}
	r := strings.TrimSpace(repo)
	if r == "" {
		r = "(unknown)"
	}
	return RepoIdentity{Value: r}
}

// RepoDisplayLabel returns a compact display label for one run's canonical
// repository identity (the leaf segment for remote keys, compact
// "local:<node>/<hash6>" for local-only keys, or repo when unkeyed).
func RepoDisplayLabel(repo, repoKey string) string {
	rk := strings.TrimSpace(repoKey)
	if rk == "" {
		return strings.TrimSpace(repo)
	}
	return repoKeyLabelAtDepth(rk, 1)
}

// DisambiguateRepoLabels assigns the shortest collision-free display label to
// each distinct RepoIdentity in ids. Remote keys expand one parent path
// segment at a time until unique; local keys extend their hash suffix as
// needed; unkeyed legacy names stay literal.
func DisambiguateRepoLabels(ids []RepoIdentity) map[RepoIdentity]string {
	unique := make([]RepoIdentity, 0, len(ids))
	seen := make(map[RepoIdentity]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	depth := make(map[RepoIdentity]int, len(unique))
	labels := make(map[RepoIdentity]string, len(unique))
	for _, id := range unique {
		depth[id] = 1
		labels[id] = identityLabel(id, 1)
	}
	for {
		byLabel := make(map[string][]RepoIdentity, len(unique))
		for _, id := range unique {
			byLabel[labels[id]] = append(byLabel[labels[id]], id)
		}
		progressed := false
		for _, group := range byLabel {
			if len(group) <= 1 {
				continue
			}
			for _, id := range group {
				if !id.HasKey {
					continue
				}
				nextDepth := depth[id] + 1
				nextLabel := identityLabel(id, nextDepth)
				if nextLabel != labels[id] {
					depth[id] = nextDepth
					labels[id] = nextLabel
					progressed = true
				}
			}
		}
		if !progressed {
			break
		}
	}
	return labels
}

func identityLabel(id RepoIdentity, depth int) string {
	if !id.HasKey {
		return id.Value
	}
	return repoKeyLabelAtDepth(id.Value, depth)
}

func repoKeyLabelAtDepth(rk string, depth int) string {
	rk = strings.TrimSpace(rk)
	if rest, ok := strings.CutPrefix(rk, "local:"); ok {
		node, hash, hasHash := strings.Cut(rest, ":")
		if hasHash {
			keep := min(len(hash), 6+(depth-1)*4)
			if keep < 1 {
				keep = len(hash)
			}
			return "local:" + node + "/" + hash[:keep]
		}
		return rk
	}
	parts := strings.Split(strings.Trim(rk, "/"), "/")
	parts = slices.DeleteFunc(parts, func(s string) bool { return s == "" })
	if len(parts) == 0 {
		return rk
	}
	if depth >= len(parts) {
		return strings.Join(parts, "/")
	}
	return strings.Join(parts[len(parts)-depth:], "/")
}
