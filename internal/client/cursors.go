package client

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// MemberBinding records this instance's named participant identity on a run.
type MemberBinding struct {
	ID       string             `json:"id"`
	ClientID string             `json:"client_id"`
	Status   model.MemberStatus `json:"status,omitempty"`
}

// stallCursor remembers the last stall alert delivered for a task attempt so
// repeated waits do not busy-spin while a legitimately slow step runs.
type stallCursor struct {
	Attempt    model.AttemptID `json:"attempt"`
	ReportedAt time.Time       `json:"reported_at"`
}

// cursors remember what a session instance has active, joined, or already told
// its Lead, so wait in a loop reports each settled agent, ready gate, stall
// cooldown, peer update, and message once, and spawns stay in one unified
// active/joined run.
type cursors struct {
	// ClientID is a stable opaque handle binding this instance's member claims
	// on the server so no other instance can accidentally impersonate it.
	ClientID string `json:"client_id,omitempty"`
	// ActiveRun is the instance's current open run for independent spawns.
	ActiveRun model.RunID `json:"active_run,omitempty"`
	// JoinedRun is the run this instance explicitly joined via join_run. While
	// non-empty, mutating operations pin strictly to this run.
	JoinedRun model.RunID `json:"joined_run,omitempty"`
	// RunMembers remembers this instance's member identity per run.
	RunMembers map[model.RunID]MemberBinding `json:"run_members,omitempty"`
	// Reported maps "<run>/<task>" to the number of attempts the agent had
	// when it was reported settled. A retry adds an attempt, so the agent is
	// reported again when that attempt settles.
	Reported map[string]int `json:"reported,omitempty"`
	// ReportedState records the task state when it was reported settled so
	// state transitions with unchanged attempt count (e.g. blocked -> cancelled
	// after 0 attempts) are reported again by implicit waits.
	ReportedState map[string]string `json:"reported_state,omitempty"`
	// ReportedGates maps "<run>/<task>" to the GateReadySeq already reported
	// by wait, so each gate transition wakes wait once.
	ReportedGates map[string]uint64 `json:"reported_gates,omitempty"`
	// ReportedStalls maps "<run>/<task>" to the last stall notification
	// delivered for an attempt so repeated waits re-alert every stall_seconds
	// instead of busy-spinning.
	ReportedStalls map[string]stallCursor `json:"reported_stalls,omitempty"`
	// Seen is the highest message seq per run already reported (attempt mode
	// or legacy anonymous runs).
	Seen map[model.RunID]uint64 `json:"seen,omitempty"`
	// SeenByMember is the highest message seq per "<run>/<member>" already reported.
	SeenByMember map[string]uint64 `json:"seen_by_member,omitempty"`
	// SeenBoard is the highest Run Blackboard seq per run already delivered
	// via wait (kept independent of Seen so addressed messages and board deltas
	// never skip or double-deliver each other).
	SeenBoard map[model.RunID]uint64 `json:"seen_board,omitempty"`
	// SeenBoardByMember is the highest Run Blackboard seq per "<run>/<member>".
	SeenBoardByMember map[string]uint64 `json:"seen_board_by_member,omitempty"`
	// SeenMemberSeq is the highest peer-update seq per "<run>/<member>" already reported.
	SeenMemberSeq map[string]uint64 `json:"seen_member_seq,omitempty"`
	// Spawned holds "<run>/<task>" of every agent this instance started: a
	// wait without ids is about those, not about every agent of the session.
	Spawned map[string]bool `json:"spawned,omitempty"`
}

// cursorMaxAge is how long a cursor file nobody wrote to is kept.
const cursorMaxAge = 30 * 24 * time.Hour

func reportKey(run model.RunID, task model.TaskID) string { return string(run) + "/" + string(task) }
func memberCursorKey(run model.RunID, member string) string {
	return string(run) + "/" + member
}

func (c cursors) clone() cursors {
	return cursors{
		ClientID:          c.ClientID,
		ActiveRun:         c.ActiveRun,
		JoinedRun:         c.JoinedRun,
		RunMembers:        maps.Clone(c.RunMembers),
		Reported:          maps.Clone(c.Reported),
		ReportedState:     maps.Clone(c.ReportedState),
		ReportedGates:     maps.Clone(c.ReportedGates),
		ReportedStalls:    maps.Clone(c.ReportedStalls),
		Seen:              maps.Clone(c.Seen),
		SeenByMember:      maps.Clone(c.SeenByMember),
		SeenBoard:         maps.Clone(c.SeenBoard),
		SeenBoardByMember: maps.Clone(c.SeenBoardByMember),
		SeenMemberSeq:     maps.Clone(c.SeenMemberSeq),
		Spawned:           maps.Clone(c.Spawned),
	}
}

