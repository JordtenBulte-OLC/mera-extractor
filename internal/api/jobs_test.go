// internal/api/jobs_test.go
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"mera-extractor/internal/gitops"
	"mera-extractor/internal/mx"
)

// --- helpers ---------------------------------------------------------------

// startJob POSTs /extract through the full handler (access log, auth, mux)
// and returns the response and, on a 202, the job ID.
func startJob(t *testing.T, srv *Server, body string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/extract", strings.NewReader(body))
	w := httptest.NewRecorder()
	srv.Routes().ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		return w, ""
	}
	var acc extractAccepted
	if err := json.Unmarshal(w.Body.Bytes(), &acc); err != nil {
		t.Fatalf("decode 202: %v\n%s", err, w.Body)
	}
	return w, acc.JobID
}

// pollJob GETs /extract/{id} through the full handler.
func pollJob(t *testing.T, srv *Server, id string) (*httptest.ResponseRecorder, jobStatus) {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/extract/"+id, nil))
	var st jobStatus
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
			t.Fatalf("decode poll: %v\n%s", err, w.Body)
		}
	}
	return w, st
}

// awaitJob polls until the job leaves "running", then returns what the old
// synchronous handler would have answered: the job's status and body.
func awaitJob(t *testing.T, srv *Server, id string, timeout time.Duration) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(timeout)
	pause := time.Millisecond
	for {
		w, st := pollJob(t, srv, id)
		if w.Code != http.StatusOK {
			t.Fatalf("poll %s: status %d: %s", shortJobID(id), w.Code, w.Body)
		}
		out := httptest.NewRecorder()
		switch st.State {
		case "running":
			if time.Now().After(deadline) {
				t.Fatalf("job %s still running after %s (stage %s)", shortJobID(id), timeout, st.Stage)
			}
			time.Sleep(pause)
			pause = min(pause*2, time.Second)
			continue
		case "succeeded":
			out.Code = http.StatusOK
			out.Body.Write(st.Result)
		case "failed":
			out.Code = st.Status
			b, _ := json.Marshal(st.Error)
			out.Body.Write(b)
		default:
			t.Fatalf("job %s: unknown state %q", shortJobID(id), st.State)
		}
		out.Body.WriteString("\n") // writeJSON's encoder ends every body with one
		return out
	}
}

// postAndAwait is POST + poll to completion: the old synchronous call,
// rebuilt from the async contract.
func postAndAwait(t *testing.T, srv *Server, body string, timeout time.Duration) *httptest.ResponseRecorder {
	t.Helper()
	w, id := startJob(t, srv, body)
	if id == "" {
		return w
	}
	return awaitJob(t, srv, id, timeout)
}

func (h *harness) start(body string) (*httptest.ResponseRecorder, string) {
	h.t.Helper()
	return startJob(h.t, h.srv, body)
}

func (h *harness) poll(id string) (*httptest.ResponseRecorder, jobStatus) {
	h.t.Helper()
	return pollJob(h.t, h.srv, id)
}

func (h *harness) await(id string) *httptest.ResponseRecorder {
	h.t.Helper()
	return awaitJob(h.t, h.srv, id, 10*time.Second)
}

// post runs every extract test through the real async flow.
func (h *harness) post(body string) *httptest.ResponseRecorder {
	h.t.Helper()
	return postAndAwait(h.t, h.srv, body, 10*time.Second)
}

// fakeClock drives job expiry without sleeping.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// waitForCalls blocks until a blockClone'd CloneBoth has been entered n times.
func (h *harness) waitForCalls(calls *int, n int) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		got := *calls
		h.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("CloneBoth entered %d times, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitCancelled(t *testing.T, h *harness, runCtx *context.Context) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		err := (*runCtx).Err()
		h.mu.Unlock()
		if err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("run context never cancelled")
		}
		time.Sleep(time.Millisecond)
	}
}

// --- the contract ----------------------------------------------------------

var jobIDPattern = regexp.MustCompile(`^ex_[0-9a-f]{32}$`)

