package agent

import (
	"os"
	"syscall"
)

// writtenBytes is the space path's own blocks take. A KVM place's disk is a
// layer over its base image, so they are what its guest has written.
func writtenBytes(path string) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	// stat counts in 512-byte units, whatever the volume's block size.
	return uint64(st.Blocks) * 512, nil
}
