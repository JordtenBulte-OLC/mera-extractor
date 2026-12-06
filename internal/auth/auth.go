// internal/auth/auth.go
//
// Package auth decides which scopes a request carries. It knows nothing about
// routes: internal/api maps scopes onto endpoints (requireScope), this package
// only answers "who is this, and what may they do".
//
// Two bearer keys, not one (MERA-stage9.md Phase 2):
//
//	MERA_API_KEY   → ScopeExtract: POST /extract, the full GET /health
//	MERA_ADMIN_KEY → ScopeAdmin:   everything under /admin/, the full GET /health
//
// ▶ Why two: every reviewer action in MERA uses the service key, so it travels
// more and is likelier to leak. Leaking it should allow extractions, not
// deleting Mendix versions. The split maps one-to-one onto the two Entra app
// roles of Phase 7, where an entraJWT Authenticator joins StaticKeys behind
// the same interface.
package auth

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// Scope is one permission a request can carry.
type Scope int

const (
	ScopeExtract Scope = iota + 1 // zero is deliberately not a valid scope
	ScopeAdmin
)

func (s Scope) String() string {
	switch s {
	case ScopeExtract:
		return "extract"
	case ScopeAdmin:
		return "admin"
	}
	return "scope(" + strconv.Itoa(int(s)) + ")"
}

// Has reports whether scopes contains want.
func Has(scopes []Scope, want Scope) bool { return slices.Contains(scopes, want) }

// The two ways authentication fails. The api layer maps both to 401 and logs
// them as auth=missing and auth=invalid. Their text never names a key or says
// which key was expected.
var (
	// ErrNoCredentials: the request has no Authorization header at all.
	ErrNoCredentials = errors.New("no credentials")
	// ErrInvalidCredentials: a header was sent but is not a known bearer key,
	// including a non-Bearer scheme and "Bearer " with nothing after it.
	ErrInvalidCredentials = errors.New("invalid credentials")
)

// Authenticator returns the scopes a request carries, or ErrNoCredentials /
// ErrInvalidCredentials.
type Authenticator interface {
	Authenticate(r *http.Request) (scopes []Scope, err error)
}

// MinKeyBytes is the shortest key accepted. `openssl rand -base64 48` gives 64.
const MinKeyBytes = 32

// StaticKeys checks the bearer token against the two configured keys.
type StaticKeys struct {
	extract, admin []byte
}

// NewStaticKeys validates and wraps the two keys.
//
// ▶ Why identical keys are refused: the admin key would then also be the
// service key that every MERA reviewer action sends. The split would exist
// on paper only.
func NewStaticKeys(extract, admin []byte) (*StaticKeys, error) {
	if len(extract) < MinKeyBytes {
		return nil, fmt.Errorf("MERA_API_KEY is %d bytes, need at least %d", len(extract), MinKeyBytes)
	}
	if len(admin) < MinKeyBytes {
		return nil, fmt.Errorf("MERA_ADMIN_KEY is %d bytes, need at least %d", len(admin), MinKeyBytes)
	}
	if subtle.ConstantTimeCompare(extract, admin) == 1 {
		return nil, errors.New("MERA_API_KEY and MERA_ADMIN_KEY are identical; the admin key must be a separate secret")
	}
	return &StaticKeys{extract: extract, admin: admin}, nil
}

func (k *StaticKeys) Authenticate(r *http.Request) ([]Scope, error) {
	token, err := bearerToken(r)
	if err != nil {
		return nil, err
	}
	// Both keys are compared every time, without short-circuiting, so the
	// response time does not tell a caller which key it came close to.
	isExtract := keyEqual(token, k.extract)
	isAdmin := keyEqual(token, k.admin)
	switch {
	case isExtract:
		return []Scope{ScopeExtract}, nil
	case isAdmin:
		return []Scope{ScopeAdmin}, nil
	}
	return nil, ErrInvalidCredentials
}

// keyEqual is a constant-time compare, length checked first.
//
// ▶ Why not ==: == returns sooner the earlier the bytes differ, which leaks
// the key one byte at a time to anyone who can time the response. The length
// check leaks only the length, which is not secret (MinKeyBytes and the
// openssl recipe give it away anyway).
func keyEqual(got, want []byte) bool {
	if len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// bearerToken extracts the token from "Authorization: Bearer <token>". The
// scheme is case-insensitive (RFC 7235 §2.1); the token is taken verbatim.
func bearerToken(r *http.Request) ([]byte, error) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return nil, ErrNoCredentials
	}
	scheme, token, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return nil, ErrInvalidCredentials
	}
	return []byte(token), nil
}

// disabled grants every scope to every request. Only MERA_AUTH_DISABLED=true
// produces it.
type disabled struct{}

func (disabled) Authenticate(*http.Request) ([]Scope, error) {
	return []Scope{ScopeExtract, ScopeAdmin}, nil
}

// IsDisabled reports whether a is the MERA_AUTH_DISABLED escape hatch, so the
// access log can say auth=disabled rather than auth=ok.
func IsDisabled(a Authenticator) bool {
	_, ok := a.(disabled)
	return ok
}

// AllowAll returns the authenticator MERA_AUTH_DISABLED=true selects. Exported
// for tests that exercise routes and are not about authentication.
func AllowAll() Authenticator { return disabled{} }
