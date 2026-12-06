// internal/mxcli/version.go
package mxcli

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Version returns the bare release tag of the mxcli on PATH, e.g. "v0.29.0".
//
// ▶ Why parse here rather than at the call site: `mxcli --version` prints a
// sentence — "mxcli version v0.29.0 (2026-10-30T17:00:32Z)\n" (captured
// 2026-12-06; v0.19.0 printed the same shape) — and manual §1.4's
// mxcliVersion is a provenance field something downstream will compare.
// /extract and /health both report it, so the tag is extracted once here.
//
// Output without a recognisable tag is an error carrying the raw text, not a
// best-effort string: the caller degrades that to a warning, which keeps the
// raw output visible without putting prose into a field meant to be parsed.
func Version(ctx context.Context) (string, error) {
	out, err := run(ctx, 10*time.Second, "--version")
	if err != nil {
		return "", err
	}
	return parseVersion(out)
}

// ParseVersion is Version's parser, for a caller that ran some other mxcli
// binary itself (the installer checks a download before it is in place).
func ParseVersion(out string) (string, error) { return parseVersion(stripBanner(out)) }

var versionTag = regexp.MustCompile(`\bv\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?`)

func parseVersion(out string) (string, error) {
	tag := versionTag.FindString(out)
	if tag == "" {
		return "", fmt.Errorf("mxcli --version: no version tag in %q", strings.TrimSpace(out))
	}
	return tag, nil
}

// StorageFormat returns the .mpr's storage format as manual §1.4 spells it:
// "MPRv1" or "MPRv2".
//
// Read with `mxcli show version`, which prints the .mpr's own _MetaData
// table. Real output (mxcli v0.29.0, 2026-12-06), banner already stripped:
//
//	Mendix Version: 11.13.0
//	Build Version:  11.13.0
//	MPR Format:     v2
//	Schema Hash:    {SHA256}5Fk35jOyzj+cWnJe9ZkGWQjMEzsge3nIzS2zxH9jp6M=
//
// Confirmed against both formats: a project made with
// `mx create-project --use-mpr-format-v1` reports "v1", the default "v2", and
// the "v2" matches _MetaData._FormatVersion = 2 read straight from SQLite.
//
// ▶ Why mxcli and not mx: no mx command reports the format. analyze-mpr and
// show-version print the Mendix version only, and mx diff's top-level
// base/mine fields turned out to be the two input paths, nothing more.
func StorageFormat(ctx context.Context, mprPath string) (string, error) {
	out, err := run(ctx, 30*time.Second, "-p", mprPath, "-c", "show version")
	if err != nil {
		return "", err
	}
	return parseStorageFormat(out)
}

var mprFormatLine = regexp.MustCompile(`(?m)^\s*MPR Format:\s*v(\d+)\s*$`)

func parseStorageFormat(out string) (string, error) {
	m := mprFormatLine.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("mxcli show version: no \"MPR Format\" line in %q", strings.TrimSpace(out))
	}
	return "MPRv" + m[1], nil
}
