// internal/api/auth.go
package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	"mera-extractor/internal/auth"
)

// Authentication is applied per route in Routes(), never as one global
// middleware with an allow-list.
//
// ▶ Why per route: /health must stay reachable without a key, and a global
// check with an exemption list is the kind of thing that silently opens a new
// route nobody remembered to add. Here a route without requireScope is
// visibly unprotected in Routes() itself.
//
// Ordering is withAccessLog(mux(requireScope(handler))), so a rejected
// request still gets both access-log lines, now with auth=… on the "←" one.
//
// What the access log records: auth=ok|disabled|none|missing|invalid|forbidden
// and the scope. Never the Authorization header, in any form.

const authScopesKey ctxKey = 1

// requireScope lets a request through only if it carries want.
//
//	no Authorization header       → 401, auth=missing
//	malformed or unknown key      → 401, auth=invalid
//	valid key without that scope  → 403, auth=forbidden
func (s *Server) requireScope(want auth.Scope, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scopes, err := s.authenticator().Authenticate(r)
		if err != nil {
			s.rejectUnauthenticated(w, r, err)
			return
		}
		if !auth.Has(scopes, want) {
			annotate(r, "auth", "forbidden", "scope", want)
			s.annotateCFIP(r)
			// Same body as any 403: nothing that says which key would have worked.
			respondError(w, r, http.StatusForbidden, errors.New("forbidden"))
			return
		}
		annotate(r, "auth", s.okLabel(), "scope", want)
		next(w, r.WithContext(withScopes(r, scopes)))
	})
}

// optionalAuth is for GET /health only. Without an Authorization header the
// request goes through with no scopes and the handler answers with the
// status alone. With a header, the header must be valid: a bad key gets 401
// like anywhere else.
//
// ▶ Why a bad key is not quietly served the short answer: the caller that
// sends a key is MERA, and a key MERA got wrong should fail where it is
// cheapest to see, on the first health check, not as a puzzling short /health
// followed by 401s on every /extract.
func (s *Server) optionalAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scopes, err := s.authenticator().Authenticate(r)
		switch {
		case errors.Is(err, auth.ErrNoCredentials):
			annotate(r, "auth", "none")
			next(w, r)
		case err != nil:
			s.rejectUnauthenticated(w, r, err)
		default:
			annotate(r, "auth", s.okLabel())
			next(w, r.WithContext(withScopes(r, scopes)))
		}
	})
}

func (s *Server) rejectUnauthenticated(w http.ResponseWriter, r *http.Request, err error) {
	reason := "invalid"
	if errors.Is(err, auth.ErrNoCredentials) {
		reason = "missing"
	}
	annotate(r, "auth", reason)
	s.annotateCFIP(r)
	w.Header().Set("WWW-Authenticate", "Bearer")
	respondError(w, r, http.StatusUnauthorized, errors.New("unauthorized"))
}

// authenticator returns s.Auth, or one that rejects everything when it is
// nil. A Server nobody configured auth on fails closed, it does not open up.
// main always sets it (auth.Load); tests set auth.AllowAll() explicitly.
func (s *Server) authenticator() auth.Authenticator {
	if s.Auth == nil {
		return denyAll{}
	}
	return s.Auth
}

// denyAll accepts no key. A request without one is still "no credentials",
// so a keyless /health keeps answering on an unconfigured Server.
type denyAll struct{}

func (denyAll) Authenticate(r *http.Request) ([]auth.Scope, error) {
	if r.Header.Get("Authorization") == "" {
		return nil, auth.ErrNoCredentials
	}
	return nil, auth.ErrInvalidCredentials
}

func (s *Server) okLabel() string {
	if s.Auth != nil && auth.IsDisabled(s.Auth) {
		return "disabled"
	}
	return "ok"
}

// annotateCFIP logs the client IP Cloudflare reports, on 401/403 only, so a
// scan through the tunnel is visible (every request then arrives from the
// cloudflared container's address). Only with TrustCF: without Cloudflare in
// front, CF-Connecting-IP is just a header the caller made up.
func (s *Server) annotateCFIP(r *http.Request) {
	if !s.TrustCF {
		return
	}
	v := strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))
	if v == "" {
		return
	}
	// Parsed, not copied: the value goes into a log line, and an IP is all it
	// is allowed to be.
	if ip := net.ParseIP(v); ip != nil {
		annotate(r, "cfip", ip.String())
	} else {
		annotate(r, "cfip", "invalid")
	}
}

func withScopes(r *http.Request, scopes []auth.Scope) context.Context {
	return context.WithValue(r.Context(), authScopesKey, scopes)
}

// requestScopes returns the scopes optionalAuth or requireScope attached, or
// nil when the request carried no credentials.
func requestScopes(r *http.Request) []auth.Scope {
	sc, _ := r.Context().Value(authScopesKey).([]auth.Scope)
	return sc
}