func TestJobs_PostAnswers202AtOnceWhileTheRunIsSlow(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	release, calls, _ := h.blockClone()
	defer close(release)

	began := time.Now()
	w, id := h.start(reqA)
	took := time.Since(began)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", w.Code, w.Body)
	}
	if took > 100*time.Millisecond {
		t.Errorf("POST took %s with CloneBoth still blocked, want < 100ms", took)
	}
	var acc extractAccepted
	if err := json.Unmarshal(w.Body.Bytes(), &acc); err != nil {
		t.Fatal(err)
	}
	if !jobIDPattern.MatchString(acc.JobID) {
		t.Errorf("jobId %q is not ex_ + 128 bits of hex", acc.JobID)
	}
	if acc.RequestID != "A" || acc.State != "running" || acc.StatusURL != "/extract/"+id {
		t.Errorf("202 body = %+v", acc)
	}
	if loc := w.Header().Get("Location"); loc != acc.StatusURL {
		t.Errorf("Location = %q, want %q", loc, acc.StatusURL)
	}

	h.waitForCalls(calls, 1)
	pw, st := h.poll(id)
	if pw.Code != http.StatusOK || st.State != "running" || st.Stage != "clone" || st.ElapsedMs == nil {
		t.Errorf("running poll = %d %s", pw.Code, pw.Body)
	}
	if st.Result != nil || st.Error != nil || st.Status != 0 {
		t.Errorf("running poll carries a result or error: %s", pw.Body)
	}
}

