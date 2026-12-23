// Package model defines swarm's domain: specs, events, and the fold that turns
// a run's event log into its state. It performs no I/O and imports nothing
// from the rest of swarm.
package model

import (
	"regexp"
	"strings"
)

type (
	RunID     string
	TaskID    string
	AttemptID string
	NodeID    string

	// Digest is the lowercase hex SHA-256 of an artifact's bytes.
	Digest string

	// GitHash is a git object name: 40 (SHA-1) or 64 (SHA-256) hex digits.
	GitHash string
)

var (
	nameRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	digestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitRE    = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
)

// ValidName reports whether s can be a run, task, attempt or node id. The
// alphabet is safe in file names, URLs and systemd unit names.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// NameFrom makes s a valid name: lower case, a dash for every character
// outside the alphabet, no leading punctuation, at most 63 characters. It is
// "" when nothing is left.
func NameFrom(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.TrimLeft(b.String(), "._-")
	if len(out) > 63 {
		out = out[:63]
	}
	if !ValidName(out) {
		return ""
	}
	return out
}

func (d Digest) Valid() bool  { return digestRE.MatchString(string(d)) }
func (h GitHash) Valid() bool { return gitRE.MatchString(string(h)) }

// Addresses that are not task ids. A task may not take one of these names.
const (
	AddrLead     = "lead"
	AddrLeads    = "leads"
	AddrParent   = "parent"
	AddrChildren = "children"
	AddrPeers    = "peers"
	AddrBoard    = "board"
	AddrSystem   = "system"
)

// ReservedTaskID reports whether id collides with a message address or actor.
func ReservedTaskID(id TaskID) bool {
	switch string(id) {
	case AddrLead, AddrLeads, AddrParent, AddrChildren, AddrPeers, AddrBoard, AddrSystem:
		return true
	}
	return false
}

// Actors, as recorded in Event.Actor.
const (
	ActorLead    = "lead"
	ActorSystem  = "system"
	memberPrefix = "lead:"
)

func ActorTask(id TaskID) string   { return "task:" + string(id) }
func ActorNode(id NodeID) string   { return "node:" + string(id) }
func ActorMember(id string) string { return memberPrefix + id }

// MemberFromAddr extracts the member id from a named participant address
// ("lead:<id>"), or returns ("", false).
func MemberFromAddr(s string) (string, bool) {
	id, ok := strings.CutPrefix(s, memberPrefix)
	if !ok || !ValidName(id) {
		return "", false
	}
	return id, true
}

// IsLeadActor reports whether actor represents the legacy lead or a named
// participant ("lead:<id>").
func IsLeadActor(actor string) bool {
	if actor == AddrLead {
		return true
	}
	_, ok := MemberFromAddr(actor)
	return ok
}
