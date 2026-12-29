package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
)

// Exit codes.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

// cli is what a subcommand may touch; tests supply their own.
type cli struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	env            func(string) string
	cwd            string
}

func (c *cli) in() io.Reader {
	if c.stdin != nil {
		return c.stdin
	}
	return os.Stdin
}

type command struct {
	name    string // one or more words, e.g. "config show"
	summary string
	run     func(c *cli, args []string) int
}

// commands is the whole subcommand surface: adding one is an entry here and
// a function.
var commands = []command{
	{"version", "print the version", runVersion},
	{"channel", "route sealed JSONL message batches in a private scratch run --members ID,ID,...", runChannel},
	{"turns", "serve isolated single-response requests over JSONL --harness pi|agy --model MODEL --id ID [--effort VALUE]", runTurns},
	{"config show", "print the effective configuration [--origin] [--project DIR] [--set key=value]...", runConfigShow},
	{"config check", "check the configuration [--project DIR]", runConfigCheck},
	{"config reload", "reload server [server.models] and [server.scheduler] without restarting [--json]", runConfigReload},
	{"server", "run the server [--listen ADDR] [--no-node]", runServer},
	{"server stop", "stop this machine's server; agents keep running", runServerStop},
	{"node", "run this machine's node agent against [client] server", runNode},
	{"node join", "join another server: node join URL [--ticket T|--ticket-stdin|TOKEN] [--name ID] [--max-tasks N] [--no-service]", runNodeJoin},
	{"node leave", "undo node join when idle [--force]", runNodeLeave},
	{"doctor", "check worker readiness [--strict] [--json]", runDoctor},
	{"login", "sign a harness in for sandboxed use: login agy [--force]", runLogin},
	{"upgrade", "upgrade a managed installation [--check] [--version vX.Y.Z]", runUpgrade},
	{"setup", "connect and verify your coding assistants [--yes] [--harness H]... [--dry-run] [--json]", runSetup},
	{"install", "register with the harnesses here [--harness H]... [--skill-only] [--no-hooks] [--service] [--force] [--dry-run]", runInstall},
	{"uninstall", "undo install [--all] [--harness H]... [--no-hooks] [--service] [--force] [--dry-run]", runUninstall},
	{"mcp", "serve MCP tools on stdio [--dir DIR] [--session NAME] [--lead-harness NAME]", runMCP},
	{"context", "show active Swarm runs and busy models for this repo without starting a daemon [--dir DIR] [--quiet-if-idle]", runContext},
	{"hook", "emit context updates for agy, claude or codex", runHook},
	{"join", "join an active run: join [RUN] [--name N] [--status active|planning] [--focus ...] [--scope ...]", runJoin},
	{"leave", "leave the joined run (or remove a stale member with --member ID [--expected-rev N]) [RUN]", runLeave},
	{"spawn", "start an agent: spawn \"task...\" | --file F | - [--role R] [--stage S] [--hold] [--from ID] ...", runSpawn},
	{"plan", "declare a multi-agent DAG atomically from JSON: plan --file F | -", runPlan},
	{"flow", "run or preview a built-in DAG recipe: flow implement-accept|implement-concurrent \"task...\" [--dry-run]", runFlow},
	{"wait", "wait until agents settle, a gate is ready, a peer updates, or a message arrives [ID...] [--all] [--run ID] [--wait-messages] [--timeout S]", runWait},
	{"status", "show active run, repo runs, members, agents, roles, flows and fleet; status ID shows one [--run ID]", runStatus},
	{"inspect", "inspect ID [" + strings.Join(client.Views, "|") + "] [PATH] [--attempt N] [--live] [--stat]", runInspect},
	{"message", "message ID|board|leads|lead|lead:NAME|peers TEXT [--reply-to MSG]: send a note or answer a question", runMessage},
	{"note", "note TEXT [--warning|--decision] [--supersedes ID|--retract ID] [--notify]: post to the run board", runNote},
	{"messages", "list messages recorded on a run [--run ID] [--task ID] [--board] [--limit N]", runMessages},
	{"ask", "ask a question and wait for the answer (inside an agent) [--to parent|lead|ID]", runAsk},
	{"update", "update ID [--run ID]: edit or release an unstarted (blocked/held/unplaced) agent [--release|--hold] ...", runUpdate},
	{"retry", "retry ID [--run ID]: run a failed agent again [--role R] [--model M] [--memory MiB] ...", runRetry},
	{"accept", "accept ID [--run ID] [--attempt AID] [--reason ...]: promote a terminal non-done agent's partial output", runAccept},
	{"interrupt", "interrupt ID [--run ID]: send SIGINT to an agent's active child tool subprocess without killing the worker", runInterrupt},
	{"cancel", "cancel ID [--run ID]: stop an agent and everything it started", runCancel},
	{"apply", "apply ID SHA | ID:SHA... | --all-settled [--run ID] [--dry-run] [--force] [--skip-conflicts]: merge patch(es) into the checkout", runApply},
	{"pull", "pull ID: merge a finished child's changes into your workspace (inside an agent)", runPull},
	{"runs", "list the session's runs [--all] | --stats [--run ID] [--repo R] [--since D]", runRuns},
	{"runs close", "close an open run [RUN] [--reason ...] [--force]", runRunsClose},
	{"insights", "show cross-session diagnostics, calibration advisories, and operational alerts [--days N] [--json]", runInsights},
	{"alerts ack", "acknowledge active insight alerts [ID...] [--all] [--json]", runAlertsAck},
	{"lease", "manage fleet inference/node reservations: lease acquire|list|renew|release", runLease},
	{"nodes", "list the nodes [--models]", runNodes},
	{"nodes add", "add another machine: nodes add [USER@HOST] [--listen ADDR] [--url URL] [--ttl 10m] [--uses 1]", runNodesAdd},
	{"nodes revoke", "revoke a node's scoped token and forget it: nodes revoke NODE", runNodesRevoke},
	{"drain", "drain NODE [--off]: stop giving a node new work", runDrain},
	{"events", "events RUN [--receipts] [--follow] [--after SEQ] [--exec CMD]: print events or finished attempt receipts as JSON lines", runEvents},
	{"top", "monitor the run timeline, live agents and fleet [--session NAME] [--run ID] [--panes-only]", runTop},
	{"ui", "print the dashboard's address and open it [--no-open]", runUI},
}

