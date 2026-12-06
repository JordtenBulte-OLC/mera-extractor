// internal/api/inflight.go
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime/debug"
	"sync"
	"time"
)

// extractFlights collapses identical /extract requests that are in flight at
// the same time: the second job points at the first one's run instead of
// starting its own clone and mx pipeline. Jobs (jobs.go) are handles onto
// flights; a flight's waiters are the live jobs pointing at it.
//
// ▶ Why: a caller that times out and retries while the first attempt is
// still running doubles the load on the exact resource that made it slow.
// On 2026-10-30 four overlapping attempts for the same commit pair all split
// one ~90 KB/s Team Server link, and every one of them hit the 5-minute wall.
// Real reviews rarely ask for the same pair twice at once. Testing and retry
// loops do.
//
// The zero value is ready to use.
type extractFlights struct {
	mu sync.Mutex
	m  map[string]*extractFlight
}

// extractFlight is one shared run. out is written once, before done closes,
// and only read after it.
type extractFlight struct {
	leaderRID  string
	now        func() time.Time // the Server's clock, so job expiry can be tested
	stages     *stageTimer
	started    time.Time
	done       chan struct{}
	out        extractOutcome
	finishedAt time.Time // written once, before done closes

	waiters int // guarded by extractFlights.mu
	cancel  context.CancelFunc
}

// extractOutcome is a finished run as data rather than as bytes on one
// ResponseWriter, so that every caller sharing it can write its own copy.
type extractOutcome struct {
	status int   // HTTP status when err != nil
	err    error // nil means success
	resp   extractResponse
	// naive is set instead of resp by the units/modules escape hatch, whose
	// response has the pre-Stage-8 shape.
	naive  *legacyExtractResponse
	fields []any // key/value pairs for the run's "extract done" log line
}

// errAtCapacity: starting another run would exceed MERA_MAX_JOBS.
var errAtCapacity = errors.New("too many extractions running")

// extractKey identifies requests that may share one run.
//
// ▶ Why the credentials are part of the key: the result is only proof that
// the CALLER'S credentials can read the repo if the caller's credentials
// fetched it. Keying on repo+SHAs alone would let a request with a wrong or
// missing PAT ride along on someone else's clone and receive the model.
// Hashed, so the key never holds the PAT in plain text.
func extractKey(req extractRequest) string {
	h := sha256.New()
	for _, part := range []string{req.RepoURL, req.Username, req.Pat, req.BaseSha, req.HeadSha} {
		h.Write([]byte(part))
		h.Write([]byte{0}) // separator: ("ab","c") and ("a","bc") must differ
	}
	return hex.EncodeToString(h.Sum(nil))
}

// join registers a waiter on the run for key, starting fn if no run is in
// flight, and reports whether it found one already going. Every join must be
// matched by exactly one leave, or by the run finishing.
//
// max caps how many runs may be in flight at once (0 = no cap). Joining a
// run that is already going is always allowed: it costs nothing. Only
// starting a new one can fail, with errAtCapacity.
//
// The run's context is NOT any one request's context. It is cancelled only
// when every waiter has left (see leave).
//
// ▶ Why: since stage 9 Phase 3 the POST that starts a run returns at once
// with 202, so no request context lives as long as the run. Before that the
// rule was "cancelled when the last waiting HTTP caller hangs up"; it is now
// "cancelled when the last job pointing at it is abandoned" (jobs.go).
func (fs *extractFlights) join(rid, key string, max int, now func() time.Time, fn func(ctx context.Context, stages *stageTimer) extractOutcome) (fl *extractFlight, joined bool, err error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.m == nil {
		fs.m = map[string]*extractFlight{}
	}
	fl, joined = fs.m[key]
	if !joined {
		if max > 0 && len(fs.m) >= max {
			return nil, false, errAtCapacity
		}
		runCtx, cancel := context.WithCancel(context.Background())
		fl = &extractFlight{leaderRID: rid, now: now, stages: &stageTimer{}, started: now(),
			done: make(chan struct{}), cancel: cancel}
		fs.m[key] = fl
		go fs.run(runCtx, key, fl, fn)
	}
	fl.waiters++
	return fl, joined, nil
}

// running is how many runs are in flight now.
func (fs *extractFlights) running() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return len(fs.m)
}

// leave removes one waiter from fl. When the last one leaves a run that has
// not finished, the run is cancelled: that stops the git and mx subprocesses
// nobody is waiting for any more.
func (fs *extractFlights) leave(key string, fl *extractFlight) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fl.waiters--
	if fl.waiters > 0 {
		return
	}
	select {
	case <-fl.done:
		return
	default:
	}
	// Unregister now, not when the run winds down: a request arriving in
	// between must start a fresh run, not join a cancelled one. It also
	// frees the run's MERA_MAX_JOBS slot at once.
	fs.forgetLocked(key, fl)
	fl.cancel()
}

func (fs *extractFlights) run(ctx context.Context, key string, fl *extractFlight, fn func(context.Context, *stageTimer) extractOutcome) {
	defer close(fl.done)
	defer fl.cancel()
	// Logged here, once per run, before done closes: no request is waiting
	// to carry these facts on its "←" line any more. Deferred after cancel so
	// it runs before it (ctx.Err() then means "abandoned", not "finished").
	// Declared before the recover below, so it runs after it and a panicked
	// run is logged too.
	defer func() {
		fl.finishedAt = fl.now()
		logRunDone(ctx, fl)
	}()
	defer func() {
		fs.mu.Lock()
		fs.forgetLocked(key, fl)
		fs.mu.Unlock()
	}()
	// ▶ Why recover here: this goroutine is not a handler, so net/http's
	// per-request recovery does not cover it. A panic in any extraction step
	// would otherwise kill the whole server and every other request in it.
	defer func() {
		if p := recover(); p != nil {
			log.Printf("http rid=%s PANIC in shared extract run: %v\n%s", fl.leaderRID, p, debug.Stack())
			fl.out = extractOutcome{status: http.StatusInternalServerError, err: fmt.Errorf("panic: %v", p)}
		}
	}()
	fl.out = fn(ctx, fl.stages)
}

// logRunDone writes the line the old synchronous "←" carried: outcome,
// duration, stages, and the run's own fields (path, changeUnits, …), plus
// the error on a line of its own, as respondError used to log it.
func logRunDone(ctx context.Context, fl *extractFlight) {
	out := fl.out
	status := http.StatusOK
	if out.err != nil {
		status = out.status
	}
	line := fmt.Sprintf("http rid=%s extract done status=%d dur=%s",
		fl.leaderRID, status, fl.finishedAt.Sub(fl.started).Round(time.Millisecond))
	for i := 0; i+1 < len(out.fields); i += 2 {
		line += fmt.Sprintf(" %v=%s", out.fields[i], logValue(out.fields[i+1]))
	}
	line += " stages=" + logValue(fl.stages.String())
	if ctx.Err() != nil {
		line += " cancelled=abandoned" // every job on it stopped polling
	}
	log.Print(line)
	if out.err != nil {
		// Unquoted, on its own line, exactly as respondError logged it when
		// the call was synchronous: the error is the reader's first clue and
		// %q-escaping mangles the quotes describeMxRoot and mx stderr carry.
		log.Printf("http rid=%s extract error: %d: %v", fl.leaderRID, status, out.err)
	}
}

// forgetLocked removes fl from the map, but only if it is still the flight
// registered under key. A newer run may have taken the slot after fl was
// abandoned.
func (fs *extractFlights) forgetLocked(key string, fl *extractFlight) {
	if fs.m[key] == fl {
		delete(fs.m, key)
	}
}