func (c *cursors) ensureClientID() string {
	if c.ClientID != "" {
		return c.ClientID
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	c.ClientID = "c-" + hex.EncodeToString(b[:])
	return c.ClientID
}

func (c *cursors) setMember(run model.RunID, b MemberBinding) {
	if c.RunMembers == nil {
		c.RunMembers = map[model.RunID]MemberBinding{}
	}
	c.RunMembers[run] = b
}

func (c *cursors) clearMember(run model.RunID) {
	delete(c.RunMembers, run)
	if c.JoinedRun == run {
		c.JoinedRun = ""
	}
	if c.ActiveRun == run {
		c.ActiveRun = ""
	}
}

func (c *cursors) reported(run model.RunID, t *model.Task) bool {
	k := reportKey(run, t.Spec.ID)
	n, ok := c.Reported[k]
	if !ok || n != len(t.Attempts) {
		return false
	}
	if st, has := c.ReportedState[k]; has && st != string(t.State) {
		return false
	}
	return true
}

func (c *cursors) markReported(run model.RunID, t *model.Task) {
	if c.Reported == nil {
		c.Reported = map[string]int{}
	}
	if c.ReportedState == nil {
		c.ReportedState = map[string]string{}
	}
	k := reportKey(run, t.Spec.ID)
	c.Reported[k] = len(t.Attempts)
	c.ReportedState[k] = string(t.State)
}

func (c *cursors) gateReported(run model.RunID, t *model.Task) bool {
	if t.GateReadySeq == 0 {
		return false
	}
	seq, ok := c.ReportedGates[reportKey(run, t.Spec.ID)]
	return ok && seq == t.GateReadySeq
}

func (c *cursors) markGateReported(run model.RunID, t *model.Task) {
	if t.GateReadySeq == 0 {
		return
	}
	if c.ReportedGates == nil {
		c.ReportedGates = map[string]uint64{}
	}
	c.ReportedGates[reportKey(run, t.Spec.ID)] = t.GateReadySeq
}

func (c *cursors) stallReported(run model.RunID, t *model.Task, att model.AttemptID, stallSeconds int, now time.Time) bool {
	if att == "" || stallSeconds <= 0 {
		return false
	}
	prev, ok := c.ReportedStalls[reportKey(run, t.Spec.ID)]
	if !ok || prev.Attempt != att || prev.ReportedAt.IsZero() {
		return false
	}
	if prev.ReportedAt.After(now) {
		return false
	}
	return now.Sub(prev.ReportedAt) < time.Duration(stallSeconds)*time.Second
}

func (c *cursors) markStallReported(run model.RunID, t *model.Task, att model.AttemptID, reportedAt, now time.Time) {
	if att == "" || reportedAt.IsZero() {
		return
	}
	if c.ReportedStalls == nil {
		c.ReportedStalls = map[string]stallCursor{}
	}
	k := reportKey(run, t.Spec.ID)
	if prev, ok := c.ReportedStalls[k]; ok && !prev.ReportedAt.IsZero() {
		if prev.Attempt != att && attemptIndex(t, prev.Attempt) > attemptIndex(t, att) {
			return
		}
		if prev.Attempt == att && prev.ReportedAt.After(reportedAt) && !prev.ReportedAt.After(now) {
			return
		}
	}
	c.ReportedStalls[k] = stallCursor{Attempt: att, ReportedAt: reportedAt}
}

func attemptIndex(t *model.Task, id model.AttemptID) int {
	for i := range t.Attempts {
		if t.Attempts[i].ID == id {
			return i
		}
	}
	return -1
}

func (c *cursors) markSpawned(run model.RunID, id model.TaskID) {
	if c.Spawned == nil {
		c.Spawned = map[string]bool{}
	}
	c.Spawned[reportKey(run, id)] = true
}

func (c *cursors) seenMsg(run model.RunID, member string) uint64 {
	if member != "" {
		return c.SeenByMember[memberCursorKey(run, member)]
	}
	return c.Seen[run]
}

func (c *cursors) see(run model.RunID, seq uint64) {
	if c.Seen == nil {
		c.Seen = map[model.RunID]uint64{}
	}
	c.Seen[run] = max(c.Seen[run], seq)
}

func (c *cursors) seeForMember(run model.RunID, member string, seq uint64) {
	if member == "" {
		c.see(run, seq)
		return
	}
	if c.SeenByMember == nil {
		c.SeenByMember = map[string]uint64{}
	}
	k := memberCursorKey(run, member)
	c.SeenByMember[k] = max(c.SeenByMember[k], seq)
}

func (c *cursors) seenBoard(run model.RunID, member string) uint64 {
	if member != "" {
		return c.SeenBoardByMember[memberCursorKey(run, member)]
	}
	return c.SeenBoard[run]
}

func (c *cursors) seeBoardForMember(run model.RunID, member string, seq uint64) {
	if member == "" {
		if c.SeenBoard == nil {
			c.SeenBoard = map[model.RunID]uint64{}
		}
		c.SeenBoard[run] = max(c.SeenBoard[run], seq)
		return
	}
	if c.SeenBoardByMember == nil {
		c.SeenBoardByMember = map[string]uint64{}
	}
	k := memberCursorKey(run, member)
	c.SeenBoardByMember[k] = max(c.SeenBoardByMember[k], seq)
}

func (c *cursors) seenPeerSeq(run model.RunID, member string) uint64 {
	if member == "" {
		return 0
	}
	return c.SeenMemberSeq[memberCursorKey(run, member)]
}

func (c *cursors) seePeerSeq(run model.RunID, member string, seq uint64) {
	if member == "" {
		return
	}
	if c.SeenMemberSeq == nil {
		c.SeenMemberSeq = map[string]uint64{}
	}
	k := memberCursorKey(run, member)
	c.SeenMemberSeq[k] = max(c.SeenMemberSeq[k], seq)
}

// loadSessionCursors reads cursors from disk when s.cursorFile() is configured,
// or from the session's in-memory store when no state directory is set.
func (s *Session) loadSessionCursors() cursors {
	if path := s.cursorFile(); path != "" {
		return loadCursors(path)
	}
	s.cursorMu.Lock()
	defer s.cursorMu.Unlock()
	return s.memCursors.clone()
}

// updateSessionCursors updates cursors under flock (when on disk) or mutex
// (when in-memory).
func (s *Session) updateSessionCursors(fn func(*cursors)) error {
	if path := s.cursorFile(); path != "" {
		return updateCursors(path, fn)
	}
	s.cursorMu.Lock()
	defer s.cursorMu.Unlock()
	fn(&s.memCursors)
	return nil
}

// ensureClientID returns this instance's persisted stable client handle.
func (s *Session) ensureClientID() (string, error) {
	cur := s.loadSessionCursors()
	if cur.ClientID != "" {
		return cur.ClientID, nil
	}
	var cid string
	if err := s.updateSessionCursors(func(c *cursors) {
		cid = c.ensureClientID()
	}); err != nil {
		return "", err
	}
	return cid, nil
}

// cursorFile is the instance's cursor file, or "" when there is no state
// directory (then nothing is remembered between calls): <session>.json for a
// plain terminal, <session>~<instance>.json for a harness conversation.
func (s *Session) cursorFile() string {
	if s.state == "" {
		return ""
	}
	name := s.id
	if s.instance != "" {
		name += "~" + s.instance
	}
	return filepath.Join(s.state, name+".json")
}

// pruneCursors deletes the files in dir nobody has written to for
// cursorMaxAge, except keep: every Lead conversation leaves one behind.
// Best effort: a file left is harmless.
func pruneCursors(dir, keep string, now time.Time) {
	if dir == "" {
		return
	}
	keepLock := keep + ".lock"
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if path == keep || path == keepLock {
			continue
		}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > cursorMaxAge {
			os.Remove(path)
		}
	}
}

// loadCursors reads the file. A missing or unreadable file starts afresh: at
// worst something is reported twice.
func loadCursors(path string) cursors {
	var c cursors
	if path == "" {
		return c
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	if json.Unmarshal(data, &c) != nil {
		return cursors{}
	}
	return c
}

// updateCursors serializes read-modify-write updates to path under an advisory
// flock so concurrent Wait / Spawn / CloseRun calls never clobber ActiveRun or
// drop reported entries.
func updateCursors(path string, fn func(*cursors)) error {
	if path == "" {
		var c cursors
		fn(&c)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	for {
		err = syscall.Flock(int(lf.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	c := loadCursors(path)
	fn(&c)
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return writeAtomic(path, data)
}
