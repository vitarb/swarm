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

// cookieUI carries a scoped, revocable browser dashboard session token.
// It is never the cluster master token and never grants admin write routes.
const cookieUI = "swarm_ui"

type authPolicy int

const (
	policyPublic authPolicy = iota
	policyAdminOnly
	policyUIOrAdmin
	policyUIOrNodeOrAdmin
	policyUIOrAttemptOrAdmin
	policyNodeOrAdmin
	policyAttemptOrAdmin
	policyBinary
	policyTicketOnly
)

type principalKind int

const (
	principalAdmin principalKind = iota
	principalUI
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

func forwardedHost(r *http.Request) string {
	if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
		first, _, _ := strings.Cut(xfh, ",")
		return strings.TrimSpace(first)
	}
	for _, fwd := range r.Header.Values("Forwarded") {
		for _, elem := range strings.Split(fwd, ",") {
			for _, param := range strings.Split(elem, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "host") {
					return strings.Trim(strings.TrimSpace(v), `"`)
				}
			}
		}
	}
	return ""
}

func originMatchesRequest(origin string, r *http.Request) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if isProxied(r) {
		if fh := forwardedHost(r); fh != "" && strings.EqualFold(u.Host, fh) {
			return true
		}
	}
	return false
}

// checkBrowserOrigin validates Origin and Fetch Metadata headers to block
// cross-origin and same-site cross-port/subdomain CSRF on cookie-authenticated
// and unauthenticated loopback requests.
func checkBrowserOrigin(r *http.Request, requireSameOriginOnMutation bool) *api.Error {
	origin := r.Header.Get("Origin")
	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	sfm := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")))
	mutating := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions

	if origin != "" && !originMatchesRequest(origin, r) {
		return apiErr(api.CodeForbidden, "cross-site request refused: origin %q is not this server %q", origin, r.Host)
	}
	if sfs != "" {
		if mutating {
			if sfs != "same-origin" {
				return apiErr(api.CodeForbidden, "cross-site mutation refused: Sec-Fetch-Site %q", sfs)
			}
		} else if sfs == "cross-site" && sfm != "navigate" {
			return apiErr(api.CodeForbidden, "cross-site request refused: Sec-Fetch-Site %q", sfs)
		}
	}
	if mutating && requireSameOriginOnMutation && origin == "" && sfs != "same-origin" {
		return apiErr(api.CodeForbidden, "cross-site mutation refused: missing same-origin header")
	}
	return nil
}

// withAuth authenticates the request and enforces policy before running h.
func (s *Server) withAuth(policy authPolicy, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.authenticate(r, policy)
		if err != nil {
			s.clearStaleUICookie(w, r, err)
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

func (s *Server) clearStaleUICookie(w http.ResponseWriter, r *http.Request, err *api.Error) {
	if err == nil || err.Code != api.CodeUnauthorized {
		return
	}
	if c, cerr := r.Cookie(cookieUI); cerr == nil && c.Value != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     cookieUI,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			Secure:   isHTTPS(r),
			SameSite: http.SameSiteStrictMode,
		})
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
	if c, err := r.Cookie(cookieUI); err == nil && c.Value != "" {
		if s.auth == nil || !s.auth.validUISession(c.Value) {
			return authPrincipal{}, apiErr(api.CodeUnauthorized, "dashboard session expired or invalid: open the dashboard again with `swarm ui`")
		}
		if oerr := checkBrowserOrigin(r, true); oerr != nil {
			return authPrincipal{}, oerr
		}
		if !isProxied(r) && !s.ownHost(r) {
			return authPrincipal{}, apiErr(api.CodeForbidden, "cross-site request refused: host %q does not name this machine", r.Host)
		}
		return authPrincipal{kind: principalUI}, nil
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
	if oerr := checkBrowserOrigin(r, false); oerr != nil {
		return authPrincipal{}, oerr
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
	case policyUIOrAdmin:
		if (p.kind != principalAdmin && p.kind != principalUI) || caller(r).Attempt != "" {
			return apiErr(api.CodeForbidden, "this route requires dashboard or operator credentials")
		}
		return nil
	case policyUIOrNodeOrAdmin:
		if p.kind == principalTicket {
			return apiErr(api.CodeForbidden, "join ticket cannot access this route")
		}
		if p.kind == principalUI {
			if caller(r).Attempt != "" {
				return apiErr(api.CodeForbidden, "a dashboard session cannot impersonate an attempt")
			}
			return nil
		}
		if p.kind == principalNode {
			if a := caller(r).Attempt; a != "" {
				return s.eng.CheckAttemptNode(a, p.node, true)
			}
		}
		return nil
	case policyUIOrAttemptOrAdmin:
		if p.kind == principalAdmin {
			return nil
		}
		if p.kind == principalUI {
			if caller(r).Attempt != "" {
				return apiErr(api.CodeForbidden, "a dashboard session cannot impersonate an attempt")
			}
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
	case policyBinary:
		if p.kind == principalUI {
			return apiErr(api.CodeForbidden, "a dashboard session cannot download server binaries")
		}
		return nil
	case policyNodeOrAdmin:
		if p.kind == principalTicket || p.kind == principalUI {
			return apiErr(api.CodeForbidden, "credential cannot access this route")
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
		return apiErr(api.CodeForbidden, "credential cannot access this route")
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

// root is the dashboard's address. A local browser is served directly when
// loopback auth is enabled; for authenticated or remote access, `swarm ui`
// mints a short-lived single-use ticket (`/?ticket=swu_...`), which the server
// exchanges for a scoped UI session cookie and redirects to a clean URL.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if caller(r).Attempt != "" {
		s.fail(w, r, apiErr(api.CodeForbidden, "an agent cannot open the dashboard"))
		return
	}
	if t := r.URL.Query().Get("ticket"); t != "" {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if s.auth == nil {
			s.fail(w, r, apiErr(api.CodeUnauthorized, "dashboard sign-in tickets are unavailable"))
			return
		}
		sess, ok, err := s.auth.redeemUITicket(t)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if !ok {
			s.fail(w, r, apiErr(api.CodeUnauthorized, "invalid, expired, or already-used dashboard ticket; run `swarm ui` for a new link"))
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     cookieUI,
			Value:    sess,
			Path:     "/",
			HttpOnly: true,
			Secure:   isHTTPS(r),
			SameSite: http.SameSiteStrictMode,
		})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	p, err := s.authenticate(r, policyUIOrAdmin)
	if err != nil {
		s.clearStaleUICookie(w, r, err)
		if err.Code == api.CodeUnauthorized && wantsHTML(r) {
			writeUnauthorizedHTML(w, err.Message)
			return
		}
		s.fail(w, r, err)
		return
	}
	if err := s.authorizePolicy(r, p, policyUIOrAdmin); err != nil {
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

func wantsHTML(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

func writeUnauthorizedHTML(w http.ResponseWriter, msg string) {
	hd := w.Header()
	hd.Set("Content-Type", "text/html; charset=utf-8")
	hd.Set("Cache-Control", "no-store")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(http.StatusUnauthorized)
	io.WriteString(w, "<!doctype html><meta charset=\"utf-8\"><title>swarm — sign in required</title>"+
		"<style>body{font:15px/1.5 system-ui,sans-serif;background:#111;color:#e5e5e5;max-width:560px;margin:10vh auto;padding:0 20px}code{background:#222;padding:2px 6px;border-radius:4px}</style>"+
		"<h1>Dashboard authentication required</h1><p>"+html.EscapeString(msg)+"</p>"+
		"<p>Run <code>swarm ui</code> from an authorized terminal to open a fresh dashboard session.</p>\n")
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
