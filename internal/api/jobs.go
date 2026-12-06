// internal/api/jobs.go
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Async /extract (MERA-stage9.md Phase 3).
//
//	POST /extract          → 202 {jobId, requestId, state:"running", statusUrl}
//	GET  /extract/{jobId}  → 200 {state:"running", stage, elapsedMs}
//	                       → 200 {state:"succeeded", result: <the old 200 body>}
//	                       → 200 {state:"failed", status: <the old status>, error: {error}}
//	                       → 404 unknown, expired or abandoned
//
// ▶ Why async: Cloudflare closes a proxied request that has not received
// response headers within 100 s (524), on the Free plan without exception,
// and a real extraction over a slow Team Server link takes longer. Azure
// Container Apps ingress has a similar cap, so Phase 7 needs this too.
//
// ▶ Why a failed job is a 200 poll: the poll itself worked. The status the
// synchronous call would have answered with rides inside, so MERA's existing
// error handling keeps its meaning, and a 5xx on the poll stays reserved for
// "the poll endpoint itself broke".
//
// A job is a random handle onto one flight (inflight.go). Two identical POSTs
// get two job IDs and share one run, so the dedupe and the "credentials are
// part of the key" rule carry over unchanged. Jobs live in memory: a restart
// loses them, and MERA treats a 404 on a job it knows as "restarted, retry".

// Defaults, overridable through Server fields (MERA_JOB_* in main).
const (
	DefaultJobAbandonAfter = 5 * time.Minute
	DefaultJobTTL          = 30 * time.Minute
	DefaultMaxJobs         = 2

	// retryAfterSeconds goes on a 429. A run takes tens of seconds to
	// minutes; asking again sooner than this only adds load.
	retryAfterSeconds = 30
)

type extractJobs struct {
	mu        sync.Mutex
	m         map[string]*extractJob
	sweepOnce sync.Once
}

type extractJob struct {
	id        string
	requestID string
	key       string
	fl        *extractFlight
	created   time.Time
	lastPoll  time.Time // guarded by extractJobs.mu
}

func (s *Server) abandonAfter() time.Duration {
	if s.JobAbandonAfter > 0 {
		return s.JobAbandonAfter
	}
	return DefaultJobAbandonAfter
}

func (s *Server) jobTTL() time.Duration {
	if s.JobTTL > 0 {
		return s.JobTTL
	}
	return DefaultJobTTL
}

func (s *Server) maxJobs() int {
	if s.MaxJobs > 0 {
		return s.MaxJobs
	}
	return DefaultMaxJobs
}

func (s *Server) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

// newJobID is 128 bits from crypto/rand. The ID is the only thing that
// unlocks a result, so guessing one must not be feasible, and there is no
// fallback to anything weaker: no randomness, no job.
func newJobID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "ex_" + hex.EncodeToString(b[:]), nil
}

// shortJobID is what logs carry: the prefix and 8 hex characters (32 bits),
// enough to correlate log lines, nowhere near enough to poll with.
func shortJobID(id string) string {
	return truncateNoEllipsis(id, len("ex_")+8)
}

func truncateNoEllipsis(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

type extractAccepted struct {
	JobID     string `json:"jobId"`
	RequestID string `json:"requestId"`
	State     string `json:"state"`
	StatusURL string `json:"statusUrl"`
}

type jobStatus struct {
	JobID     string            `json:"jobId"`
	State     string            `json:"state"` // running | succeeded | failed
	Stage     string            `json:"stage,omitempty"`
	ElapsedMs *int64            `json:"elapsedMs,omitempty"`
	Result    json.RawMessage   `json:"result,omitempty"`
	Status    int               `json:"status,omitempty"`
	Error     map[string]string `json:"error,omitempty"`
}

// handleExtract validates the request, starts (or joins) a run and answers
// 202 at once. Validation errors are still answered synchronously.
func (s *Server) handleExtract(w http.ResponseWriter, r *http.Request) {
	var req extractRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, r, http.StatusBadRequest, err)
		return
	}
	annotateExtractRequest(r, req)
	if req.BaseSha == "" || req.HeadSha == "" {
		respondExtractError(w, r, req, http.StatusBadRequest, errors.New("baseSha and headSha are both required"))
		return
	}

	id, err := newJobID()
	if err != nil {
		respondError(w, r, http.StatusInternalServerError, fmt.Errorf("job id: %w", err))
		return
	}

	d := s.Deps.withDefaults()
	rid := requestRID(r)
	key := extractKey(req)
	// r is captured for its rid only (warning log lines). The run outlives
	// this request: the 202 goes out long before it finishes.
	run := func(ctx context.Context, stages *stageTimer) extractOutcome {
		return s.extractDiff(ctx, r, d, req, stages)
	}
	if len(req.Units) > 0 || len(req.Modules) > 0 {
		// The escape hatch is never shared: it is a manual debugging path
		// and its response shape differs. A unique key gives it a flight of
		// its own, which still counts against MERA_MAX_JOBS.
		key = "naive:" + id
		run = func(ctx context.Context, stages *stageTimer) extractOutcome {
			return s.extractNaive(ctx, r, d, req, stages)
		}
	}

	fl, joined, err := s.inflight.join(rid, key, s.maxJobs(), s.now, run)
	if errors.Is(err, errAtCapacity) {
		// ▶ Why a cap: a 202 costs the caller nothing, so unlike the old
		// synchronous call nothing throttles a retry loop, and each run is
		// a clone plus several .NET processes on a 4 GB machine.
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
		annotate(r, "running", s.inflight.running())
		respondExtractError(w, r, req, http.StatusTooManyRequests,
			fmt.Errorf("%d extractions already running; retry later", s.maxJobs()))
		return
	}

	now := s.now()
	job := &extractJob{id: id, requestID: req.RequestID, key: key, fl: fl, created: now, lastPoll: now}
	s.jobs.mu.Lock()
	if s.jobs.m == nil {
		s.jobs.m = map[string]*extractJob{}
	}
	s.jobs.m[id] = job
	s.jobs.mu.Unlock()
	s.startSweeper()

	annotate(r, "job", shortJobID(id))
	if joined {
		// Logged now: until the run ends, this is the only sign that two
		// jobs share one clone.
		log.Printf("http rid=%s extract job %s joined in-flight run rid=%s (running: %s)",
			rid, shortJobID(id), fl.leaderRID, fl.stages.String())
		annotate(r, "joined", fl.leaderRID)
	}

	statusURL := "/extract/" + id
	w.Header().Set("Location", statusURL)
	writeJSON(w, http.StatusAccepted, extractAccepted{
		JobID: id, RequestID: req.RequestID, State: "running", StatusURL: statusURL,
	})
}

