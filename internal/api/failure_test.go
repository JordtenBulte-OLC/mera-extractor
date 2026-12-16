// internal/api/failure_test.go
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"mera-extractor/internal/gitops"
	"mera-extractor/internal/mx"
)

const missingVersion = "10.24.26.123458"

// onlyInstalled makes the harness's extractor have exactly these versions:
// MxResolve and MxListVersions agree, as mx.Resolve and mx.ListVersions do.
func (h *harness) onlyInstalled(versions ...string) {
	h.srv.Deps.MxListVersions = func(string) ([]mx.Binary, error) {
		var out []mx.Binary
		for _, v := range versions {
			out = append(out, mx.Binary{Version: v, Path: "/opt/mx/" + v + "/modeler/mx"})
		}
		return out, nil
	}
	h.srv.Deps.MxResolve = func(_ string, v string) (mx.Binary, error) {
		for _, have := range versions {
			if have == v {
				return mx.Binary{Version: v, Path: "/opt/mx/" + v + "/modeler/mx"}, nil
			}
		}
		return mx.Binary{}, fmt.Errorf("mx: no binary installed for Mendix version %q under %q", v, "/opt/mx")
	}
}

// headIs makes every .mpr the harness prepares report version v.
func (h *harness) headIs(v string) {
	h.srv.Deps.PrepareMpr = func(_ context.Context, _ mx.Binary, dir string) (string, mx.AnalyzeResult, error) {
		return dir + "/MERA.mpr", mx.AnalyzeResult{MendixVersion: v}, nil
	}
}

// failedPoll runs one extraction to the end and returns its poll answer.
func (h *harness) failedPoll(t *testing.T) jobStatus {
	t.Helper()
	_, id := h.start(reqA)
	h.await(id)
	pw, st := h.poll(id)
	if pw.Code != http.StatusOK || st.State != "failed" {
		t.Fatalf("poll = %d %s, want 200 with state failed", pw.Code, pw.Body)
	}
	return st
}

// assertUnsupported holds a poll answer to the documented contract for a
// missing version (MERA-stage9.md §Contract, "Error codes").
func assertUnsupported(t *testing.T, st jobStatus, installed ...string) {
	t.Helper()
	if st.Status != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422", st.Status)
	}
	e := st.Error
	if e == nil || e.Code != codeUnsupportedMendixVersion || e.RequiredVersion != missingVersion {
		t.Fatalf("error = %+v, want code %s for %s", e, codeUnsupportedMendixVersion, missingVersion)
	}
	if e.InstalledVersions == nil || strings.Join(*e.InstalledVersions, ",") != strings.Join(installed, ",") {
		t.Errorf("installedVersions = %v, want %v", e.InstalledVersions, installed)
	}
	if e.Message == "" || e.Error != e.Message {
		t.Errorf("message = %q, error = %q, want the same non-empty text in both", e.Message, e.Error)
	}
	if strings.Contains(e.Message, "/opt/mx") {
		t.Errorf("message leaks a server path: %q", e.Message)
	}
}

// The early path: CloneBoth's CheckHead sees head's .mpr after the fetch,
// and the model checkouts never happen.
func TestExtract_MissingVersion_RefusedBeforeCheckout(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.onlyInstalled("11.13.0")
	h.headIs(missingVersion)
	checkedOut := false
	inner := h.srv.Deps.CloneBoth
	h.srv.Deps.CloneBoth = func(ctx context.Context, root string, req gitops.CloneBothRequest) (gitops.CloneBothResult, error) {
		if req.CheckHead == nil {
			t.Fatal("diff path cloned without a CheckHead")
		}
		if err := req.CheckHead(ctx, t.TempDir()); err != nil {
			return gitops.CloneBothResult{}, err // what the real CloneBoth does: unwrapped
		}
		checkedOut = true
		return inner(ctx, root, req)
	}

	st := h.failedPoll(t)
	assertUnsupported(t, st, "11.13.0")
	if checkedOut {
		t.Error("the model checkouts ran after the version check refused the head")
	}
}

