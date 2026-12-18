package model

import (
	"path"
	"slices"
	"strings"
)

// MaxPatchPaths matches the server/repo cap on Patch.Paths so overlap checks
// can honestly flag truncated patch coverage.
const MaxPatchPaths = 64

// NormalizeScopePath validates and normalizes a repo-relative file or directory
// prefix used for advisory member scopes. Leading "./" and trailing "/" are
// stripped; absolute paths, backslashes, NUL bytes, "." and ".." are rejected.
func NormalizeScopePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", invalid("scope path must not be empty")
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return "", invalid("scope path %q must be a repo-relative slash path", raw)
	}
	if strings.ContainsAny(p, "*?[") {
		return "", invalid("scope path %q must be a file or directory prefix, not a glob", raw)
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", invalid("scope path %q escapes repository root", raw)
	}
	return clean, nil
}

// ValidateScope validates every entry in paths.
func ValidateScope(paths []string) error {
	for _, p := range paths {
		if _, err := NormalizeScopePath(p); err != nil {
			return err
		}
	}
	return nil
}

// NormalizeScope returns deduplicated, sorted normalized scope paths.
func NormalizeScope(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if n, err := NormalizeScopePath(p); err == nil {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// PathsOverlap reports whether two normalized repo-relative file/directory
// prefixes overlap (equal, or one is a directory ancestor of the other).
func PathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// ScopeOverlap describes an advisory path overlap with another member's claimed
// scope or an unapplied task's touched patch paths.
type ScopeOverlap struct {
	With  string   `json:"with"`            // "lead:<id>" or task id
	Kind  string   `json:"kind"`            // "scope" or "patch"
	Focus string   `json:"focus,omitempty"` // peer focus or task title
	Paths []string `json:"paths"`           // overlapping paths (sorted, capped)
}

// ScopeOverlaps checks candidateScope (normalized prefixes) against all other
// active members' claimed scopes and all unapplied done/accepted patches from
// other actors. truncated is true when any inspected patch hit MaxPatchPaths.
func (r *Run) ScopeOverlaps(selfMemberID string, candidateScope []string) (overlaps []ScopeOverlap, truncated bool) {
	scope := NormalizeScope(candidateScope)
	if len(scope) == 0 {
		return nil, false
	}
	selfActor := ""
	if selfMemberID != "" {
		selfActor = ActorMember(selfMemberID)
	}
	// 1. Compare against other active members' claimed scopes.
	for _, m := range r.ActiveMembers() {
		if m.ID == selfMemberID || len(m.Scope) == 0 {
			continue
		}
		var hits []string
		for _, ours := range scope {
			for _, theirs := range m.Scope {
				if PathsOverlap(ours, theirs) {
					hits = append(hits, overlapPath(ours, theirs))
				}
			}
		}
		if len(hits) > 0 {
			slices.Sort(hits)
			hits = slices.Compact(hits)
			overlaps = append(overlaps, ScopeOverlap{
				With:  ActorMember(m.ID),
				Kind:  "scope",
				Focus: m.Focus,
				Paths: hits,
			})
		}
	}
	// 2. Compare against unapplied patches produced by other actors.
	for _, id := range r.Order {
		t := r.Tasks[id]
		if t.Spec.Kind != KindAgent || t.Spec.ReadOnly || t.Applied {
			continue
		}
		if selfActor != "" && t.By == selfActor {
			continue
		}
		a := r.Deciding(t)
		if a == nil || a.Result == nil || a.Result.Patch == nil || len(a.Result.Patch.Paths) == 0 {
			continue
		}
		if len(a.Result.Patch.Paths) >= MaxPatchPaths {
			truncated = true
		}
		var hits []string
		for _, ours := range scope {
			for _, p := range a.Result.Patch.Paths {
				if PathsOverlap(ours, p) {
					hits = append(hits, p)
				}
			}
		}
		if len(hits) > 0 {
			slices.Sort(hits)
			hits = slices.Compact(hits)
			if len(hits) > 16 {
				hits = hits[:16]
			}
			overlaps = append(overlaps, ScopeOverlap{
				With:  string(id),
				Kind:  "patch",
				Focus: t.Spec.Title,
				Paths: hits,
			})
		}
	}
	return overlaps, truncated
}

func overlapPath(a, b string) string {
	if len(a) >= len(b) {
		return a
	}
	return b
}
