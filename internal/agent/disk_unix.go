//go:build linux || darwin

package agent

import "syscall"

// volumeFreeBytes is what statfs says an ordinary process may still write
// on path's volume: blocks available, not blocks free, which on Linux
// include the root-only reserve. On APFS it leaves out purgeable space the
// system has not yet freed.
func volumeFreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
