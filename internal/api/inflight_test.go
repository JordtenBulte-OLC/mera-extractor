// internal/api/inflight_test.go
package api

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"mera-extractor/internal/gitops"
	"mera-extractor/internal/mx"
)

// blockClone makes CloneBoth wait on release, counting calls and recording
// the context it ran with, so a test can line requests up while a run is
// still in flight.
func (h *harness) blockClone() (release chan struct{}, calls *int, runCtx *context.Context) {
	release = make(chan struct{})
	calls = new(int)
	runCtx = new(context.Context)
	inner := h.srv.Deps.CloneBoth
	h.srv.Deps.CloneBoth = func(ctx context.Context, workRoot string, req gitops.CloneBothRequest) (gitops.CloneBothResult, error) {
		h.mu.Lock()
		*calls++
		*runCtx = ctx
		h.mu.Unlock()
		select {
		case <-release:
		case <-ctx.Done():
			return gitops.CloneBothResult{}, ctx.Err()
		}
		return inner(ctx, workRoot, req)
	}
	return release, calls, runCtx
}

const reqA = `{"requestId":"A","repoUrl":"https://git.example/x.git","pat":"p1","baseSha":"aaaaaaa","headSha":"bbbbbbb"}`
const reqB = `{"requestId":"B","repoUrl":"https://git.example/x.git","pat":"p1","baseSha":"aaaaaaa","headSha":"bbbbbbb"}`

// Two identical POSTs get two job IDs and share one run.
func TestExtract_IdenticalConcurrentRequestsShareOneRun(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	release, calls, _ := h.blockClone()

	_, a := h.start(reqA)
	h.waitForCalls(calls, 1)
	_, b := h.start(reqB)
	if a == b {
		t.Fatalf("two POSTs got the same job ID %s", a)
	}
	close(release)

	for _, res := range []struct{ id, want string }{{a, "A"}, {b, "B"}} {
		// requestId is per job even though the run is shared.
		if resp := decodeExtract(t, h.await(res.id)); resp.RequestID != res.want {
			t.Errorf("requestId = %q, want %q", resp.RequestID, res.want)
		}
	}
	if *calls != 1 {
		t.Errorf("CloneBoth ran %d times, want 1", *calls)
	}
	if len(h.cleanupCalls) != 1 {
		t.Errorf("cleanup ran %d times, want 1", len(h.cleanupCalls))
	}
}

// Anything that changes what is fetched, or with whose credentials, must
// get a run of its own. The PAT case is the security one: a caller must not
// receive a model its own credentials never fetched.
func TestExtract_DifferentRequestsDoNotShare(t *testing.T) {
	for name, other := range map[string]string{
		"head": strings.Replace(reqB, "bbbbbbb", "ccccccc", 1),
		"base": strings.Replace(reqB, "aaaaaaa", "ddddddd", 1),
		"pat":  strings.Replace(reqB, `"pat":"p1"`, `"pat":"p2"`, 1),
		"repo": strings.Replace(reqB, "x.git", "y.git", 1),
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			h := newHarness(t)
			release, calls, _ := h.blockClone()
			_, a := h.start(reqA)
			_, b := h.start(other)
			h.waitForCalls(calls, 2)
			close(release)
			h.await(a)
			h.await(b)
			if *calls != 2 {
				t.Errorf("CloneBoth ran %d times, want 2", *calls)
			}
		})
	}
}

// Collapsing is for overlap only; it is not a cache.
func TestExtract_SequentialIdenticalRequestsRunTwice(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.post(reqA)
	h.post(reqA)
	if len(h.cleanupCalls) != 2 {
		t.Errorf("want two independent runs, got %d cleanups", len(h.cleanupCalls))
	}
}

// The first job being abandoned must not take the run away from a job that
// joined it later and is still polling.
func TestExtract_LeaderAbandonedDoesNotCancelTheSharedRun(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	clock := newFakeClock()
	h.srv.Clock = clock.now
	release, calls, runCtx := h.blockClone()

	_, a := h.start(reqA)
	h.waitForCalls(calls, 1)
	_, b := h.start(reqB)

	// B polls every 4 minutes, A never does.
	clock.advance(4 * time.Minute)
	h.poll(b)
	clock.advance(2 * time.Minute)
	h.srv.sweepJobs()

	if w, _ := h.poll(a); w.Code != http.StatusNotFound {
		t.Errorf("abandoned leader poll = %d, want 404", w.Code)
	}
	h.mu.Lock()
	err := (*runCtx).Err()
	h.mu.Unlock()
	if err != nil {
		t.Fatalf("run context cancelled while a job still polls: %v", err)
	}

	close(release)
	if w := h.await(b); w.Code != http.StatusOK {
		t.Errorf("follower status = %d, want 200: %s", w.Code, w.Body)
	}
	if *calls != 1 {
		t.Errorf("CloneBoth ran %d times, want 1", *calls)
	}
}

// The shared run is a plain goroutine, outside net/http's per-request
// recovery. A panic in it must become a failed job with status 500, not a
// dead server (see also TestJobs_PanicIsAFailedJob).
func TestExtract_PanicInSharedRunIsA500(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.srv.Deps.Diff = func(ctx context.Context, bin mx.Binary, basePath, headPath, outPath string) (mx.DiffResult, error) {
		panic("boom")
	}
	w := h.post(reqA)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
	if len(h.cleanupCalls) != 1 {
		t.Errorf("cleanup must still run after a panic, got %d", len(h.cleanupCalls))
	}
}

// dump-mpr's export must land in the request's workdir, where Cleanup and
// the workspace janitor reach it, and not in os.TempDir().
func TestExtract_DumpMprWritesIntoTheWorkDir(t *testing.T) {
	h := newHarness(t)
	h.setDiff(mx.UnitDifference{Type: "Microflows$Microflow", ID: "x", Change: "Modified"})
	var mu sync.Mutex
	var dirs []string
	h.srv.Deps.ResolveQualifiedNames = func(ctx context.Context, bin mx.Binary, mprPath, outDir string, unitTypes []string, wantIDs map[string]bool) (map[string]mx.ResolvedUnit, error) {
		mu.Lock()
		dirs = append(dirs, outDir)
		mu.Unlock()
		return map[string]mx.ResolvedUnit{}, nil
	}
	decodeExtract(t, h.postDefault())
	if len(dirs) != 2 {
		t.Fatalf("want one dump-mpr call per side, got %v", dirs)
	}
	for _, d := range dirs {
		if d != h.workDir {
			t.Errorf("outDir = %q, want the clone workdir %q", d, h.workDir)
		}
	}
}

// The "joined" line must appear while the shared run is still going, not
// when it ends: that can be minutes later.
func TestExtract_JoinIsLoggedBeforeTheRunFinishes(t *testing.T) {
	buf := captureLog(t)
	h := newHarness(t)
	release, calls, _ := h.blockClone()

	_, a := h.start(reqA)
	h.waitForCalls(calls, 1)
	_, b := h.start(reqB)

	out := buf.String()
	if !strings.Contains(out, "joined in-flight run") {
		t.Fatalf("no joined line while the run is still blocked:\n%s", out)
	}
	if !strings.Contains(out, "(running: clone:") {
		t.Errorf("joined line should say which stage the run is in:\n%s", out)
	}
	close(release)
	h.await(a)
	h.await(b)
}

// syncBuffer is a bytes.Buffer safe to read while the logger writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
