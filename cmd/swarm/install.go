package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/install"
)

// The process-level pieces of install, which tests replace: where this
// binary is, and how a vendor CLI is run.
var (
	installBinary = func() (string, error) {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(exe)
	}
	installRun install.Runner = runCmd
)

func runInstall(c *cli, args []string) int   { return installCmd(c, "install", args) }
func runUninstall(c *cli, args []string) int { return installCmd(c, "uninstall", args) }

func assistantFlag(f *flag.FlagSet, selected *[]string) {
	f.Func("harness", "select "+strings.Join(install.Harnesses, ", ")+" (repeatable)", func(value string) error {
		return selectAssistants(selected, value)
	})
}

func selectAssistants(selected *[]string, value string) error {
	for item := range strings.SplitSeq(value, ",") {
		name := strings.TrimSpace(item)
		if !slices.Contains(install.Harnesses, name) {
			return fmt.Errorf("unknown harness %q (want %s)", name, strings.Join(install.Harnesses, ", "))
		}
		if !slices.Contains(*selected, name) {
			*selected = append(*selected, name)
		}
	}
	return nil
}

func installCmd(c *cli, name string, args []string) int {
	fs := c.flags(name)
	var only []string
	assistantFlag(fs, &only)
	dry := fs.Bool("dry-run", false, "print what would change; write and run nothing")
	service := fs.Bool("service", false, "also manage the systemd user service that keeps the server running")
	noHooks := fs.Bool("no-hooks", false, "skip installing or removing context hooks")
	force := false
	removeAll := false
	skillOnly := false
	if name == "install" {
		fs.BoolVar(&force, "force", false, "replace skill files or custom MCP entries that install did not write")
		fs.BoolVar(&skillOnly, "skill-only", false, "only sync managed SKILL.md files (leave MCP, hooks, link, and service untouched)")
	} else {
		fs.BoolVar(&removeAll, "all", false, "also remove the managed executable and shell PATH entry, preserving state")
		fs.BoolVar(&force, "force", false, "also remove custom MCP entries that install did not write")
	}
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	if removeAll {
		if force || *service || *noHooks || len(only) > 0 {
			fmt.Fprintln(c.stderr, "swarm uninstall: --all only supports --dry-run")
			return exitUsage
		}
		if err := uninstallAll(c, *dry); err != nil {
			return c.fail(err)
		}
		return exitOK
	}
	bin := ""
	if !skillOnly {
		var err error
		bin, err = installBinary()
		if err != nil {
			fmt.Fprintf(c.stderr, "swarm %s: cannot find this binary: %v\n", name, err)
			return exitError
		}
	}
	o := install.Options{
		Getenv: c.env, Home: c.env("HOME"), LookPath: install.PathLookup(c.env), Run: installRun,
		Binary: bin, Only: only, Force: force, DryRun: *dry, Service: *service, NoHooks: *noHooks, SkillOnly: skillOnly, Out: c.stdout,
	}
	do := install.Install
	if name == "uninstall" {
		do = install.Uninstall
		o.SkipLink = len(only) > 0
	}
	var receipt *installReceipt
	if !*dry && bin == userBinary(c) {
		unlock, err := lockInstallation(c)
		if err != nil {
			return c.fail(err)
		}
		defer unlock()
		receipt, err = readReceipt(c)
		if err != nil {
			return c.fail(err)
		}
		if receipt != nil {
			if err := receipt.verify(); err != nil {
				return c.fail(err)
			}
			if err := receipt.checkProfiles(o.Only, install.Inspect(o)); err != nil {
				return c.fail(err)
			}
		}
	}
	ok := do(context.Background(), o)
	if err := receipt.record(c, o, name == "uninstall"); err != nil {
		return c.fail(err)
	}
	if !ok {
		return exitError
	}
	return exitOK
}

// runCmd runs a vendor CLI with this process's environment plus cmd.Env,
// where an empty value unsets the variable.
func runCmd(ctx context.Context, cmd install.Cmd) ([]byte, error) {
	env := os.Environ()
	for _, kv := range cmd.Env {
		k, v, _ := strings.Cut(kv, "=")
		env = slices.DeleteFunc(env, func(e string) bool { return strings.HasPrefix(e, k+"=") })
		if v != "" {
			env = append(env, kv)
		}
	}
	x := exec.CommandContext(ctx, cmd.Path, cmd.Args...)
	x.Env = env
	return x.CombinedOutput()
}
