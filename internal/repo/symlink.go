package repo

import (
	"fmt"
	"slices"
	"strings"
)

const maxSymlinkDepth = 40

// dropUnsafeLinks removes symlinks a snapshot must not carry and records a
// note for each in set.skipped. It resolves each target against the
// snapshot's own paths, never the filesystem. Absolute targets, escapes
// above the root and links through regular files are skipped; links
// that reach into .git, loop, chain through an unsafe link or walk ".." out
// of a directory that does not exist fail the whole snapshot.
func dropUnsafeLinks(set *fileset) error {
	var drop []string
	paths := make([]string, 0, len(set.links))
	for p := range set.links {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	// Judge every link against the full set first, then drop, so the verdict
	// on one link does not depend on which others were already dropped.
	for _, p := range paths {
		target := set.links[p]
		reason, hard := checkLink(p, target, set)
		if reason == "" {
			continue
		}
		if hard {
			return fmt.Errorf("repo: unsafe symlink %q -> %q: %s", p, target, reason)
		}
		drop = append(drop, p)
		set.skipped = append(set.skipped, fmt.Sprintf("skipped unsafe symlink %q -> %q (%s)", p, target, reason))
	}
	for _, p := range drop {
		delete(set.links, p)
	}
	return nil
}

// checkLink returns why the link is unsafe ("" when it is fine) and whether
// that fails the snapshot.
func checkLink(p, target string, set *fileset) (reason string, hard bool) {
	if target == "" || strings.ContainsRune(target, 0) {
		return "empty or NUL symlink target", false
	}
	if strings.HasPrefix(target, "/") {
		return "absolute symlink target", false
	}
	parts := strings.Split(p, "/")
	stack := parts[:len(parts)-1] // a fresh slice: Split allocated it
	queue := strings.Split(target, "/")
	expansions := 0
	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		switch comp {
		case "", ".":
			continue
		case ".git":
			return "symlink targets .git", true
		case "..":
			if len(stack) == 0 {
				return "symlink escapes workspace root", false
			}
			if prefix := strings.Join(stack, "/"); !set.dirs[prefix] {
				// "missing/.." could pass through an ignored directory or a
				// symlink that the snapshot does not contain.
				return fmt.Sprintf("dangling parent traversal via %q", prefix), true
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, comp)
		cur := strings.Join(stack, "/")
		if next, ok := set.links[cur]; ok {
			if expansions++; expansions > maxSymlinkDepth {
				return "symlink resolution loop", true
			}
			if next == "" || strings.ContainsRune(next, 0) || strings.HasPrefix(next, "/") {
				return fmt.Sprintf("chained unsafe symlink via %q", cur), true
			}
			stack = stack[:len(stack)-1]
			queue = append(strings.Split(next, "/"), queue...)
		} else if _, isFile := set.files[cur]; isFile && len(queue) > 0 {
			return fmt.Sprintf("symlink traverses regular file %q", cur), false
		}
	}
	if slices.Contains(stack, ".git") {
		return "symlink resolves inside .git", true
	}
	return "", false
}
