package repo

import (
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// fileset is the content of a directory as a snapshot sees it: regular files
// with their git mode, symlinks with their raw target, the directories that
// exist (needed to judge symlinks that use "..") and a note for every entry
// left out on purpose.
type fileset struct {
	files   map[string]uint32 // path -> 0100644 or 0100755
	links   map[string]string // path -> target
	dirs    map[string]bool
	skipped []string
}

func newFileset() *fileset {
	return &fileset{files: map[string]uint32{}, links: map[string]string{}, dirs: map[string]bool{}}
}

func (f *fileset) remove(p string) {
	delete(f.files, p)
	delete(f.links, p)
}

// skipSpecial records a socket, FIFO or device that the snapshot leaves out:
// workers leave sockets behind, and losing a result over one is worse than
// omitting it.
func (f *fileset) skipSpecial(p string, m fs.FileMode) {
	f.skipped = append(f.skipped, fmt.Sprintf("skipped special file %q (%v)", p, m.Type()))
}

// paths returns every file and symlink path.
func (f *fileset) paths() []string {
	out := make([]string, 0, len(f.files)+len(f.links))
	for p := range f.files {
		out = append(out, p)
	}
	for p := range f.links {
		out = append(out, p)
	}
	return out
}

// gitMode maps a file's permission bits to a git blob mode: any execute bit
// makes it executable, as git itself does.
func gitMode(m fs.FileMode) uint32 {
	if m.Perm()&0o111 != 0 {
		return 0o100755
	}
	return 0o100644
}

// parentDirs returns every proper ancestor directory of the given paths.
func parentDirs(paths []string) map[string]bool {
	dirs := map[string]bool{}
	for _, p := range paths {
		for d := path.Dir(p); d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	return dirs
}

// hasGitPart reports whether a slash path has a ".git" component. Such paths
// never enter a snapshot.
func hasGitPart(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if part == ".git" {
			return true
		}
	}
	return false
}

// excludeSet normalizes top-level directory names to leave out.
func excludeSet(names []string) map[string]bool {
	set := map[string]bool{}
	for _, n := range names {
		if n = strings.Trim(n, "/"); n != "" {
			set[n] = true
		}
	}
	return set
}

// topExcluded reports whether a path lies under (or is) an excluded top-level name.
func topExcluded(p string, excl map[string]bool) bool {
	top, _, _ := strings.Cut(p, "/")
	return excl[top]
}
