package server

import "time"

// Documented protocol timings ("Node protocol invariants", item 10). Config
// fields left zero take these values.
const (
	DefaultPollWait      = 20 * time.Second // longest a node poll is held open
	DefaultLease         = 60 * time.Second // a node that has not polled for this long is offline
	DefaultPlacedTimeout = 3 * time.Minute  // placed and not started for this long: lost
	DefaultLostTimeout   = 10 * time.Minute // node offline for this long beyond its lease: its attempts are lost
)

// Implementation limits, not configuration.
const (
	// liveInterval is how often node reports alone may republish a run view.
	// Events always publish at once.
	liveInterval = time.Second

	// sweepInterval is how often Tick applies retention.
	sweepInterval = time.Minute

	// maxName is the longest id model.ValidName accepts.
	maxName = 63

	// maxRounds bounds the reconciler loop for one run. Rules fire in batches,
	// so a real run settles in a handful of rounds; reaching this is a bug.
	maxRounds = 1000
)
