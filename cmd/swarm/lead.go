package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/vitarb/swarm/internal/client"
)

// exitConflict: apply refused because the patch conflicts with the checkout.
const exitConflict = 3

// stdin is what `spawn -` reads; tests replace it.
var stdin io.Reader = os.Stdin

// leadFlags are the flags every Lead verb takes.
type leadFlags struct {
	dir     string
	session string
	json    bool
}

func (c *cli) leadFlags(name string) (*flag.FlagSet, *leadFlags) {
	fs := c.flags(name)
	lf := &leadFlags{}
	fs.StringVar(&lf.dir, "dir", "", "the checkout to work in (default: the current directory)")
	fs.StringVar(&lf.session, "session", "", "session id (default: detected)")
	fs.BoolVar(&lf.json, "json", false, "print JSON instead of text")
	return fs, lf
}

// parseMixed parses flags wherever they appear among the positional
// arguments, so `apply a1 1a2b3c4d --dry-run` works. Everything after "--"
// is positional. lo and hi bound the positional count (hi < 0: any).
func (c *cli) parseMixed(fs *flag.FlagSet, args []string, lo, hi int) ([]string, int, bool) {
	pos, _, code, ok := c.parseMixedSet(fs, args, lo, hi)
	return pos, code, ok
}

// parseMixedSet is parseMixed plus the exact set of flag names explicitly
// passed anywhere in args (across multiple FlagSet.Parse passes).
func (c *cli) parseMixedSet(fs *flag.FlagSet, args []string, lo, hi int) ([]string, map[string]bool, int, bool) {
	var rest []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, rest = args[:i], args[i+1:]
	}
	set := map[string]bool{}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, nil, exitOK, false
			}
			return nil, nil, exitUsage, false
		}
		fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos, args = append(pos, args[0]), args[1:]
	}
	pos = append(pos, rest...)
	switch {
	case len(pos) < lo:
		fmt.Fprintf(c.stderr, "%s: missing arguments; see %s -h\n", fs.Name(), fs.Name())
		return nil, nil, exitUsage, false
	case hi >= 0 && len(pos) > hi:
		fmt.Fprintf(c.stderr, "%s: unexpected argument %q\n", fs.Name(), pos[hi])
		return nil, nil, exitUsage, false
	}
	return pos, set, exitOK, true
}

// lead opens the session a verb acts in. The context ends on Ctrl-C.
func (c *cli) lead(lf *leadFlags) (context.Context, *client.Session, func(), error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	dir := lf.dir
	switch {
	case dir == "":
		dir = c.cwd
	case !filepath.IsAbs(dir):
		dir = filepath.Join(c.cwd, dir)
	}
	s, err := client.Open(ctx, client.Options{Dir: dir, Session: lf.session, Getenv: c.env, Version: version, Stderr: c.stderr})
	if err != nil {
		stop()
		return nil, nil, nil, err
	}
	return ctx, s, func() { s.Close(); stop() }, nil
}

// fail reports an error and returns its exit code.
func (c *cli) fail(err error) int {
	fmt.Fprintln(c.stderr, "swarm:", err)
	var ce *client.ConflictError
	if errors.As(err, &ce) {
		return exitConflict
	}
	return exitError
}

// emit prints v as indented JSON.
func (c *cli) emit(v any) int {
	enc := json.NewEncoder(c.stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return c.fail(err)
	}
	return exitOK
}

// idsFlag collects a repeatable list of ids; commas also separate them.
type idsFlag []string

func (l *idsFlag) String() string { return strings.Join(*l, ",") }

func (l *idsFlag) Set(v string) error {
	for p := range strings.SplitSeq(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*l = append(*l, p)
		}
	}
	return nil
}

// filesFlag collects a repeatable list of file specs without splitting on commas.
type filesFlag []string

func (l *filesFlag) String() string { return strings.Join(*l, ",") }

func (l *filesFlag) Set(v string) error {
	if v = strings.TrimSpace(v); v != "" {
		*l = append(*l, v)
	}
	return nil
}

// labelFlag collects key=value pairs.
type labelFlag map[string]string

func (l labelFlag) String() string { return "" }

func (l labelFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return fmt.Errorf("want key=value, got %q", v)
	}
	l[k] = val
	return nil
}
