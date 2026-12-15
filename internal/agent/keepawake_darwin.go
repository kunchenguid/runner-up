//go:build darwin

package agent

import (
	"os"
	"os/exec"
	"strconv"
	"sync"
)

// keepAwakeProgram is overridden by tests; /usr/bin/caffeinate is macOS's
// built-in sleep-assertion utility.
var keepAwakeProgram = "/usr/bin/caffeinate"

// keepAwake prevents macOS idle sleep on battery and system sleep on AC while
// a place runs so active jobs do not drop mid-run; -w ties the assertion to
// this agent's PID so even SIGKILL releases it immediately.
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
