// Command swarm is the single swarm binary: server, node agent, CLI and MCP
// server, selected by subcommand.
package main

import (
	"os"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	cwd, _ := os.Getwd()
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.Getenv, cwd))
}
