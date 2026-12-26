package httpapi

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

const (
	ticketPrefix    = "swj_"
	nodeTokenPrefix = "swn_"
	uiTicketPrefix  = "swu_"

	defaultTicketTTLSeconds = 600
	maxTicketTTLSeconds     = 24 * 3600
	maxTicketUses           = 100

	uiTicketTTL       = 60 * time.Second
	uiSessionTTL      = 24 * time.Hour
	maxUITickets      = 256
	maxUISessions     = 256
)

type joinTicket struct {
	expires   time.Time
	remaining int
	replace   bool
}

type persistedNodeToken struct {
	Hash    string    `json:"hash"`
	Created time.Time `json:"created"`
}

// authStore holds short-lived in-memory join tickets and durable SHA-256-hashed
// per-node bearer tokens persisted in a dedicated 0600 JSON file (isolated from
// events.db so binary rollbacks never collide with run buckets).
type authStore struct {
	mu         sync.RWMutex
	now        func() time.Time
	path       string
	tickets    map[string]*joinTicket // raw ticket -> remaining uses & expiry
	uiTickets  map[string]time.Time   // raw one-time UI ticket -> expiry
	uiSessions map[string]time.Time   // sha256(ui session cookie) -> expiry
	byHash     map[string]model.NodeID
	hashByNode map[model.NodeID]string
	records    map[model.NodeID]persistedNodeToken
}

func newAuthStore(now func() time.Time, path string) (*authStore, error) {
	a := &authStore{
		now:        now,
		path:       path,
		tickets:    map[string]*joinTicket{},
		uiTickets:  map[string]time.Time{},
		uiSessions: map[string]time.Time{},
		byHash:     map[string]model.NodeID{},
		hashByNode: map[model.NodeID]string{},
		records:    map[model.NodeID]persistedNodeToken{},
	}
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("httpapi: read node tokens: %w", err)
		}
		if len(raw) > 0 {
			var recs map[model.NodeID]persistedNodeToken
			if err := json.Unmarshal(raw, &recs); err != nil {
				return nil, fmt.Errorf("httpapi: parse node tokens %s: %w", path, err)
			}
			for id, rec := range recs {
				if rec.Hash == "" {
					continue
				}
				a.records[id] = rec
				a.byHash[rec.Hash] = id
				a.hashByNode[id] = rec.Hash
			}
		}
	}
	return a, nil
}

func (a *authStore) saveLocked(recs map[model.NodeID]persistedNodeToken) (renamed bool, err error) {
	if a.path == "" {
		return true, nil
	}
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return false, err
	}
	data = append(data, '\n')
	dir := filepath.Dir(a.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(dir, ".node-tokens-*")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	cleanup := func(err error) (bool, error) {
		f.Close()
		os.Remove(tmp)
		return false, err
	}
	if err := f.Chmod(0o600); err != nil {
		return cleanup(err)
	}
	if _, err := f.Write(data); err != nil {
		return cleanup(err)
	}
	if err := f.Sync(); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, a.path); err != nil {
		os.Remove(tmp)
		return false, err
	}
	if err := syncDir(dir); err != nil {
		// Rename already committed the new file at a.path; tell caller so
		// in-memory state stays consistent with disk before returning err.
		return true, err
	}
	return true, nil
}

