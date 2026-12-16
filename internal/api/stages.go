// internal/api/stages.go
package api

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// stageTimer records how long each step of an /extract took, for the "←"
// access-log line: stages=clone:41.2s,prepare:3.1s,diff:5.0s,...
//
// ▶ Why: until 2026-10-30 the log carried only the total. A request that hit
// the caller's 5-minute timeout said "dur=5m0s" and nothing about where the
// five minutes went, so finding out took live process inspection inside the
// container. It was a Team Server blob fetch in the base checkout. With this,
// the log line alone answers it.
//
// A stage still running when the line is written shows as "(unfinished)":
// a request killed by its caller reports the stage it died in, which is the
// one fact that matters most in that case.
//
// A stage can also be split into sub-steps (see sub), rendered inside it:
// clone:3m0s(fetch:4.2s/base:2m55.8s). "/" rather than "," so the outer
// list and anything matching "stages=\S+" keep parsing as before. The sub-steps
// cover only the part of the stage after the first sub call, so they can sum
// to a little less than the stage itself.
//
// Safe for concurrent use. A collapsed /extract (see inflight.go) is read by
// every waiting caller while the shared run is still writing to it.
type stageTimer struct {
	mu      sync.Mutex
	done    []stageTime
	current string
	started time.Time

	subs       []stageTime // finished sub-steps of current
	subCurrent string
	subStarted time.Time
}

type stageTime struct {
	name string
	dur  time.Duration
	subs []stageTime
}

// start ends the running stage, if any, and begins name.
func (t *stageTimer) start(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endLocked()
	t.current, t.started = name, time.Now()
}

// stop ends the running stage. Idempotent, so a deferred stop after an early
// return is always safe.
func (t *stageTimer) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endLocked()
}

// sub ends the running sub-step, if any, and begins name within the running
// stage. A no-op between stages: a sub-step belongs to a stage or nowhere.
func (t *stageTimer) sub(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current == "" {
		return
	}
	t.endSubLocked()
	t.subCurrent, t.subStarted = name, time.Now()
}

func (t *stageTimer) endSubLocked() {
	if t.subCurrent == "" {
		return
	}
	t.subs = append(t.subs, stageTime{name: t.subCurrent, dur: time.Since(t.subStarted)})
	t.subCurrent = ""
}

func (t *stageTimer) endLocked() {
	if t.current == "" {
		return
	}
	t.endSubLocked()
	t.done = append(t.done, stageTime{name: t.current, dur: time.Since(t.started), subs: t.subs})
	t.current, t.subs = "", nil
}

// String renders the stages in the order they ran.
func (t *stageTimer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	parts := make([]string, 0, len(t.done)+1)
	for _, s := range t.done {
		parts = append(parts, fmt.Sprintf("%s:%s%s", s.name, round(s.dur), renderSubs(s.subs, "", 0)))
	}
	if t.current != "" {
		var running time.Duration
		if t.subCurrent != "" {
			running = time.Since(t.subStarted)
		}
		parts = append(parts, fmt.Sprintf("%s:%s%s(unfinished)",
			t.current, round(time.Since(t.started)), renderSubs(t.subs, t.subCurrent, running)))
	}
	return strings.Join(parts, ",")
}

// renderSubs renders finished sub-steps plus, if running is non-empty, the
// one still in progress: "(fetch:4.2s/base:12s)", or "" when there are none.
func renderSubs(subs []stageTime, running string, runningDur time.Duration) string {
	if len(subs) == 0 && running == "" {
		return ""
	}
	parts := make([]string, 0, len(subs)+1)
	for _, s := range subs {
		parts = append(parts, fmt.Sprintf("%s:%s", s.name, round(s.dur)))
	}
	if running != "" {
		parts = append(parts, fmt.Sprintf("%s:%s(unfinished)", running, round(runningDur)))
	}
	return "(" + strings.Join(parts, "/") + ")"
}

// Durations are rounded to 100ms: the stages that matter take seconds to
// minutes.
func round(d time.Duration) string { return d.Round(100 * time.Millisecond).String() }

// stageProgress is one stage, or one step within a stage, as the job poll
// reports it (GET /extract/{jobId}'s "stages"). ElapsedMs is the final
// duration when Done, else the time so far. Steps is only ever one level deep.
type stageProgress struct {
	Name      string          `json:"name"`
	ElapsedMs int64           `json:"elapsedMs"`
	Done      bool            `json:"done"`
	Steps     []stageProgress `json:"steps,omitempty"`
}

// snapshot is String's structured twin: every stage in the order it ran,
// each with its steps, the running one (if any) last with Done false.
// ▶ Why both: String is for the one log line, snapshot is what the Mendix
// progress page renders, so it can say "Cloning: downloading the base model
// (2m12s)" instead of only "clone".
func (t *stageTimer) snapshot() []stageProgress {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]stageProgress, 0, len(t.done)+1)
	for _, s := range t.done {
		out = append(out, stageProgress{Name: s.name, ElapsedMs: s.dur.Milliseconds(), Done: true, Steps: stepsProgress(s.subs, "", 0)})
	}
	if t.current != "" {
		var running time.Duration
		if t.subCurrent != "" {
			running = time.Since(t.subStarted)
		}
		out = append(out, stageProgress{
			Name: t.current, ElapsedMs: time.Since(t.started).Milliseconds(),
			Steps: stepsProgress(t.subs, t.subCurrent, running),
		})
	}
	return out
}

func stepsProgress(subs []stageTime, running string, runningDur time.Duration) []stageProgress {
	if len(subs) == 0 && running == "" {
		return nil
	}
	out := make([]stageProgress, 0, len(subs)+1)
	for _, s := range subs {
		out = append(out, stageProgress{Name: s.name, ElapsedMs: s.dur.Milliseconds(), Done: true})
	}
	if running != "" {
		out = append(out, stageProgress{Name: running, ElapsedMs: runningDur.Milliseconds()})
	}
	return out
}

// Current is the stage running now, or "" between stages and after the last.
// GET /extract/{jobId} shows it as the job's progress.
func (t *stageTimer) Current() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current
}
