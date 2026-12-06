// internal/api/adminjobs.go
package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Admin jobs: installs, removals and mxcli changes (MERA-stage9.md Phase 5).
// Not extractions; those are jobs.go. Phase 4 builds the store and its two
// read endpoints; Phase 5 adds the jobs that fill it.
//
// In memory, the last adminJobsKept only. A restart during a job loses it;
// Phase 5's startup sweep removes whatever such a job left on disk.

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

// add records a new queued job and drops the oldest finished ones past
// adminJobsKept. A queued or running job is never dropped: losing track of
// work in progress is worse than a list one entry longer than usual.
func (st *adminJobStore) add(kind, target string, now time.Time) (*adminJob, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	j := &adminJob{ID: "adm_" + hex.EncodeToString(b[:]), Kind: kind, Target: target,
		State: "queued", CreatedAt: now, LogTail: []string{}}

	st.mu.Lock()
	defer st.mu.Unlock()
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
