package node

import (
	"context"

	"github.com/vitarb/swarm/internal/api"
)

// sendRecords sends the records the server has not acknowledged yet, once.
// It reports whether every record is acknowledged.
func (a *attempt) sendRecords(ctx context.Context) (bool, error) {
	a.mu.Lock()
	pending := append([]api.Record(nil), a.st.Records[a.st.Acked:]...)
	a.mu.Unlock()
	if len(pending) == 0 {
		return true, nil
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := a.n.client.Records(cctx, a.id, api.RecordsRequest{Node: a.n.id, Epoch: a.n.epoch, Records: pending})
	if err != nil {
		return false, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if resp.Acked > a.st.Acked && resp.Acked <= uint64(len(a.st.Records)) {
		a.st.Acked = resp.Acked
		a.save()
	}
	return a.st.Acked == uint64(len(a.st.Records)), nil
}

// recordsRefused: the server no longer wants the attempt (it finished or
// forgot it, or a newer agent speaks for this node).
func recordsRefused(err error) bool {
	return hasCode(err, api.CodeConflict, api.CodeNotFound, api.CodeInvalid, api.CodeForbidden)
}

type recordsEnd int

const (
	recordsAcked recordsEnd = iota
	recordsRejected
	recordsShutdown
)

// deliverRecords sends until everything is acknowledged, backing off while
// the server is unreachable.
func (a *attempt) deliverRecords(ctx context.Context) recordsEnd {
	delay := backoffMin
	for {
		all, err := a.sendRecords(ctx)
		switch {
		case err == nil && all:
			return recordsAcked
		case recordsRefused(err):
			a.log.Warn("records refused", "err", err)
			return recordsRejected
		case ctx.Err() != nil:
			return recordsShutdown
		case err != nil:
			a.log.Debug("sending records", "err", err)
		}
		sleep(ctx, delay)
		delay = min(2*delay, backoffMax)
	}
}