// The late path: no early check happened (the probe was skipped, e.g. no
// single root .mpr), so resolve after the full prepare finds it. Same answer.
func TestExtract_MissingVersion_RefusedAtResolve(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.onlyInstalled("11.13.0", "11.16.0")
	h.headIs(missingVersion) // the harness's CloneBoth never calls CheckHead

	assertUnsupported(t, h.failedPoll(t), "11.13.0", "11.16.0")
}

// Removed during the run: the version was there when the run started, and an
// admin removed it before the run leased it. Was 503 "…; retry", which is
// wrong advice: a retry cannot bring it back.
func TestExtract_MissingVersion_RemovedDuringRun(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.headIs(missingVersion)
	// Resolve would still find it (the run picked it just before), but the
	// lease says it is gone. installedVersions reports the disk as it is now.
	h.srv.Deps.MxListVersions = func(string) ([]mx.Binary, error) {
		return []mx.Binary{{Version: "11.13.0"}}, nil
	}
	if _, err := h.srv.mxLeases.remove(missingVersion, func() error { return nil }); err != nil {
		t.Fatal(err)
	}

	assertUnsupported(t, h.failedPoll(t), "11.13.0")
}

// No versions at all still encodes installedVersions as [], not absent.
func TestExtract_MissingVersion_NoneInstalledIsEmptyList(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.onlyInstalled()
	h.headIs(missingVersion)

	assertUnsupported(t, h.failedPoll(t))
}

// The poll JSON itself, as MERA will map it.
func TestExtract_MissingVersion_PollJSON(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.onlyInstalled("11.13.0")
	h.headIs(missingVersion)
	_, id := h.start(reqA)
	h.await(id)
	pw, _ := h.poll(id)
	body := pw.Body.String()
	for _, want := range []string{
		`"state":"failed"`, `"status":422`, `"code":"unsupportedMendixVersion"`,
		`"requiredVersion":"10.24.26.123458"`, `"installedVersions":["11.13.0"]`, `"message":"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("poll body lacks %s:\n%s", want, body)
		}
	}
}

// What really happened on 2026-12-16: a clone timeout, which reached MERA as
// a 502 "internal error". It now has a code and a message.
func TestExtract_CloneTimeoutHasACode(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.srv.Deps.CloneBoth = func(context.Context, string, gitops.CloneBothRequest) (gitops.CloneBothResult, error) {
		return gitops.CloneBothResult{}, fmt.Errorf("%w after 3m0s: %w", gitops.ErrCloneTimeout,
			errors.New("git [reset --hard --quiet]: context deadline exceeded: "))
	}

	st := h.failedPoll(t)
	if st.Status != http.StatusBadGateway || st.Error == nil || st.Error.Code != codeCloneTimeout {
		t.Fatalf("poll = %+v, want 502 with code %s", st, codeCloneTimeout)
	}
	if st.Error.Error == "internal error" || strings.Contains(st.Error.Message, "git [") {
		t.Errorf("message = %q, want our own text, neither masked nor git's", st.Error.Message)
	}
	if st.Error.InstalledVersions != nil {
		t.Errorf("installedVersions present on a non-version failure")
	}
}

// A failure without a code keeps the old shape exactly: {"error": "..."}.
func TestExtract_UncodedFailureKeepsOldErrorShape(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.srv.Deps.CloneBoth = func(context.Context, string, gitops.CloneBothRequest) (gitops.CloneBothResult, error) {
		return gitops.CloneBothResult{}, errors.New("authentication failed")
	}
	_, id := h.start(reqA)
	h.await(id)
	pw, _ := h.poll(id)
	if !strings.Contains(pw.Body.String(), `"error":{"error":"internal error"}`) {
		t.Errorf("uncoded failure changed shape: %s", pw.Body)
	}
}
