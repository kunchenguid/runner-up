//go:build darwin

package agent

import (
	"os"
	"os/exec"
	"strconv"
	"sync"
)

var keepAwakeProgram = "/usr/bin/caffeinate"

// -w ties the sleep assertion to this PID so even SIGKILL releases it.
func keepAwake() func() {
	cmd := exec.Command(keepAwakeProgram, "-i", "-s", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		return func() {}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
	}
}
