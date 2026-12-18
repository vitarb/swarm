package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
)

// opContext is an immutable per-operation snapshot of the caller's identity,
// status, configuration, and header-bound API client for one run. Capturing it
// at operation entry avoids mutating shared Session state across concurrent
// MCP calls.
type opContext struct {
	run       model.RunID
	memberID  string             // "" in attempt mode or when unbound on a run
	clientID  string             // opaque client handle bound to memberID
	joinedRev uint64             // revision of a membership created by this operation
	actor     string             // "lead:<id>", task id in attempt mode, or "lead"
	status    model.MemberStatus // live member status, empty if unbound or scoped to an attempt
	api       *api.Client        // immutable client carrying Swarm-Member/Swarm-Client when bound
	cfg       *config.Config
}

// readOpContext resolves the caller's read-only identity on v without
// auto-joining.
func (s *Session) readOpContext(v *api.RunView, cfg *config.Config) opContext {
	if s.attempt != nil {
		return opContext{
			run:   s.attempt.run,
			actor: string(s.attempt.task),
			api:   s.api,
			cfg:   cfg,
		}
	}
	if v == nil {
		return opContext{actor: model.AddrLead, api: s.api, cfg: cfg}
	}
	cur := s.loadSessionCursors()
	if b, ok := cur.RunMembers[v.Run.ID]; ok && b.ID != "" {
		var status model.MemberStatus
		if m := v.Run.Members[b.ID]; m != nil && m.Left == nil && (m.ClientID == "" || m.ClientID == b.ClientID) {
			status = m.Status
			return opContext{
				run:      v.Run.ID,
				memberID: b.ID,
				clientID: b.ClientID,
				actor:    model.ActorMember(b.ID),
				status:   status,
				api:      s.api.WithMember(b.ID, b.ClientID),
				cfg:      cfg,
			}
		}
	}
	if cur.ClientID != "" {
		for _, id := range v.Run.MemberOrder {
			if m := v.Run.Members[id]; m != nil && m.Left == nil && m.ClientID == cur.ClientID {
				return opContext{
					run:      v.Run.ID,
					memberID: m.ID,
					clientID: cur.ClientID,
					actor:    model.ActorMember(m.ID),
					status:   m.Status,
					api:      s.api.WithMember(m.ID, cur.ClientID),
					cfg:      cfg,
				}
			}
		}
	}
	return opContext{
		run:   v.Run.ID,
		actor: model.AddrLead,
		api:   s.api,
		cfg:   cfg,
	}
}

// memberOpContext resolves the caller's identity for a run operation. It
// preserves existing bindings and can lazily join an open run of this session
// or repository as an active member.
func (s *Session) memberOpContext(ctx context.Context, v *api.RunView, cfg *config.Config, autoJoin bool) (opContext, error) {
	if s.attempt != nil {
		return opContext{
			run:   s.attempt.run,
			actor: string(s.attempt.task),
			api:   s.api,
			cfg:   cfg,
		}, nil
	}
	if v == nil {
		return opContext{actor: model.AddrLead, api: s.api, cfg: cfg}, nil
	}
	cur := s.loadSessionCursors()

	// 1. Existing per-run binding in this instance's cursor.
	if b, ok := cur.RunMembers[v.Run.ID]; ok && b.ID != "" {
		if err := s.checkMemberBinding(v, b.ID, b.ClientID); err != nil {
			return opContext{}, err
		}
		m := v.Run.Members[b.ID]
		if b.Status != m.Status {
			_ = s.updateSessionCursors(func(c *cursors) {
				if curB, exists := c.RunMembers[v.Run.ID]; exists && curB.ID == b.ID && curB.ClientID == b.ClientID {
					curB.Status = m.Status
					c.RunMembers[v.Run.ID] = curB
				}
			})
		}
		return opContext{
			run:      v.Run.ID,
			memberID: b.ID,
			clientID: b.ClientID,
			actor:    model.ActorMember(b.ID),
			status:   m.Status,
			api:      s.api.WithMember(b.ID, b.ClientID),
			cfg:      cfg,
		}, nil
	}

	// 2. Re-discover an active membership already owned by this instance's ClientID.
	if cur.ClientID != "" {
		for _, id := range v.Run.MemberOrder {
			if m := v.Run.Members[id]; m != nil && m.Left == nil && m.ClientID == cur.ClientID {
				b := MemberBinding{ID: m.ID, ClientID: cur.ClientID, Status: m.Status}
				_ = s.updateSessionCursors(func(c *cursors) { c.setMember(v.Run.ID, b) })
				return opContext{
					run:      v.Run.ID,
					memberID: m.ID,
					clientID: cur.ClientID,
					actor:    model.ActorMember(m.ID),
					status:   m.Status,
					api:      s.api.WithMember(m.ID, cur.ClientID),
					cfg:      cfg,
				}, nil
			}
		}
	}

	sameRepo := s.repoKey != "" && v.Run.Spec.RepoKey == s.repoKey
	if autoJoin && v.Run.Status == model.StatusOpen && (sameRepo || (v.Run.Spec.Session == s.id && len(v.Run.Members) > 0)) {
		return s.joinActiveMember(ctx, v, cfg)
	}

	return opContext{
		run:   v.Run.ID,
		actor: model.AddrLead,
		api:   s.api,
		cfg:   cfg,
	}, nil
}