// handleExtractPoll answers GET /extract/{jobId}. Each poll keeps the job
// alive for another MERA_JOB_ABANDON_AFTER.
func (s *Server) handleExtractPoll(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("jobId")
	annotate(r, "job", shortJobID(id))
	now := s.now()

	s.jobs.mu.Lock()
	job, ok := s.jobs.m[id]
	if ok && s.expiredLocked(job, now) {
		s.dropLocked(job, "expired on poll")
		ok = false
	}
	if ok {
		job.lastPoll = now
	}
	s.jobs.mu.Unlock()

	if !ok {
		// Unknown, expired or abandoned look the same: none of them says
		// anything a guesser could use.
		respondError(w, r, http.StatusNotFound, errors.New("no such job"))
		return
	}

	select {
	case <-job.fl.done:
	default:
		elapsed := now.Sub(job.created).Milliseconds()
		stage := job.fl.stages.Current()
		if stage == "" {
			stage = "starting"
		}
		annotate(r, "state", "running", "stage", stage)
		markRoutine(r) // a running poll is the bulk of the traffic; see accesslog.go
		writeJSON(w, http.StatusOK, jobStatus{JobID: id, State: "running", Stage: stage, ElapsedMs: &elapsed})
		return
	}

	out := job.fl.out
	if out.err != nil {
		annotate(r, "state", "failed", "jobStatus", out.status)
		writeJSON(w, http.StatusOK, jobStatus{
			JobID: id, State: "failed", Status: out.status,
			Error: map[string]string{"error": publicErrorMessage(out.status,
				fmt.Errorf("requestId=%s: %w", job.requestID, out.err))},
		})
		return
	}

	var body any
	if out.naive != nil {
		body = out.naive
	} else {
		resp := out.resp // a copy; every job gets its own requestId back
		resp.RequestID = job.requestID
		body = resp
	}
	raw, err := json.Marshal(body)
	if err != nil {
		respondError(w, r, http.StatusInternalServerError, fmt.Errorf("encode result: %w", err))
		return
	}
	annotate(r, "state", "succeeded", "resultBytes", len(raw))
	writeJSON(w, http.StatusOK, jobStatus{JobID: id, State: "succeeded", Result: raw})
}

// expiredLocked: a finished job past MERA_JOB_TTL, or a running one that has
// not been polled for MERA_JOB_ABANDON_AFTER. Checked on every poll as well
// as by the sweeper, so the limits hold exactly, not to the sweep interval.
func (s *Server) expiredLocked(job *extractJob, now time.Time) bool {
	select {
	case <-job.fl.done:
		return now.Sub(job.fl.finishedAt) > s.jobTTL()
	default:
		return now.Sub(job.lastPoll) > s.abandonAfter()
	}
}

// dropLocked forgets a job and lets go of its flight. If it was the last job
// on a run still going, leave cancels the run: the new rule that replaced
// "cancelled when the last waiting caller hangs up".
func (s *Server) dropLocked(job *extractJob, why string) {
	delete(s.jobs.m, job.id)
	s.inflight.leave(job.key, job.fl)
	log.Printf("http rid=%s extract job %s dropped: %s", job.fl.leaderRID, shortJobID(job.id), why)
}

// sweepJobs drops every expired job. Runs on a ticker; tests call it with a
// fake clock.
func (s *Server) sweepJobs() {
	now := s.now()
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	for _, job := range s.jobs.m {
		if !s.expiredLocked(job, now) {
			continue
		}
		why := "finished, past MERA_JOB_TTL"
		select {
		case <-job.fl.done:
		default:
			why = "abandoned: no poll for " + s.abandonAfter().String()
		}
		s.dropLocked(job, why)
	}
}

// startSweeper starts the background sweep on the first job. Its lifetime is
// the process's, like the workspace janitor's.
func (s *Server) startSweeper() {
	s.jobs.sweepOnce.Do(func() {
		every := s.abandonAfter() / 5
		every = max(every, time.Second)
		every = min(every, time.Minute)
		go func() {
			t := time.NewTicker(every)
			defer t.Stop()
			for range t.C {
				s.sweepJobs()
			}
		}()
	})
}
