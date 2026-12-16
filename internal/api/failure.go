// internal/api/failure.go
package api

import (
	"errors"
	"fmt"
)

// Stable, machine-readable failure codes for POST /extract's job. MERA
// matches on these, never on the message text. Add a code only for an
// outcome the caller can act on differently from "something broke".
const (
	// The head commit's Mendix version has no mx binary on this extractor
	// (exact match only, manual §1.3: never a nearby version). Status 422.
	// Detected right after the fetch when possible (gitops CheckHead), else
	// after the full checkout; the same outcome either way.
	codeUnsupportedMendixVersion = "unsupportedMendixVersion"

	// The clone did not finish within MERA_CLONE_TIMEOUT. Status 502.
	// Usually a large app on a slow Team Server; `stages` on the poll shows
	// which clone step ran out of time.
	codeCloneTimeout = "cloneTimeout"
)

// extractFailure is a failure with a code. Message is written by this
// service, carries no path, subprocess output or credential, and so is shown
// to the caller even on a 5xx, where other errors are masked as
// "internal error" (publicErrorMessage).
type extractFailure struct {
	Code    string
	Message string

	// For codeUnsupportedMendixVersion only.
	RequiredVersion   string
	InstalledVersions []string

	cause error // for the server log only
}

func (f *extractFailure) Error() string {
	if f.cause == nil {
		return f.Code + ": " + f.Message
	}
	return f.Code + ": " + f.Message + ": " + f.cause.Error()
}

func (f *extractFailure) Unwrap() error { return f.cause }

// errorBody is the "error" object of a failed job's poll answer. "error" is
// the pre-2026-12-16 field, kept for callers that read it: for a coded
// failure it equals message. The other fields appear only with a code.
type errorBody struct {
	Error   string `json:"error"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`

	RequiredVersion string `json:"requiredVersion,omitempty"`
	// A pointer so that "none installed" encodes as [] while other codes
	// leave the field out altogether.
	InstalledVersions *[]string `json:"installedVersions,omitempty"`
}

// newErrorBody builds the poll's error object for a failed run.
func newErrorBody(status int, err error, requestID string) *errorBody {
	var f *extractFailure
	if errors.As(err, &f) {
		b := &errorBody{Error: f.Message, Code: f.Code, Message: f.Message, RequiredVersion: f.RequiredVersion}
		if f.Code == codeUnsupportedMendixVersion {
			v := append([]string{}, f.InstalledVersions...)
			b.InstalledVersions = &v
		}
		return b
	}
	return &errorBody{Error: publicErrorMessage(status, fmt.Errorf("requestId=%s: %w", requestID, err))}
}

// unsupportedVersion builds the one outcome for "head's version is not
// installed", whichever path found it. installedVersions is what is on disk
// now, the same list GET /health gives (mx.ListVersions).
func (s *Server) unsupportedVersion(d Deps, required string, cause error) *extractFailure {
	installed := []string{}
	if bins, err := d.MxListVersions(s.MxRoot); err == nil {
		for _, b := range bins {
			installed = append(installed, b.Version)
		}
	}
	return &extractFailure{
		Code: codeUnsupportedMendixVersion,
		Message: fmt.Sprintf("the head commit is Mendix %s, which is not installed on this extractor; "+
			"install it with POST /admin/versions or pick a commit on an installed version", required),
		RequiredVersion:   required,
		InstalledVersions: installed,
		cause:             cause,
	}
}
