//go:build !windows

package agent

import (
	"os/exec"
	"syscall"
)

// killWholeGroup has cmd's cancellation kill everything it started.
func killWholeGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