// The async result is byte for byte what the synchronous handler answered,
// captured from it before Phase 3 (golden_scenarios_test.go).
func TestJobs_ResultMatchesTheOldSyncBody(t *testing.T) {
	for name, setup := range goldenScenarios {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			h := newHarness(t)
			w := h.post(setup(h))
			got := fmt.Sprintf("%d\n%s", w.Code, strings.ReplaceAll(w.Body.String(), h.workDir, "<WORK>"))
			want, err := os.ReadFile("testdata/golden/sync-" + name + ".txt")
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("async result differs from the old sync body\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

func TestJobs_FailedJobIsA200PollCarryingTheOldStatus(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.srv.Deps.CloneBoth = func(context.Context, string, gitops.CloneBothRequest) (gitops.CloneBothResult, error) {
		return gitops.CloneBothResult{}, fmt.Errorf("git fetch: not found")
	}
	_, id := h.start(reqA)
	h.await(id)
	w, st := h.poll(id)
	if w.Code != http.StatusOK || st.State != "failed" || st.Status != http.StatusBadGateway {
		t.Fatalf("poll = %d %s", w.Code, w.Body)
	}
	if st.Error == nil || st.Error.Error == "" || st.Error.Code != "" {
		t.Errorf("error = %v, want the {error} shape", st.Error)
	}
}

func TestJobs_UnknownIDIs404(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	for _, id := range []string{"ex_" + strings.Repeat("0", 32), "nope", "ex_short"} {
		if w, _ := h.poll(id); w.Code != http.StatusNotFound {
			t.Errorf("poll %q = %d, want 404", id, w.Code)
		}
	}
}

func TestJobs_FinishedJobExpiresAfterTTL(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	clock := newFakeClock()
	h.srv.Clock = clock.now
	h.srv.JobTTL = 30 * time.Minute

	_, id := h.start(reqA)
	h.await(id)

	clock.advance(29 * time.Minute)
	if w, st := h.poll(id); w.Code != http.StatusOK || st.State != "succeeded" {
		t.Fatalf("before TTL: %d %s", w.Code, w.Body)
	}
	// Polling a finished job does not extend it: the TTL runs from the end
	// of the run, not from the last poll.
	clock.advance(2 * time.Minute)
	if w, _ := h.poll(id); w.Code != http.StatusNotFound {
		t.Errorf("after TTL: %d, want 404", w.Code)
	}

	// The sweeper drops one nobody polls again.
	_, id2 := h.start(reqB)
	h.await(id2)
	clock.advance(31 * time.Minute)
	h.srv.sweepJobs()
	h.srv.jobs.mu.Lock()
	n := len(h.srv.jobs.m)
	h.srv.jobs.mu.Unlock()
	if n != 0 {
		t.Errorf("%d jobs left after sweeping past the TTL", n)
	}
}

// No poll for MERA_JOB_ABANDON_AFTER: the job is dropped and, being the only
// one on its run, the run is cancelled. This replaces "cancelled when the
// last waiting caller hangs up".
func TestJobs_NoPollCancelsTheRun(t *testing.T) {
	buf := captureLog(t)
	h := newHarness(t)
	clock := newFakeClock()
	h.srv.Clock = clock.now
	h.srv.JobAbandonAfter = 5 * time.Minute
	_, calls, runCtx := h.blockClone()

	_, id := h.start(reqA)
	h.waitForCalls(calls, 1)

	clock.advance(4 * time.Minute)
	h.srv.sweepJobs()
	h.mu.Lock()
	early := (*runCtx).Err()
	h.mu.Unlock()
	if early != nil {
		t.Fatal("run cancelled before the abandon timeout")
	}

	clock.advance(2 * time.Minute)
	h.srv.sweepJobs()
	waitCancelled(t, h, runCtx)

	if w, _ := h.poll(id); w.Code != http.StatusNotFound {
		t.Errorf("abandoned job poll = %d, want 404", w.Code)
	}
	// Its MERA_MAX_JOBS slot is free at once, and an identical request
	// starts a fresh run instead of joining the dying one.
	if n := h.srv.inflight.running(); n != 0 {
		t.Errorf("abandoned run still registered (%d)", n)
	}
	waitLogged(t, buf, "cancelled=abandoned")
}

// A late poll after the abandon timeout is a 404 even before the sweeper ran:
// the limit holds exactly, not to the sweep interval.
func TestJobs_LatePollAfterAbandonIs404(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	clock := newFakeClock()
	h.srv.Clock = clock.now
	release, calls, runCtx := h.blockClone()
	defer close(release)

	_, id := h.start(reqA)
	h.waitForCalls(calls, 1)
	clock.advance(DefaultJobAbandonAfter + time.Second)
	if w, _ := h.poll(id); w.Code != http.StatusNotFound {
		t.Errorf("late poll = %d, want 404", w.Code)
	}
	waitCancelled(t, h, runCtx)
}

// Polling keeps a job alive however long the run takes.
func TestJobs_PollingKeepsALongRunAlive(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	clock := newFakeClock()
	h.srv.Clock = clock.now
	release, calls, runCtx := h.blockClone()

	_, id := h.start(reqA)
	h.waitForCalls(calls, 1)
	for range 10 { // 40 minutes in 4-minute steps
		clock.advance(4 * time.Minute)
		h.srv.sweepJobs()
		if w, st := h.poll(id); w.Code != http.StatusOK || st.State != "running" {
			t.Fatalf("poll = %d %s", w.Code, w.Body)
		}
	}
	h.mu.Lock()
	err := (*runCtx).Err()
	h.mu.Unlock()
	if err != nil {
		t.Fatal("a polled run was cancelled")
	}
	close(release)
	if w := h.await(id); w.Code != http.StatusOK {
		t.Errorf("status = %d: %s", w.Code, w.Body)
	}
}

func TestJobs_CapIs429WithRetryAfter(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.srv.MaxJobs = 2
	release, calls, _ := h.blockClone()

	reqC := strings.Replace(reqA, "bbbbbbb", "ccccccc", 1)
	reqD := strings.Replace(reqA, "bbbbbbb", "ddddddd", 1)
	_, a := h.start(reqA)
	_, c := h.start(reqC)
	h.waitForCalls(calls, 2)

	w, _ := h.start(reqD)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("third run: status = %d, want 429: %s", w.Code, w.Body)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}
	// Joining a run that is already going costs nothing and is not capped.
	if w, _ := h.start(reqB); w.Code != http.StatusAccepted {
		t.Errorf("identical to a running job: status = %d, want 202", w.Code)
	}
	// The escape hatch counts too.
	if w, _ := h.start(`{"repoUrl":"https://git.example/x.git","baseSha":"aaaaaaa","headSha":"bbbbbbb","units":[{"unitType":"microflow","qualifiedName":"S.A"}]}`); w.Code != http.StatusTooManyRequests {
		t.Errorf("escape hatch at the cap: status = %d, want 429", w.Code)
	}

	close(release)
	h.await(a)
	h.await(c)
	if w, _ := h.start(reqD); w.Code != http.StatusAccepted {
		t.Errorf("after the runs finished: status = %d, want 202", w.Code)
	}
}

// A panic inside the run is a failed job with status 500, and the server
// keeps serving.
func TestJobs_PanicIsAFailedJob(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.srv.Deps.Diff = func(context.Context, mx.Binary, string, string, string) (mx.DiffResult, error) {
		panic("boom")
	}
	_, id := h.start(reqA)
	h.await(id)
	_, st := h.poll(id)
	if st.State != "failed" || st.Status != http.StatusInternalServerError || st.Error == nil || st.Error.Error != "internal error" {
		t.Errorf("poll after panic = %+v", st)
	}
	if strings.Contains(st.Error.Error, "boom") {
		t.Error("panic text reached the client")
	}

	h.srv.Deps.Diff = func(context.Context, mx.Binary, string, string, string) (mx.DiffResult, error) {
		return mx.DiffResult{}, nil
	}
	if w := h.post(reqB); w.Code != http.StatusOK {
		t.Errorf("after the panic: status = %d", w.Code)
	}
}

// The ID is the only key to the result: never logged in full.
func TestJobs_IDIsNeverLoggedInFull(t *testing.T) {
	buf := captureLog(t)
	h := newHarness(t)
	_, id := h.start(reqA)
	h.await(id)
	h.poll(id)
	out := buf.String()
	if strings.Contains(out, id) {
		t.Fatalf("full job ID in the log:\n%s", out)
	}
	if !strings.Contains(out, "job="+shortJobID(id)) {
		t.Errorf("log does not carry the short ID %q:\n%s", shortJobID(id), out)
	}
}

// A poll that only says "running" is not logged, except a job's first one
// (since 2026-12-16, as proof the caller polls); the one that sees the end is.
func TestJobs_RunningPollsAreQuiet(t *testing.T) {
	buf := captureLog(t)
	h := newHarness(t)
	release, calls, _ := h.blockClone()
	_, id := h.start(reqA)
	h.waitForCalls(calls, 1)

	h.poll(id) // the first running poll: logged
	before := buf.Len()
	h.poll(id)
	h.poll(id)
	if got := buf.String()[before:]; got != "" {
		t.Errorf("running polls were logged:\n%s", got)
	}
	close(release)
	h.await(id)
	out := buf.String()[before:]
	if !strings.Contains(out, "← GET /extract/") || !strings.Contains(out, "state=succeeded") {
		t.Errorf("the finishing poll was not logged:\n%s", out)
	}
	if w, _ := h.poll("nope"); w.Code != http.StatusNotFound || !strings.Contains(buf.String(), "status=404") {
		t.Error("a 404 poll must be logged")
	}
}

func TestJobs_PollNeedsTheServiceKey(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	_, id := h.start(reqA)
	h.await(id)
	h.srv.Auth = testKeys(t)

	for _, tc := range []struct {
		header string
		want   int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer " + testAdminKey, http.StatusForbidden},
		{"Bearer " + testServiceKey, http.StatusOK},
	} {
		r := httptest.NewRequest(http.MethodGet, "/extract/"+id, nil)
		if tc.header != "" {
			r.Header.Set("Authorization", tc.header)
		}
		w := httptest.NewRecorder()
		h.srv.Routes().ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("header %q: %d, want %d", tc.header, w.Code, tc.want)
		}
	}
}

func waitLogged(t *testing.T, buf interface{ String() string }, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(buf.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("log never contained %q:\n%s", want, buf.String())
		}
		time.Sleep(time.Millisecond)
	}
}

