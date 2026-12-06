// internal/api/respond.go
package api

import (
	"encoding/json"
	"log"
	"net/http"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// respondError is the single choke point every error response passes
// through, which is what makes the two rules below hold everywhere rather
// than depending on each call site remembering them:
//
//  1. The real error is always logged server-side, unconditionally, tagged
//     with the request's rid so it pairs up with the access-log lines in
//     accesslog.go (which log metadata only, never the error text) — see
//     MERA-session-status.md for the
//     request that surfaced this: a 500 that produced no server-side trace
//     at all, because nothing in the request path called log.* anywhere.
//  2. For 5xx, the caller gets a generic message instead of err.Error().
//     5xx means our code, our subprocess, or our filesystem — those
//     messages can carry server-side absolute paths (see describeMxRoot)
//     or raw subprocess stderr, neither of which is for the client. 4xx and
//     502 stay verbatim: those are the caller's own input, or an upstream
//     failure already sanitized where it could carry a credential (see
//     gitops.redact) — that detail is meant to be actionable, not hidden.
func respondError(w http.ResponseWriter, r *http.Request, status int, err error) {
	log.Printf("http rid=%s %s %s: %d: %v", requestRID(r), r.Method, logPath(r), status, err)
	writeJSON(w, status, map[string]string{"error": publicErrorMessage(status, err)})
}

// publicErrorMessage is rule 2 above on its own, shared with a failed job's
// poll body (jobs.go), which must say exactly what the synchronous call said.
//
// 503 and 507 are exempt (stage 9 Phase 5): every one is written by this
// service about its own state ("not enough free space on mx …", "this mx
// version was removed …; retry", "admin job queue is full"), carries no
// subprocess output, and is useless masked: the caller needs to know whether
// to free disk or just retry.
func publicErrorMessage(status int, err error) string {
	if status == http.StatusServiceUnavailable || status == http.StatusInsufficientStorage {
		return err.Error()
	}
	if status >= http.StatusInternalServerError {
		return "internal error"
	}
	return err.Error()
}