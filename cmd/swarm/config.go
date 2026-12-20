package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/config"
)

// listFlag collects a repeatable string flag.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ", ") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// projectFlag registers --project and returns a function giving the project
// file it selects: DIR/swarm.toml, or the one found walking up from cwd.
func (c *cli) projectFlag(fs *flag.FlagSet) func() string {
	dir := fs.String("project", "", "project directory holding swarm.toml (default: found from the current directory)")
	return func() string {
		if *dir == "" {
			return config.FindProjectFile(c.cwd)
		}
		d := *dir
		if !filepath.IsAbs(d) {
			d = filepath.Join(c.cwd, d)
		}
		return filepath.Join(d, "swarm.toml")
	}
}

func runConfigShow(c *cli, args []string) int {
	fs := c.flags("config show")
	origin := fs.Bool("origin", false, "end each line with the layer that set it")
	project := c.projectFlag(fs)
	var sets listFlag
	fs.Var(&sets, "set", "call override `key=value` (repeatable)")
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	cfg, err := config.Load(config.Options{Env: c.env, ProjectFile: project(), Overrides: sets})
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	if err := cfg.Show(c.stdout, config.ShowOptions{Origin: *origin}); err != nil {
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	return exitOK
}

func runConfigCheck(c *cli, args []string) int {
	fs := c.flags("config check")
	project := c.projectFlag(fs)
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	if _, err := config.Load(config.Options{Env: c.env, ProjectFile: project()}); err != nil {
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	fmt.Fprintln(c.stdout, "ok")
	return exitOK
}

func runConfigReload(c *cli, args []string) int {
	fs := c.flags("config reload")
	asJSON := fs.Bool("json", false, "print the reload response as JSON")
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		return c.fail(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	resp, err := client.ReloadServerConfig(ctx, cfg, c.env)
	if err != nil {
		return c.fail(err)
	}
	if *asJSON {
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(resp)
		return exitOK
	}
	fmt.Fprintf(c.stdout, "reloaded policy rev %d (%d model profile(s), scheduler=%s)\n",
		resp.PolicyRev, resp.ModelsCount, resp.Scheduler.Mode)
	if resp.Note != "" {
		fmt.Fprintln(c.stdout, resp.Note)
	}
	return exitOK
}