// steppedClone replaces CloneBoth with one that reports the fetch and base
// steps, signals reached, then waits for release and finishes with err (or
// the harness's normal clone when err is nil).
func (h *harness) steppedClone(err error) (reached, release chan struct{}) {
	reached, release = make(chan struct{}), make(chan struct{})
	inner := h.srv.Deps.CloneBoth
	h.srv.Deps.CloneBoth = func(ctx context.Context, workRoot string, req gitops.CloneBothRequest) (gitops.CloneBothResult, error) {
		req.OnStep("fetch")
		req.OnStep("base")
		close(reached)
		select {
		case <-release:
		case <-ctx.Done():
			return gitops.CloneBothResult{}, ctx.Err()
		}
		if err != nil {
			return gitops.CloneBothResult{}, err
		}
		return inner(ctx, workRoot, req)
	}
	return reached, release
}

// The Mendix progress page shows the running stage, the running step and
// how long each has taken, plus the timeline so far.
func TestJobs_RunningPollReportsStepAndTimeline(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	reached, release := h.steppedClone(nil)

	_, id := h.start(reqA)
	<-reached
	pw, st := h.poll(id)
	if st.State != "running" || st.Stage != "clone" || st.Step != "base" ||
		st.StageElapsedMs == nil || st.StepElapsedMs == nil || st.ElapsedMs == nil {
		t.Fatalf("running poll = %s, want stage clone, step base, all three elapsed fields", pw.Body)
	}
	if len(st.Stages) != 1 || st.Stages[0].Name != "clone" || st.Stages[0].Done {
		t.Fatalf("stages = %+v, want one running clone stage", st.Stages)
	}
	steps := st.Stages[0].Steps
	if len(steps) != 2 || steps[0].Name != "fetch" || !steps[0].Done || steps[1].Name != "base" || steps[1].Done {
		t.Errorf("clone steps = %+v, want fetch done, base running", steps)
	}

	close(release)
	h.await(id)
	pw, st = h.poll(id)
	if st.State != "succeeded" || st.Step != "" || st.StepElapsedMs != nil || st.StageElapsedMs != nil {
		t.Fatalf("finished poll = %s, want succeeded with no current stage or step", pw.Body)
	}
	if len(st.Stages) < 2 || st.Stages[0].Name != "clone" {
		t.Fatalf("stages = %+v, want the whole timeline starting with clone", st.Stages)
	}
	for _, s := range st.Stages {
		if !s.Done {
			t.Errorf("stage %s not done on a succeeded job", s.Name)
		}
	}
	if n := len(st.Stages[0].Steps); n != 2 || !st.Stages[0].Steps[1].Done {
		t.Errorf("clone steps on the finished job = %+v, want fetch and base, both done", st.Stages[0].Steps)
	}
}

