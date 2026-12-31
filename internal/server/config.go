package server

import (
	"log/slog"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/model"
)

// Config is what the server's owner may change. Zero durations take the
// defaults in limits.go.
type Config struct {
	// Authorize checks task mutations and resolved worker assignments. Nil disables it.
	Authorize authz.Policy

	PollWait      time.Duration
	Lease         time.Duration
	PlacedTimeout time.Duration
	LostTimeout   time.Duration

	// MaxConcurrent caps the attempts of each harness executing at once across
	// all nodes. Absent or 0 means no cap.
	MaxConcurrent map[string]int

	// Models holds machine-configured 4-axis operational profiles keyed by
	// "<harness>:<canonical_selector>".
	Models map[string]api.ModelProfile

	// Scheduler configures ETA scoring and optional bounded voluntary waiting.
	Scheduler api.SchedulerPolicy

	// ReloadPolicy, if set, loads and validates a fresh server PolicySnapshot
	// on POST /v1/config/reload or SIGHUP without restarting the server.
	ReloadPolicy func() (PolicySnapshot, error)

	// HasCommit reports whether the object store holds a commit. CreateRun
	// refuses a base it does not hold. Nil skips the check.
	HasCommit func(model.GitHash) bool

	// ServerVersion is this server's build version, used to flag outdated nodes.
	ServerVersion string

	// ServerBinary returns metadata for the binary this server can serve for
	// (goos, goarch), or nil if none is available for that platform.
	ServerBinary func(goos, goarch string) *api.BinaryInfo

	// Retention is how long a run may go without an event: an idle open run
	// is closed, a closed one pruned, and a node offline that long is
	// forgotten. 0 disables retention.
	Retention time.Duration

	// OnPrune, if set, is called after a prune, outside the engine lock, with
	// what the pruned runs alone referred to, so their files can be deleted.
	OnPrune func(Pruned)

	// Log receives reconciler faults and retention failures. Nil discards.
	Log *slog.Logger
}

func (c Config) withDefaults() Config {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&c.PollWait, DefaultPollWait)
	def(&c.Lease, DefaultLease)
	def(&c.PlacedTimeout, DefaultPlacedTimeout)
	def(&c.LostTimeout, DefaultLostTimeout)
	return c
}

func (c Config) timing() Timing {
	return Timing{Lease: c.Lease, PlacedTimeout: c.PlacedTimeout, LostTimeout: c.LostTimeout}
}
