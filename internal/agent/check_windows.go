package agent

import "os/exec"

// killWholeGroup leaves cmd's own cancellation: the coordinator reads no
// check on a Windows machine (config.Config.Validate).
func killWholeGroup(*exec.Cmd) (kill func()) { return func() {} }
