package repo

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/vitarb/swarm/internal/model"
)

// maxImportBytes caps the bytes one snapshot reads, so a runaway workspace
// (or a huge sparse file) cannot fill the node's disk through the store.
const maxImportBytes = 512 << 20

// Snapshot is a commit made from a directory.
type Snapshot struct {
	Commit  model.GitHash
	Tree    model.GitHash
	Skipped []string // unsafe symlinks and special files left out, one note each

	hold string // for a scratch snapshot: the temporary ref that protects it
}

// importFiles drops unsafe symlinks from set, then streams it (rooted at
// root) into the store with git fast-import as one commit with the given
// parents. File bytes go in raw: no filters, no line-ending conversion.
//
// A kept commit gets its keep ref. A scratch commit (keep false) stays held
// by a private temporary ref until dropHold: commits are deterministic, so a
// scratch snapshot can be the very commit another caller keeps, and
// releasing its keep ref would unprotect that one.
func (s *Store) importFiles(ctx context.Context, root string, set *fileset, msg string, parents []model.GitHash, keep bool) (Snapshot, error) {
	if err := validHashes(parents...); err != nil {
		return Snapshot{}, err
	}
	if err := dropUnsafeLinks(set); err != nil {
		return Snapshot{}, err
	}
	// A private ref per import, so concurrent imports never collide.
	tmp := tmpPrefix + randomHex()

	pr, pw := io.Pipe()
	g := s.git("fast-import", "--quiet", "--done", "--date-format=raw")
	g.stdin = pr
	errc := make(chan error, 1)
	go func() {
		err := writeStream(pw, root, set, tmp, msg, parents)
		pw.CloseWithError(err)
		errc <- err
	}()
	runErr := g.run(ctx)
	pr.CloseWithError(io.ErrClosedPipe) // unblock the writer if git died early
	writeErr := <-errc
	if runErr != nil || writeErr != nil {
		s.dropCrashReports()
		// A write to a dead fast-import fails with a pipe error; git's
		// own error says why it died.
		if runErr != nil && (writeErr == nil || errors.Is(writeErr, io.ErrClosedPipe)) {
			return Snapshot{}, runErr
		}
		return Snapshot{}, writeErr
	}

	out, err := s.git("rev-parse", tmp, tmp+"^{tree}").output(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	f := strings.Fields(string(out))
	snap := Snapshot{Commit: model.GitHash(f[0]), Tree: model.GitHash(f[1]), Skipped: set.skipped}
	if !keep {
		snap.hold = tmp
		return snap, nil
	}
	in := bytes.NewBufferString(fmt.Sprintf("update %s%s %s\ndelete %s\n", keepPrefix, snap.Commit, snap.Commit, tmp))
	return snap, s.updateRefs(ctx, in)
}

// writeStream writes the fast-import command stream for one commit.
func writeStream(w io.Writer, root string, set *fileset, ref, msg string, parents []model.GitHash) error {
	bw := bufio.NewWriterSize(w, 256<<10)
	fmt.Fprintf(bw, "commit %s\ncommitter %s <%s> %s\ndata %d\n%s\n", ref, identName, identEmail, identDate, len(msg), msg)
	for i, p := range parents {
		if i == 0 {
			fmt.Fprintf(bw, "from %s\n", p)
		} else {
			fmt.Fprintf(bw, "merge %s\n", p)
		}
	}
	bw.WriteString("deleteall\n")

	osRoot, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("repo: opening snapshot root: %w", err)
	}
	defer osRoot.Close()
	files := make([]string, 0, len(set.files))
	for p := range set.files {
		files = append(files, p)
	}
	slices.Sort(files)
	var total int64
	for _, p := range files {
		n, err := writeFile(bw, osRoot, p, set.files[p], maxImportBytes-total)
		if err != nil {
			return err
		}
		total += n
	}
	links := make([]string, 0, len(set.links))
	for p := range set.links {
		links = append(links, p)
	}
	slices.Sort(links)
	for _, p := range links {
		t := set.links[p]
		fmt.Fprintf(bw, "M 120000 inline %s\ndata %d\n%s\n", quotePath(p), len(t), t)
	}
	bw.WriteString("done\n")
	return bw.Flush()
}

// writeFile streams one regular file as an inline blob and returns its size,
// anchored at osRoot so concurrent intermediate symlink swaps cannot escape.
func writeFile(bw *bufio.Writer, osRoot *os.Root, p string, mode uint32, budget int64) (int64, error) {
	// O_NOFOLLOW: the entry was a regular file when listed; refuse a symlink
	// swapped in since. O_NONBLOCK: never hang on a FIFO swapped in.
	f, err := osRoot.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, fmt.Errorf("repo: unreadable file %q: %w", p, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !st.Mode().IsRegular() {
		return 0, fmt.Errorf("repo: %q changed type while reading", p)
	}
	size := st.Size()
	if size > budget {
		return 0, fmt.Errorf("repo: snapshot exceeds %d MiB (at %q)", maxImportBytes>>20, p)
	}
	fmt.Fprintf(bw, "M %o inline %s\ndata %d\n", mode, quotePath(p), size)
	// Exactly size bytes: a file that grows while read is cut, one that
	// shrinks is an error, so the stream stays well-formed.
	if _, err := io.CopyN(bw, f, size); err != nil {
		return 0, fmt.Errorf("repo: reading %q: %w", p, err)
	}
	return size, bw.WriteByte('\n')
}

// quotePath quotes a path in fast-import's C style: `"`, `\` and the
// common control characters get backslash escapes, every other byte outside
// printable ASCII becomes a three-digit octal escape, so any path survives
// the line-based stream unchanged.
func quotePath(p string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '"':
			b.WriteString(`\"`)
		case c == '\\':
			b.WriteString(`\\`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, `\%03o`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// randomHex is a short random name for temporary refs and files.
func randomHex() string {
	var id [8]byte
	rand.Read(id[:]) // never fails (crypto/rand)
	return hex.EncodeToString(id[:])
}

// dropHold deletes a scratch snapshot's temporary ref; its objects go at
// the next gc unless something else keeps them.
func (s *Store) dropHold(snap Snapshot) {
	if snap.hold != "" {
		s.git("update-ref", "-d", snap.hold).run(context.Background())
	}
}

// dropCrashReports removes the report fast-import leaves when its stream is
// cut short; the error already carries what matters. Objects it wrote are
// unreferenced and go at the next gc.
func (s *Store) dropCrashReports() {
	reports, _ := filepath.Glob(filepath.Join(s.dir, "fast_import_crash_*"))
	for _, r := range reports {
		os.Remove(r)
	}
}
