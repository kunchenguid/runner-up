//go:build !darwin

package agent

func keepAwake() func() { return func() {} }
