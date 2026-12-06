//go:build unix

// internal/api/disk_unix.go
package api

import "syscall"

// diskSpace returns the free (to an unprivileged user) and total bytes of
// the filesystem holding path.
func diskSpace(path string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize)
	return st.Bavail * bs, st.Blocks * bs, nil
}
