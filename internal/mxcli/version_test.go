package mxcli

import (
	"strings"
	"testing"
)

func TestParseVersion(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		// Real captured output, two releases apart.
		{"v0.29.0, captured 2026-12-06", "mxcli version v0.29.0 (2026-10-30T17:00:32Z)\n", "v0.29.0"},
		{"v0.19.0, captured 2026-08-23", "mxcli version v0.19.0 (2026-08-21T13:13:26Z)\n", "v0.19.0"},
		{"pre-release suffix is kept", "mxcli version v1.0.0-rc.1 (x)", "v1.0.0-rc.1"},
		{"bare tag", "v0.30.1", "v0.30.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseVersion(tc.in)
			if err != nil || got != tc.want {
				t.Errorf("parseVersion(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
			}
		})
	}
}

func TestParseVersion_NoTagIsAnErrorCarryingTheText(t *testing.T) {
	_, err := parseVersion("mxcli version dev (unknown)\n")
	if err == nil {
		t.Fatal("want an error when there is no tag")
	}
	if !strings.Contains(err.Error(), "mxcli version dev") {
		t.Errorf("error should carry the raw output, got %v", err)
	}
}

func TestParseStorageFormat(t *testing.T) {
	// Real `mxcli show version` output (v0.29.0, 2026-12-06), banner stripped.
	const v2 = "Mendix Version: 11.13.0\nBuild Version:  11.13.0\nMPR Format:     v2\n" +
		"Schema Hash:    {SHA256}5Fk35jOyzj+cWnJe9ZkGWQjMEzsge3nIzS2zxH9jp6M=\n"
	// Same, from a project created with `mx create-project --use-mpr-format-v1`.
	const v1 = "Mendix Version: 11.13.0\nBuild Version:  11.13.0\nMPR Format:     v1\n" +
		"Schema Hash:    {SHA256}5Fk35jOyzj+cWnJe9ZkGWQjMEzsge3nIzS2zxH9jp6M=\n"

	for in, want := range map[string]string{v2: "MPRv2", v1: "MPRv1"} {
		got, err := parseStorageFormat(in)
		if err != nil || got != want {
			t.Errorf("parseStorageFormat = %q, %v; want %q", got, err, want)
		}
	}
}

func TestParseStorageFormat_MissingLineIsAnError(t *testing.T) {
	for _, in := range []string{"", "Mendix Version: 11.13.0\n", "MPR Format: two\n"} {
		if got, err := parseStorageFormat(in); err == nil {
			t.Errorf("parseStorageFormat(%q) = %q, want an error", in, got)
		}
	}
}
