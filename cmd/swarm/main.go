// Command swarm is the single swarm binary: server, node agent, CLI and MCP
// server, selected by subcommand.
package main

import (
	"os"
	"runtime/debug"
)

// Make and release builds set version with -ldflags "-X main.version=...".
var version string

func init() {
	info, _ := debug.ReadBuildInfo()
	version = buildVersion(version, info)
}

func buildVersion(stamp string, info *debug.BuildInfo) string {
	if stamp != "" {
		return stamp
	}
	if info == nil || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "dev"
	}
	// Go may infer a module version from a local checkout. Only use the
	// module version for go install ...@version, which has no VCS stamp.
	for _, setting := range info.Settings {
		if setting.Key == "vcs" {
			return "dev"
		}
	}
	return info.Main.Version
}

func main() {
	cwd, _ := os.Getwd()
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.Getenv, cwd))
}
