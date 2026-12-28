package httpapi

import "time"

// Implementation limits, not configuration.
const (
	maxJSONBody = 16 << 20 // a declare may carry long prompts
	maxArtifact = 1 << 30
	maxBundle   = 2 << 30  // cap git bundle uploads against unbounded disk exhaustion
	maxLog      = 64 << 20 // per attempt log; beyond it bytes are dropped

	maxWait = 60 * time.Second // longest long-poll the server holds

	tmpMaxAge     = 24 * time.Hour   // older leftovers in Dir/tmp are removed at start
	shutdownGrace = 10 * time.Second // for in-flight requests once Serve stops
)

// truncated ends a log that reached maxLog.
const truncated = "\n[swarm: log truncated at 64 MiB; later bytes were dropped]\n"
