// internal/api/adminjobs.go
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"mera-extractor/internal/versions"
)

// Admin jobs: installs, removals and mxcli changes (MERA-stage9.md Phase 5).
// Not extractions; those are jobs.go.
//
// In memory, the last adminJobsKept only. A restart during a job loses it;
// the startup sweep (versions.Sweep) removes whatever such a job left on disk.
//
// One worker runs them one at a time, in the order they were queued.
// ▶ Why: two parallel installs need 3+ GB of scratch and saturate the line a
// running extraction is also using.

const (
	adminJobsKept    = 50
	adminJobLogLines = 200
)

type adminJob struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`   // mx-install | mx-remove | mxcli-install | mxcli-activate
	Target     string     `json:"target"` // e.g. "11.16.0"
	State      string     `json:"state"`  // queued | running | succeeded | failed
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	Error      string     `json:"error,omitempty"`
	LogTail    []string   `json:"logTail"` // last ≤ adminJobLogLines lines of the job's output
}

type adminJobStore struct {
	mu   sync.Mutex
	jobs []*adminJob // oldest first
}

var errJobConflict = errors.New("a job for this target is already queued or running")

// addUnlessActive records a new queued job and drops the oldest finished ones
// past adminJobsKept. A queued or running job is never dropped: losing track
// of work in progress is worse than a list one entry longer than usual.
//
// It is refused with errJobConflict when a queued or running job has one of
// conflictKinds and the same target. The check and
// the add are one step, so two identical POSTs cannot both get through.
func (st *adminJobStore) addUnlessActive(kind, target string, now time.Time, conflictKinds []string) (*adminJob, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	j := &adminJob{ID: "adm_" + hex.EncodeToString(b[:]), Kind: kind, Target: target,
		State: "queued", CreatedAt: now, LogTail: []string{}}

	st.mu.Lock()
	defer st.mu.Unlock()
	for _, o := range st.jobs {
		if o.Target == target && (o.State == "queued" || o.State == "running") {
			for _, k := range conflictKinds {
				if o.Kind == k {
					return nil, errJobConflict
				}
			}
		}
	}
	st.jobs = append(st.jobs, j)
	for over := len(st.jobs) - adminJobsKept; over > 0; over-- {
		i := st.oldestFinishedLocked()
		if i < 0 {
			break
		}
		st.jobs = append(st.jobs[:i], st.jobs[i+1:]...)
	}
	return j, nil
}

func (st *adminJobStore) oldestFinishedLocked() int {
	for i, j := range st.jobs {
		if j.State == "succeeded" || j.State == "failed" {
			return i
		}
	}
	return -1
}

// list returns copies, newest first.
func (st *adminJobStore) list() []adminJob {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]adminJob, 0, len(st.jobs))
	for i := len(st.jobs) - 1; i >= 0; i-- {
		out = append(out, st.jobs[i].copyLocked())
	}
	return out
}

func (st *adminJobStore) get(id string) (adminJob, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, j := range st.jobs {
		if j.ID == id {
			return j.copyLocked(), true
		}
	}
	return adminJob{}, false
}

func (st *adminJobStore) running() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	for _, j := range st.jobs {
		if j.State == "running" {
			n++
		}
	}
	return n
}

// update changes a job under the store's lock.
func (st *adminJobStore) update(j *adminJob, fn func(*adminJob)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	fn(j)
}

func (st *adminJobStore) appendLog(j *adminJob, line string) {
	st.update(j, func(j *adminJob) {
		j.LogTail = append(j.LogTail, line)
		if over := len(j.LogTail) - adminJobLogLines; over > 0 {
			j.LogTail = append(j.LogTail[:0:0], j.LogTail[over:]...)
		}
	})
}

// adminWork is what a job does. Lines passed to logf go to the job's log tail
// and to the main log.
type adminWork func(ctx context.Context, logf versions.Logf) error

type queuedAdmin struct {
	job  *adminJob
	work adminWork
}

const adminQueueSize = 64

// enqueueAdmin records a job and hands it to the single worker, starting the
// worker on first use. conflictKinds: see addUnlessActive.
func (s *Server) enqueueAdmin(kind, target string, conflictKinds []string, work adminWork) (*adminJob, error) {
	s.adminOnce.Do(func() {
		s.adminQueue = make(chan queuedAdmin, adminQueueSize)
		go s.adminWorker()
	})
	j, err := s.adminJobs.addUnlessActive(kind, target, s.now(), conflictKinds)
	if err != nil {
		return nil, err
	}
	select {
	case s.adminQueue <- queuedAdmin{j, work}:
	default:
		s.adminJobs.update(j, func(j *adminJob) {
			now := s.now()
			j.State, j.Error, j.FinishedAt = "failed", "admin job queue is full", &now
		})
		return nil, fmt.Errorf("admin job queue is full (%d)", adminQueueSize)
	}
	log.Printf("admin job=%s %s %s queued", j.ID, kind, target)
	return j, nil
}

func (s *Server) adminWorker() {
	for q := range s.adminQueue {
		s.runAdmin(q)
	}
}

func (s *Server) runAdmin(q queuedAdmin) {
	j := q.job
	start := s.now()
	s.adminJobs.update(j, func(j *adminJob) { j.State, j.StartedAt = "running", &start })
	log.Printf("admin job=%s %s %s started", j.ID, j.Kind, j.Target)
	logf := func(line string) {
		s.adminJobs.appendLog(j, line)
		log.Printf("admin job=%s | %s", j.ID, line)
	}
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
			}
		}()
		return q.work(context.Background(), logf)
	}()
	end := s.now()
	state := "succeeded"
	if err != nil {
		state = "failed"
	}
	s.adminJobs.update(j, func(j *adminJob) {
		j.State, j.FinishedAt = state, &end
		if err != nil {
			j.Error = err.Error()
		}
	})
	log.Printf("admin job=%s %s %s %s dur=%s", j.ID, j.Kind, j.Target, state, end.Sub(start).Round(time.Millisecond))
	if err != nil {
		log.Printf("admin job=%s error: %v", j.ID, err)
	}
}

// copyLocked is a snapshot safe to encode after the lock is released.
func (j *adminJob) copyLocked() adminJob {
	c := *j
	c.LogTail = append([]string{}, j.LogTail...)
	return c
}

func (s *Server) handleAdminJobs(w http.ResponseWriter, r *http.Request) {
	jobs := s.adminJobs.list()
	annotate(r, "jobs", len(jobs))
	writeJSON(w, http.StatusOK, jobs)
}

func (s *Server) handleAdminJob(w http.ResponseWriter, r *http.Request) {
	j, ok := s.adminJobs.get(r.PathValue("id"))
	if !ok {
		respondError(w, r, http.StatusNotFound, errors.New("no such job"))
		return
	}
	annotate(r, "job", j.ID, "state", j.State)
	writeJSON(w, http.StatusOK, j)
}
