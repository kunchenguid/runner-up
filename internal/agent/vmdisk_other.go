//go:build !linux && !darwin

package agent

import "errors"

func writtenBytes(string) (uint64, error) {
	return 0, errors.New("virtual machine disks are read only on Linux and macOS")
}
