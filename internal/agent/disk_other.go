//go:build !linux && !darwin

package agent

import "errors"

// Free disk is read only on Linux and macOS; the setup refuses a floor on a
// Windows machine.
func volumeFreeBytes(string) (uint64, error) {
	return 0, errors.New("free-disk readings need Linux or macOS")
}
