package httpapi

import (
	"context"
	"crypto/subtle"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// cookieToken carries the token for the dashboard on another machine, whose
// browser cannot give an Authorization header.
const cookieToken = "swarm_token"

type authPolicy int

const (
	policyPublic authPolicy = iota
	policyAdminOnly
	policyNodeOrAdmin
	policyAttemptOrAdmin
	policyBinary
	policyTicketOnly
)

type principalKind int

const (
	principalAdmin principalKind = iota
	principalNode
	principalTicket
)

type authPrincipal struct {
	kind      principalKind
	node      model.NodeID
	tokenHash string
}

type principalCtxKey struct{}

func principalOf(r *http.Request) authPrincipal {
	if p, ok := r.Context().Value(principalCtxKey{}).(authPrincipal); ok {
		return p
	}
	return authPrincipal{kind: principalAdmin}
}

// isProxied reports whether the request carries standard reverse-proxy headers
// (RFC 7239 Forwarded or any X-Forwarded-* header). A proxied call arriving
// over loopback (e.g. Caddy, Nginx, Tailscale Serve) must never bypass
// bearer/cookie authentication.
func isProxied(r *http.Request) bool {
	if len(r.Header.Values("Forwarded")) > 0 {
		return true
	}
	for k, vals := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-forwarded-") && len(vals) > 0 {
			for _, v := range vals {
				if strings.TrimSpace(v) != "" {
					return true
				}
			}
		}
	}
	return false
}

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	for _, xfp := range r.Header.Values("X-Forwarded-Proto") {
		if first, _, _ := strings.Cut(xfp, ","); strings.EqualFold(strings.Trim(strings.TrimSpace(first), `"`), "https") {
			return true
		}
	}
	for _, fwd := range r.Header.Values("Forwarded") {
		for _, elem := range strings.Split(fwd, ",") {
			for _, param := range strings.Split(elem, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "proto") {
					v = strings.Trim(strings.TrimSpace(v), `"`)
					if strings.EqualFold(v, "https") {
						return true
					}
				}
			}
		}
	}
	return false
}

// withAuth authenticates the request and enforces policy before running h.
func (s *Server) withAuth(policy authPolicy, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.authenticate(r, policy)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if err := s.authorizePolicy(r, p, policy); err != nil {
			s.fail(w, r, err)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), principalCtxKey{}, p))
		h(w, r)
	}
}

// authenticate resolves the caller's principal. Presented credentials are
// evaluated strictly and never fall through to loopback auto-admin (protecting
// ssh -R reverse tunnels and local reverse proxies).
func (s *Server) authenticate(r *http.Request, policy authPolicy) (authPrincipal, *api.Error) {
	if raw := strings.TrimSpace(r.Header.Get("Authorization")); raw != "" && raw != "Bearer" {
		tok, ok := strings.CutPrefix(raw, "Bearer ")
		if !ok {
			return authPrincipal{}, apiErr(api.CodeUnauthorized, "invalid Authorization header")
		}
		if tok = strings.TrimSpace(tok); tok != "" {
			return s.classifyToken(tok, policy)
		}
	}
	if c, err := r.Cookie(cookieToken); err == nil && c.Value != "" {
		return s.classifyToken(c.Value, policy)
	}
	if policy == policyTicketOnly {
		return authPrincipal{}, apiErr(api.CodeUnauthorized, "join requires a valid join ticket")
	}
	if s.requireAuth {
		return authPrincipal{}, apiErr(api.CodeUnauthorized, "this server requires bearer or cookie authentication on all connections: copy the token file `swarm server` created in its state directory")
	}
	if isProxied(r) {
		return authPrincipal{}, apiErr(api.CodeUnauthorized, "proxied requests require a bearer token or session cookie")
	}
	if !s.local(r) {
		return authPrincipal{}, apiErr(api.CodeUnauthorized, "a call from another machine needs the server's token: "+
			"copy the token file `swarm server` created in its state directory to this machine")
	}
	if o := r.Header.Get("Origin"); o != "" {
		if u, err := url.Parse(o); err != nil || !strings.EqualFold(u.Host, r.Host) {
			return authPrincipal{}, apiErr(api.CodeForbidden, "cross-site request refused: origin %q is not this server %q", o, r.Host)
		}
	}
	if !s.ownHost(r) {
		return authPrincipal{}, apiErr(api.CodeForbidden, "cross-site request refused: host %q does not name this machine", r.Host)
	}
	return authPrincipal{kind: principalAdmin}, nil
}