func (s *Session) checkMemberBinding(v *api.RunView, memberID, clientID string) error {
	m := v.Run.Members[memberID]
	if !m.Active() {
		return fmt.Errorf("your membership %q in run %s is no longer active; rejoin with %s",
			memberID, v.Run.ID, s.hints.join(string(v.Run.ID)))
	}
	if clientID == "" || m.ClientID != clientID {
		return fmt.Errorf("member %q in run %s belongs to another session; rejoin with %s",
			memberID, v.Run.ID, s.hints.join(string(v.Run.ID)))
	}
	return nil
}

// joinActiveMember claims a member name for this client on the target run.
func (s *Session) joinActiveMember(ctx context.Context, v *api.RunView, cfg *config.Config) (opContext, error) {
	cid, err := s.ensureClientID()
	if err != nil {
		return opContext{}, err
	}
	baseName := s.defaultMemberID()
	for try := range 8 {
		name := uniqueMemberID(v.Run, baseName, try)
		resp, err := s.api.WithMember(name, cid).JoinMember(ctx, v.Run.ID, api.JoinMemberRequest{
			ID:       name,
			ClientID: cid,
			Status:   model.MemberActive,
			Checkout: s.checkoutID,
		})
		if err != nil {
			var ae *api.Error
			if errors.As(err, &ae) && ae.Code == api.CodeConflict {
				if fresh, ferr := s.api.Run(ctx, v.Run.ID, 0, 0); ferr == nil {
					v = fresh
					s.setView(v)
				}
				continue
			}
			return opContext{}, s.serverErr(err)
		}
		b := MemberBinding{ID: resp.Member.ID, ClientID: cid, Status: resp.Member.Status}
		_ = s.updateSessionCursors(func(c *cursors) {
			c.setMember(v.Run.ID, b)
			c.seePeerSeq(v.Run.ID, b.ID, resp.Seq)
		})
		return opContext{
			run:       v.Run.ID,
			memberID:  b.ID,
			clientID:  cid,
			joinedRev: resp.Member.Rev,
			actor:     model.ActorMember(b.ID),
			status:    b.Status,
			api:       s.api.WithMember(b.ID, cid),
			cfg:       cfg,
		}, nil
	}
	return opContext{}, fmt.Errorf("could not claim a unique member name in run %s; join explicitly with %s",
		v.Run.ID, s.hints.join(string(v.Run.ID)))
}

// defaultMemberID picks a short, readable, valid default member ID for this
// session instance.
func (s *Session) defaultMemberID() string {
	if s.instance != "" {
		name := model.NameFrom(s.instance)
		if len(name) > 24 {
			name = strings.TrimRight(name[:24], ".-_")
		}
		if name != "" && model.ValidName(name) && !model.ReservedTaskID(model.TaskID(name)) {
			return name
		}
	}
	return "main"
}

// uniqueMemberID chooses an unused member ID based on base, avoiding active
// members already on run.
func uniqueMemberID(run *model.Run, base string, attempt int) string {
	if base == "" || !model.ValidName(base) || model.ReservedTaskID(model.TaskID(base)) {
		base = "lead"
	}
	taken := func(name string) bool {
		if run == nil {
			return false
		}
		m := run.Members[name]
		return m != nil && m.Left == nil
	}
	if attempt == 0 && !taken(base) {
		return base
	}
	prefix := base
	if len(prefix) > 20 {
		prefix = strings.TrimRight(prefix[:20], ".-_")
		if prefix == "" {
			prefix = "lead"
		}
	}
	for n := max(2, attempt+2); ; n++ {
		cand := prefix + "-" + strconv.Itoa(n)
		if model.ValidName(cand) && !taken(cand) {
			return cand
		}
	}
}

// withCheckoutLock acquires the canonical per-worktree advisory flock
// (<gitDir>/swarm-checkout.lock) for the duration of fn. Processes sharing a
// checkout serialize snapshot and apply disk access regardless of their
// XDG_CACHE_HOME, while sibling git worktrees have distinct git dirs and run
// without contending on each other.
func (s *Session) withCheckoutLock(ctx context.Context, fn func() error) error {
	if s.gitDir == "" {
		return fn()
	}
	lockPath := filepath.Join(s.gitDir, "swarm-checkout.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("opening checkout lock %s: %w", lockPath, err)
	}
	defer f.Close()

	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return fmt.Errorf("locking checkout %s: %w", lockPath, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}
