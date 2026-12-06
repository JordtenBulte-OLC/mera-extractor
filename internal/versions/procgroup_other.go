//go:build !unix

// internal/versions/procgroup_other.go
package versions

import "os/exec"

// ownProcessGroup is a no-op off unix; the service only ships on Linux.
func ownProcessGroup(cmd *exec.Cmd) {}