func (s *Server) classifyToken(tok string, policy authPolicy) (authPrincipal, *api.Error) {
	if s.match(tok) {
		return authPrincipal{kind: principalAdmin}, nil
	}
	if s.auth != nil {
		if nodeID, h, ok := s.auth.matchNodeToken(tok); ok {
			return authPrincipal{kind: principalNode, node: nodeID, tokenHash: h}, nil
		}
		if (policy == policyTicketOnly || policy == policyBinary) && s.auth.hasValidTicket(tok) {
			return authPrincipal{kind: principalTicket}, nil
		}
	}
	return authPrincipal{}, apiErr(api.CodeUnauthorized, "invalid or revoked token: copy the token file `swarm server` created in its state directory or re-join this node")
}

func (s *Server) authorizePolicy(r *http.Request, p authPrincipal, policy authPolicy) error {
	switch policy {
	case policyTicketOnly:
		if p.kind != principalTicket {
			return apiErr(api.CodeUnauthorized, "join requires a valid join ticket")
		}
		return nil
	case policyAdminOnly:
		if p.kind != principalAdmin || caller(r).Attempt != "" {
			return apiErr(api.CodeForbidden, "this route requires operator credentials")
		}
		return nil
	case policyBinary:
		return nil
	case policyNodeOrAdmin:
		if p.kind == principalTicket {
			return apiErr(api.CodeForbidden, "join ticket cannot access this route")
		}
		if p.kind == principalNode {
			if a := caller(r).Attempt; a != "" {
				return s.eng.CheckAttemptNode(a, p.node, true)
			}
		}
		return nil
	case policyAttemptOrAdmin:
		if p.kind == principalAdmin {
			return nil
		}
		if p.kind == principalNode {
			a := caller(r).Attempt
			if a == "" {
				return apiErr(api.CodeForbidden, "a node token cannot call this route without an active attempt")
			}
			return s.eng.CheckAttemptNode(a, p.node, true)
		}
		return apiErr(api.CodeForbidden, "join ticket cannot access this route")
	}
	return nil
}

// fromLoopback reports whether the connection's peer is on this machine.
func fromLoopback(r *http.Request) bool {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && ap.Addr().Unmap().IsLoopback()
}

// ownHost reports whether the Host header names this machine: a loopback
// name or address, the address the connection reached, or the host name.
// A page that rebinds its own DNS name to 127.0.0.1 fails it.
func (s *Server) ownHost(r *http.Request) bool {
	name := r.Host
	if h, _, err := net.SplitHostPort(name); err == nil {
		name = h
	}
	name = strings.Trim(name, "[]")
	if strings.EqualFold(name, "localhost") {
		return true
	}
	if ip, err := netip.ParseAddr(name); err == nil {
		if ip.Unmap().IsLoopback() {
			return true
		}
		if la, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
			if ap, err := netip.ParseAddrPort(la.String()); err == nil && ap.Addr().Unmap() == ip.Unmap() {
				return true
			}
		}
		return false
	}
	host, err := os.Hostname()
	return err == nil && strings.EqualFold(name, host)
}

// match compares a presented cluster master token. With no token configured,
// nothing matches and only local calls are possible.
func (s *Server) match(token string) bool {
	return s.token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) == 1
}

// root is the dashboard's address. A local browser is served directly; for
// another machine `swarm ui` opens /?token=…, which sets the cookie and
// redirects to a clean URL.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if caller(r).Attempt != "" {
		s.fail(w, r, apiErr(api.CodeForbidden, "an agent cannot open the dashboard"))
		return
	}
	if t := r.URL.Query().Get("token"); t != "" {
		if !s.match(t) {
			s.fail(w, r, apiErr(api.CodeUnauthorized, "wrong token"))
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     cookieToken,
			Value:    t,
			Path:     "/",
			HttpOnly: true,
			Secure:   isHTTPS(r),
			SameSite: http.SameSiteStrictMode,
		})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	p, err := s.authenticate(r, policyAdminOnly)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.authorizePolicy(r, p, policyAdminOnly); err != nil {
		s.fail(w, r, err)
		return
	}
	if ui := s.ui.Load(); ui != nil {
		(*ui).ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, "<!doctype html><title>swarm</title><p>swarm server "+html.EscapeString(s.version)+" (no dashboard in this process).</p>\n")
}

// SetUI gives the server its dashboard: h serves GET / and everything under
// /ui/, behind the same access rule as the API. The dashboard is an
// interface like the CLI, built on the API, so it is handed in rather than
// imported.
func (s *Server) SetUI(h http.Handler) { s.ui.Store(&h) }

// ReloadPolicy triggers a validated server policy reload (used by SIGHUP).
func (s *Server) ReloadPolicy() (api.ConfigReloadResponse, error) {
	return s.eng.ReloadPolicy()
}

// uiRoute serves the dashboard's own paths.
func (s *Server) uiRoute(w http.ResponseWriter, r *http.Request) {
	if ui := s.ui.Load(); ui != nil {
		(*ui).ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}
