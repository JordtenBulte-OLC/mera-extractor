// internal/api/stages_test.go
package api

import (
	"context"
	"errors"

	"mera-extractor/internal/mx"
	"regexp"
	"strings"
	"testing"
)

func TestStageTimer_OrderAndUnfinished(t *testing.T) {
	var st stageTimer
	if got := st.String(); got != "" {
		t.Errorf("fresh timer = %q, want empty", got)
	}
	st.start("clone")
	st.start("diff") // ends clone
	got := st.String()
	if !regexp.MustCompile(`^clone:[0-9.]+m?s,diff:[0-9.]+m?s\(unfinished\)$`).MatchString(got) {
		t.Errorf("running timer = %q, want clone finished and diff (unfinished)", got)
	}
	st.stop()
	st.stop() // idempotent
	got = st.String()
	if strings.Contains(got, "unfinished") || strings.Count(got, ",") != 1 {
		t.Errorf("stopped timer = %q, want exactly clone and diff, both finished", got)
	}
}

func TestStageTimer_SubSteps(t *testing.T) {
	var st stageTimer
	st.sub("ignored") // no stage running: dropped
	st.start("clone")
	st.sub("fetch")
	st.sub("base")
	got := st.String()
	if !regexp.MustCompile(`^clone:[0-9.]+m?s\(fetch:[0-9.]+m?s/base:[0-9.]+m?s\(unfinished\)\)\(unfinished\)$`).MatchString(got) {
		t.Errorf("running = %q, want clone with fetch done and base unfinished", got)
	}
	if st.Current() != "clone" {
		t.Errorf("Current = %q, want the stage, not the sub-step", st.Current())
	}
	st.start("prepare") // ends clone and its running sub-step
	st.stop()
	got = st.String()
	if !regexp.MustCompile(`^clone:[0-9.]+m?s\(fetch:[0-9.]+m?s/base:[0-9.]+m?s\),prepare:[0-9.]+m?s$`).MatchString(got) {
		t.Errorf("stopped = %q, want clone(fetch/base),prepare with no sub-steps leaking into prepare", got)
	}
	if strings.Contains(got, "ignored") {
		t.Errorf("sub-step outside a stage was recorded: %q", got)
	}
}

// The "←" line is the whole point: it must carry every diff-path stage, in
// the order they ran.
func TestAccessLog_ExtractCarriesStages(t *testing.T) {
	buf := captureLog(t)
	h := newHarness(t)

	h.post(`{"requestId":"req-1","repoUrl":"https://git.example/x.git","baseSha":"aaaaaaa","headSha":"bbbbbbb"}`)

	// Since Phase 3 the POST answers 202 before the run starts, so the
	// stages ride on the run's own "extract done" line instead of the "←".
	m := regexp.MustCompile(`extract done status=200 .* stages=(\S+)`).FindStringSubmatch(buf.String())
	if m == nil {
		t.Fatalf("no stages= on the done line:\n%s", buf.String())
	}
	var names []string
	for _, part := range strings.Split(m[1], ",") {
		names = append(names, strings.SplitN(part, ":", 2)[0])
	}
	want := "clone,prepare,diff,resolve,describe,textdiffs,version"
	if got := strings.Join(names, ","); got != want {
		t.Errorf("stages = %s, want %s", got, want)
	}
}

// A failed request still reports how far it got.
func TestAccessLog_FailedExtractCarriesStagesSoFar(t *testing.T) {
	buf := captureLog(t)
	h := newHarness(t)
	// Fail in prepare, after the clone. (An empty MxRoot no longer serves:
	// since 2026-12-16 the bootstrap binary is picked before the clone, so
	// that failure has no stages at all.)
	h.srv.Deps.PrepareMpr = func(context.Context, mx.Binary, string) (string, mx.AnalyzeResult, error) {
		return "", mx.AnalyzeResult{}, errors.New("show-version exploded")
	}

	h.post(`{"repoUrl":"https://git.example/x.git","baseSha":"aaaaaaa","headSha":"bbbbbbb"}`)

	if !regexp.MustCompile(`extract done status=500 .*stages=clone:[^,]+,prepare:`).MatchString(buf.String()) {
		t.Errorf("want clone and prepare stages on the failed done line:\n%s", buf.String())
	}
}
