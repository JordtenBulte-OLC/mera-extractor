//go:build !unix

// internal/api/disk_other.go
package api

import "errors"

// diskSpace is unix-only; the extractor runs in a Linux container. Elsewhere
// /admin/status reports the disk as unknown, with a warning.
func diskSpace(string) (free, total uint64, err error) {
	return 0, 0, errors.New("disk space is not available on this platform")
}
