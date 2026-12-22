//go:build !windows

package agent

import (
	"os/exec"
	"syscall"
)

// killWholeGroup makes cmd lead its own process group, which is killed when
// cmd's context ends. The returned kill ends whatever cmd left running: a
// timer's own cleanup does not reach another group.
func killWholeGroup(cmd *exec.Cmd) (kill func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	kill = func() {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	cmd.Cancel = func() error { kill(); return nil }
	return kill
}