// A failed job's timeline ends where it failed: the stage, and its step.
func TestJobs_FailedPollTimelineEndsWhereItFailed(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	reached, release := h.steppedClone(errors.New("git [reset --hard --quiet]: context deadline exceeded"))

	_, id := h.start(reqA)
	<-reached
	close(release)
	h.await(id)
	pw, st := h.poll(id)
	if st.State != "failed" || st.Status != http.StatusBadGateway {
		t.Fatalf("poll = %s, want failed 502", pw.Body)
	}
	last := st.Stages[len(st.Stages)-1]
	if last.Name != "clone" || len(last.Steps) == 0 || last.Steps[len(last.Steps)-1].Name != "base" {
		t.Errorf("stages = %+v, want the timeline to end in clone/base", st.Stages)
	}
}

// Between the last stage ending and the run being marked done, a poll says
// "finishing", not "starting".
func TestRunningStatus_StartingAndFinishing(t *testing.T) {
	if st := runningStatus("j", 1, nil); st.Stage != "starting" {
		t.Errorf("no stages yet: stage = %q, want starting", st.Stage)
	}
	done := []stageProgress{{Name: "clone", Done: true}, {Name: "version", Done: true}}
	if st := runningStatus("j", 1, done); st.Stage != "finishing" || st.StageElapsedMs != nil || st.Step != "" {
		t.Errorf("all stages done: %+v, want stage finishing and no current stage or step", st)
	}
}

// Running polls are quiet, except the first; the finished poll says how many
// there were, so the log shows whether a caller polled during the run.
func TestJobs_RunningPollsCountedAndFirstLogged(t *testing.T) {
	buf := captureLog(t)
	h := newHarness(t)
	reached, release := h.steppedClone(nil)
	_, id := h.start(reqA)
	<-reached
	for range 3 {
		h.poll(id)
	}
	close(release)
	h.await(id)
	h.poll(id)

	log := buf.String()
	if n := strings.Count(log, "firstRunningPoll=true"); n != 1 {
		t.Errorf("firstRunningPoll logged %d times, want 1:\n%s", n, log)
	}
	if !regexp.MustCompile(`state=succeeded .*runningPolls=([3-9]|\d\d)|runningPolls=([3-9]|\d\d) .*state=succeeded`).MatchString(log) {
		t.Errorf("finished poll line lacks runningPolls>=3:\n%s", log)
	}
}
