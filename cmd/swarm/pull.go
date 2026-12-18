package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path"
	"syscall"

	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
)

// agentSocket is the attempt's socket inside a sandbox; a variable so tests
// can point it elsewhere.
var agentSocket = path.Join(runtime.SandboxSocketDir, spool.SocketName)

// runPull merges a finished child's changes into the agent's own workspace.
// The node does the merge: it holds the object store and the workspace.
func runPull(c *cli, args []string) int {
	pos, code, ok := c.parseMixed(c.flags("pull"), args, 1, 1)
	if !ok {
		return code
	}
	sock := c.env(spool.SocketEnv)
	if sock == "" {
		if _, err := os.Stat(agentSocket); err != nil {
			fmt.Fprintln(c.stderr, "swarm pull: only an agent can pull a child's changes into its workspace; "+
				"to bring an agent's changes into your checkout, use swarm apply ID SHA")
			return exitError
		}
		sock = agentSocket
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := node.Pull(ctx, sock, model.TaskID(pos[0]))
	var ce *node.PullConflictError
	switch {
	case errors.As(err, &ce):
		fmt.Fprintf(c.stderr, "swarm pull: the changes of %s conflict with your workspace; nothing was changed. Conflicting paths:\n", pos[0])
		for _, p := range ce.Paths {
			fmt.Fprintln(c.stderr, "  "+p)
		}
		fmt.Fprintf(c.stderr, "Read them with `swarm inspect %s diff` and merge by hand.\n", pos[0])
		return exitConflict
	case err != nil:
		return c.fail(err)
	case res.Again:
		fmt.Fprintf(c.stdout, "%s (sha %s) is already pulled; nothing changed\n", res.Task, short(string(res.SHA)))
		return exitOK
	}
	fmt.Fprintf(c.stdout, "pulled %s (sha %s): %s\n", res.Task, short(string(res.SHA)), plural(len(res.Paths), "path"))
	for _, p := range res.Paths {
		fmt.Fprintln(c.stdout, "  "+p)
	}
	return exitOK
}
