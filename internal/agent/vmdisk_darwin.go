package agent

import (
	"encoding/binary"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// attrList is getattrlist(2)'s struct attrlist.
type attrList struct {
	count, reserved                uint16
	common, volume, dir, file, ext uint32
}

const (
	attrBitMapCount      = 5
	attrExtPrivateSize   = 0x8  // ATTR_CMNEXT_PRIVATESIZE
	optExtendedAttribute = 0x20 // FSOPT_ATTR_CMN_EXTENDED
)

// writtenBytes is the space path holds alone, its private size. A Tart
// clone's length, and the blocks stat counts for it, take in the image it
// still shares, so neither changes as the guest writes.
func writtenBytes(path string) (uint64, error) {
	name, err := syscall.BytePtrFromString(path)
	if err != nil {
		return 0, err
	}
	want := attrList{count: attrBitMapCount, ext: attrExtPrivateSize}
	// The answer is its own length in 4 bytes, then the size in 8.
	var answer [12]byte
	_, _, errno := syscall.Syscall6(syscall.SYS_GETATTRLIST, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&want)),
		uintptr(unsafe.Pointer(&answer[0])), unsafe.Sizeof(answer), optExtendedAttribute, 0)
	if errno != 0 {
		return 0, &os.PathError{Op: "getattrlist", Path: path, Err: errno}
	}
	if n := binary.NativeEndian.Uint32(answer[:4]); int(n) != len(answer) {
		return 0, fmt.Errorf("%s: its volume does not say what the file holds alone", path)
	}
	return binary.NativeEndian.Uint64(answer[4:]), nil
}