func run(args []string, stdout, stderr io.Writer, env func(string) string, cwd string) int {
	c := &cli{stdout: stdout, stderr: stderr, env: env, cwd: cwd}
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		if len(args) > 1 { // help CMD is CMD -h
			return run(append(slices.Clone(args[1:]), "-h"), stdout, stderr, env, cwd)
		}
		usage(stdout)
		return exitOK
	case "--version", "-v":
		args = []string{"version"}
	}
	if cmd, rest := lookup(args); cmd != nil {
		return cmd.run(c, rest)
	}
	// A group's first word alone (swarm config) lists what it has.
	var group []command
	for _, cmd := range commands {
		if strings.HasPrefix(cmd.name, args[0]+" ") {
			group = append(group, cmd)
		}
	}
	if len(group) > 0 {
		w, code := stdout, exitOK
		if len(args) > 1 && args[1] != "-h" && args[1] != "--help" {
			w, code = stderr, exitUsage
			fmt.Fprintf(w, "swarm: unknown command %q; swarm %s has:\n", strings.Join(args, " "), args[0])
		}
		for _, cmd := range group {
			fmt.Fprintf(w, "  %-14s %s\n", cmd.name, cmd.summary)
		}
		return code
	}
	fmt.Fprintf(stderr, "swarm: unknown command %q; `swarm help` lists the commands\n", strings.Join(args, " "))
	return exitUsage
}

// lookup finds the command whose words start args, preferring the longest.
func lookup(args []string) (*command, []string) {
	var best *command
	n := 0
	all := slices.Concat(commands, hidden)
	for i := range all {
		words := strings.Fields(all[i].name)
		if len(words) > n && len(args) >= len(words) && slices.Equal(args[:len(words)], words) {
			best, n = &all[i], len(words)
		}
	}
	return best, args[n:]
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: swarm <command> [arguments]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "commands:")
	for _, cmd := range commands {
		fmt.Fprintf(w, "  %-14s %s\n", cmd.name, cmd.summary)
	}
	fmt.Fprintf(w, "  %-14s %s\n", "help", "print this help")
}

// flags returns a flag set for a subcommand that reports to stderr. Its -h
// starts with the command's line from the command table.
func (c *cli) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("swarm "+name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	fs.Usage = func() {
		w := fs.Output()
		if line := summaries[name]; line != "" {
			fmt.Fprintf(w, "swarm %s: %s\n", name, line)
		}
		if extra := helpExtra[name]; extra != "" {
			fmt.Fprintln(w, extra)
		}
		var any bool
		fs.VisitAll(func(*flag.Flag) { any = true })
		if any {
			fmt.Fprintln(w, "\nflags:")
			fs.PrintDefaults()
		}
	}
	return fs
}

// summaries are the command table's lines by name, for -h. (Filled in
// init: the table refers to the commands, which build their flag sets.)
var summaries = map[string]string{}

func init() {
	for _, cmd := range commands {
		summaries[cmd.name] = cmd.summary
	}
}

// helpExtra is what a command's -h says besides its line and flags.
var helpExtra = map[string]string{
	"turns": "Send one JSON object per line with window (integer), prompt and timeout_ms. Each call uses a fresh sandbox.\n" +
		"The caller owns memory and coordination. No run is created. Uses host networking.",
	"inspect": "views: " + strings.Join(client.Views, ", ") + "\n" +
		"Defaults to status. Use handoff for the outcome, patch stats, checks, published paths and a short report.\n" +
		"Use files with a PATH to read that file.\n" +
		"Use history to see current waits, items needing attention and recent milestones in the agent's run.",
	"top": "A single active run opens directly. Enter opens a run or agent. Esc goes back.\n" +
		"Agents tile automatically. Press g to hide or show the sidebar and ? for help.\n" +
		"Press h in a run for history, Enter for evidence, and left/right to compare sources.\n" +
		"Press f for Fleet in Runs or for the hosts working on an active run.",
}

// parse parses args and maps failures to an exit code; ok is false when the
// command should return code immediately.
func (c *cli) parse(fs *flag.FlagSet, args []string) (code int, ok bool) {
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return exitOK, false
	case err != nil:
		return exitUsage, false
	case fs.NArg() > 0:
		fmt.Fprintf(c.stderr, "%s: unexpected argument %q\n", fs.Name(), fs.Arg(0))
		return exitUsage, false
	}
	return exitOK, true
}

func runVersion(c *cli, args []string) int {
	fs := c.flags("version")
	asJSON := fs.Bool("json", false, "print version and protocol as JSON")
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	if *asJSON {
		return c.emit(map[string]any{"version": version, "protocol": api.ProtocolVersion})
	}
	fmt.Fprintln(c.stdout, "swarm", version)
	return exitOK
}