func syncDir(dir string) error {
	df, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer df.Close()
	if err := df.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

func randomToken(prefix string) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func (a *authStore) sweepLocked(now time.Time) {
	for k, t := range a.tickets {
		if !now.Before(t.expires) || t.remaining <= 0 {
			delete(a.tickets, k)
		}
	}
}

func (a *authStore) mintTicket(ttlSeconds, uses int, replace bool) (string, time.Time, int, error) {
	if ttlSeconds < 0 {
		return "", time.Time{}, 0, apiErr(api.CodeInvalid, "ttl_seconds must not be negative")
	}
	if ttlSeconds == 0 {
		ttlSeconds = defaultTicketTTLSeconds
	}
	if ttlSeconds > maxTicketTTLSeconds {
		return "", time.Time{}, 0, apiErr(api.CodeInvalid, "ttl_seconds must be at most %d", maxTicketTTLSeconds)
	}
	if uses < 0 {
		return "", time.Time{}, 0, apiErr(api.CodeInvalid, "max_uses must not be negative")
	}
	if uses == 0 {
		uses = 1
	}
	if uses > maxTicketUses {
		return "", time.Time{}, 0, apiErr(api.CodeInvalid, "max_uses must be at most %d", maxTicketUses)
	}
	tok, err := randomToken(ticketPrefix)
	if err != nil {
		return "", time.Time{}, 0, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.sweepLocked(now)
	exp := now.Add(time.Duration(ttlSeconds) * time.Second)
	a.tickets[tok] = &joinTicket{expires: exp, remaining: uses, replace: replace}
	return tok, exp, uses, nil
}

func (a *authStore) hasValidTicket(tok string) bool {
	if !strings.HasPrefix(tok, ticketPrefix) {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	t, ok := a.tickets[tok]
	return ok && t.remaining > 0 && a.now().Before(t.expires)
}

func (a *authStore) consumeTicketAndMintNodeToken(ticket string, id model.NodeID, hasRegistered func(model.NodeID) bool, beforeReplace func(model.NodeID) error) (rawToken string, err error) {
	if !strings.HasPrefix(ticket, ticketPrefix) {
		return "", apiErr(api.CodeUnauthorized, "invalid or expired join ticket")
	}
	if !model.ValidName(string(id)) {
		return "", apiErr(api.CodeInvalid, "node id %q is not a valid name", id)
	}
	raw, err := randomToken(nodeTokenPrefix)
	if err != nil {
		return "", err
	}
	h := hashToken(raw)

	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.sweepLocked(now)
	jt, ok := a.tickets[ticket]
	if !ok || jt.remaining <= 0 || !now.Before(jt.expires) {
		return "", apiErr(api.CodeUnauthorized, "invalid or expired join ticket")
	}
	prev, hasTok := a.hashByNode[id]
	registered := hasRegistered != nil && hasRegistered(id)
	if !jt.replace && (hasTok || registered) {
		return "", apiErr(api.CodeConflict, "node %s already exists; choose another --name, revoke it first with `swarm nodes revoke %s`, or mint a ticket with --replace", id, id)
	}
	if jt.replace && registered && beforeReplace != nil {
		// Retire the previous registration BEFORE rotating credentials so
		// active-work refusals or store failures leave the old credential
		// and ticket completely intact.
		if err := beforeReplace(id); err != nil {
			return "", err
		}
	}

	next := make(map[model.NodeID]persistedNodeToken, len(a.records)+1)
	for k, v := range a.records {
		next[k] = v
	}
	next[id] = persistedNodeToken{Hash: h, Created: now.UTC()}
	renamed, saveErr := a.saveLocked(next)
	if renamed {
		jt.remaining--
		if jt.remaining <= 0 {
			delete(a.tickets, ticket)
		}
		if hasTok {
			delete(a.byHash, prev)
		}
		a.records = next
		a.byHash[h] = id
		a.hashByNode[id] = h
	}
	if saveErr != nil {
		return "", saveErr
	}
	return raw, nil
}

func (a *authStore) matchNodeToken(tok string) (model.NodeID, string, bool) {
	if !strings.HasPrefix(tok, nodeTokenPrefix) {
		return "", "", false
	}
	h := hashToken(tok)
	a.mu.RLock()
	defer a.mu.RUnlock()
	id, ok := a.byHash[h]
	return id, h, ok
}

func (a *authStore) hasTokenForNode(id model.NodeID) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	_, ok := a.hashByNode[id]
	return ok
}

func (a *authStore) tokenStillValid(id model.NodeID, hash string) bool {
	if hash == "" {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.hashByNode[id] == hash
}

func (a *authStore) revokeNodeToken(id model.NodeID) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	prev, had := a.hashByNode[id]
	if !had {
		return false, nil
	}
	next := make(map[model.NodeID]persistedNodeToken, len(a.records))
	for k, v := range a.records {
		if k != id {
			next[k] = v
		}
	}
	renamed, saveErr := a.saveLocked(next)
	if renamed {
		a.records = next
		delete(a.hashByNode, id)
		delete(a.byHash, prev)
	}
	if saveErr != nil {
		return renamed, saveErr
	}
	return true, nil
}

// mintUITicket creates a short-lived, single-use dashboard login ticket.
func (a *authStore) mintUITicket() (string, time.Time, error) {
	tok, err := randomToken(uiTicketPrefix)
	if err != nil {
		return "", time.Time{}, err
	}
	now := a.now()
	exp := now.Add(uiTicketTTL)
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, t := range a.uiTickets {
		if !now.Before(t) {
			delete(a.uiTickets, k)
		}
	}
	if len(a.uiTickets) >= maxUITickets {
		var oldestKey string
		var oldestExp time.Time
		for k, t := range a.uiTickets {
			if oldestKey == "" || t.Before(oldestExp) {
				oldestKey, oldestExp = k, t
			}
		}
		delete(a.uiTickets, oldestKey)
	}
	a.uiTickets[tok] = exp
	return tok, exp, nil
}

// redeemUITicket atomically consumes a single-use UI ticket and mints a
// revocable in-memory dashboard session token.
func (a *authStore) redeemUITicket(ticket string) (string, bool, error) {
	if !strings.HasPrefix(ticket, uiTicketPrefix) {
		return "", false, nil
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.uiTickets[ticket]
	if !ok {
		return "", false, nil
	}
	delete(a.uiTickets, ticket)
	if !now.Before(exp) {
		return "", false, nil
	}
	sess, err := randomToken("sws_")
	if err != nil {
		return "", false, err
	}
	for k, t := range a.uiSessions {
		if !now.Before(t) {
			delete(a.uiSessions, k)
		}
	}
	if len(a.uiSessions) >= maxUISessions {
		var oldestKey string
		var oldestExp time.Time
		for k, t := range a.uiSessions {
			if oldestKey == "" || t.Before(oldestExp) {
				oldestKey, oldestExp = k, t
			}
		}
		delete(a.uiSessions, oldestKey)
	}
	a.uiSessions[hashToken(sess)] = now.Add(uiSessionTTL)
	return sess, true, nil
}

func (a *authStore) validUISession(sess string) bool {
	if sess == "" {
		return false
	}
	now := a.now()
	h := hashToken(sess)
	a.mu.RLock()
	exp, ok := a.uiSessions[h]
	a.mu.RUnlock()
	return ok && now.Before(exp)
}

// createUITicket mints a short-lived single-use dashboard sign-in ticket (operator-only).
func (s *Server) createUITicket(w http.ResponseWriter, r *http.Request) {
	tok, exp, err := s.auth.mintUITicket()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, api.UITicketResponse{Ticket: tok, ExpiresAt: exp.UTC()})
}

// createJoinTicket mints a short-lived enrollment ticket (operator-only).
func (s *Server) createJoinTicket(w http.ResponseWriter, r *http.Request) {
	var req api.JoinTicketRequest
	if r.ContentLength != 0 {
		if err := decode(w, r, &req); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	tok, exp, uses, err := s.auth.mintTicket(req.TTLSeconds, req.MaxUses, req.Replace)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, api.JoinTicketResponse{Ticket: tok, ExpiresAt: exp.UTC(), MaxUses: uses})
}

// join redeems a short-lived join ticket for a scoped per-node bearer token.
func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	var req api.JoinRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	ticket, _ := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	s.nodeLifecycleMu.Lock()
	token, err := s.auth.consumeTicketAndMintNodeToken(strings.TrimSpace(ticket), req.NodeID, s.eng.HasNode, func(id model.NodeID) error {
		if ferr := s.eng.ForgetIdle(id); ferr != nil && !hasAPICode(ferr, api.CodeNotFound) {
			return ferr
		}
		return nil
	})
	s.nodeLifecycleMu.Unlock()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	resp := api.JoinResponse{Token: token, NodeID: req.NodeID, ServerVersion: s.version}
	if bi := s.binaryInfo("", ""); bi != nil {
		resp.BinarySHA, resp.OS, resp.Arch = bi.SHA256, bi.OS, bi.Arch
	}
	reply(w, resp)
}

// revokeNode invalidates a node's scoped bearer token and removes its record.
// Shared-token and embedded nodes have no scoped token to revoke and return
// conflict instead of misleading success. Under nodeLifecycleMu, Forget runs
// before token removal so a partial failure in either store stays retryable.
func (s *Server) revokeNode(w http.ResponseWriter, r *http.Request) {
	id := nodeParam(r)
	s.nodeLifecycleMu.Lock()
	defer s.nodeLifecycleMu.Unlock()
	if !s.auth.hasTokenForNode(id) {
		if s.eng.HasNode(id) {
			s.fail(w, r, apiErr(api.CodeConflict, "node %s does not use a scoped node token (it uses the shared cluster token or runs inside the server); stop it with `swarm node leave` or rotate the cluster token", id))
			return
		}
		s.fail(w, r, apiErr(api.CodeNotFound, "node %s has no scoped token or active registration", id))
		return
	}
	if err := s.eng.Forget(id); err != nil && !hasAPICode(err, api.CodeNotFound) {
		s.fail(w, r, err)
		return
	}
	if _, err := s.auth.revokeNodeToken(id); err != nil {
		s.fail(w, r, err)
		return
	}
	reply(w, struct{}{})
}

func hasAPICode(err error, code string) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Code == code
}
