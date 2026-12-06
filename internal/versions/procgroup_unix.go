//go:build unix

// internal/versions/procgroup_unix.go
package versions

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup: same as gitops.ownProcessGroup, for the same reason (a
// timeout must stop the children too, not just the top process).
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
