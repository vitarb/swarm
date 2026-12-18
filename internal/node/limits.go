package node

import "time"

// Implementation limits, not configuration. Variables are shortened by tests.
var (
	// tick is how often a running attempt ships its logs, sends pending
	// records and looks for the finalizer's verdict.
	tick = time.Second
	// activeEvery is how many ticks pass between asking the runtime whether
	// a unit still exists, for a unit that vanished without a verdict.
	activeEvery = 3
	// reprobe is how often harnesses and the host are probed again; the node
	// registers again when anything changed.
	reprobe = 5 * time.Minute
	// progressEvery is how often a running attempt's new progress makes the
	// node report at once rather than with its next long-poll.
	progressEvery = 5 * time.Second
	// clearEvery is how often a node that owns its object store empties it.
	clearEvery = 24 * time.Hour

	// updateEvery is how often a node refused for its protocol tries to
	// take the server's binary, so a failing update never loops fast.
	updateEvery = time.Minute

	backoffMin = 250 * time.Millisecond
	backoffMax = 10 * time.Second
)

const (
	// defaultPollSeconds is the long-poll wait until the server names one.
	defaultPollSeconds = 20

	// callTimeout bounds one log shipment or record call, so a hung server
	// cannot stall an attempt's watcher.
	callTimeout = time.Minute
	// stopTimeout bounds one Runtime.Stop: systemd's own stop timeout plus
	// the finalizer.
	stopTimeout = 2 * time.Minute

	// What a task may publish: files beyond these are left out and logged.
	maxPublishFiles = 100
	maxPublishFile  = 64 << 20
	maxPublishTotal = 256 << 20

	// maxCheckLog is how much of a check's output (its end) becomes the
	// check's evidence artifact.
	maxCheckLog = 4 << 20
)
