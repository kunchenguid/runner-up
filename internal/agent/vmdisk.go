package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// VMDisk is one place's virtual machine disk as its agent reads it, for the
// coordinator to pick which machine to stop when free disk runs out
// (README.md, "Free-disk stop line").
type VMDisk struct {
	// WrittenMB is what deleting the disk gives back: the space it holds
	// alone, without what it still shares with the image it was cloned from.
	WrittenMB int `json:"writtenMB"`
	// FreeMB is what an ordinary process may still write on the disk's own
	// volume, which need not be the volume `agent disk` read as fullest.
	FreeMB int `json:"freeMB"`
}

// vmDiskFiles names the disk of each virtual machine a place of runner-up
// has here, by place id.
func vmDiskFiles(stateDir string) (map[string]string, error) {
	switch runtime.GOOS {
	case "darwin":
		home := tartHome()
		if home == "" {
			return nil, errors.New("no home folder to find Tart's machines in")
		}
		return diskFilesIn(filepath.Join(home, "vms"), CloneName(""), "disk.img")
	case "linux":
		return diskFilesIn(filepath.Join(stateDir, "places"), "", filepath.Join("vm", "disk.qcow2"))
	}
	return nil, errors.New("virtual machine disks are read only on Linux and macOS")
}

// diskFilesIn finds file in each folder of root whose name begins with
// prefix, by the rest of the folder's name. A folder is left out only when it
// holds no such file: the coordinator takes a disk not named here as deleted.
func diskFilesIn(root, prefix, file string) (map[string]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	found := map[string]string{}
	for _, e := range entries {
		place, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok || !e.IsDir() {
			continue
		}
		path := filepath.Join(root, e.Name(), file)
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found[place] = path
	}
	return found, nil
}

// readVMDisks reads each of files. A machine deleted meanwhile is left out.
func readVMDisks(files map[string]string, written, freeBytes func(string) (uint64, error)) (map[string]VMDisk, error) {
	out := map[string]VMDisk{}
	for place, path := range files {
		w, err := written(path)
		var free uint64
		if err == nil {
			free, err = freeBytes(path)
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[place] = VMDisk{WrittenMB: int(w >> 20), FreeMB: int(free >> 20)}
	}
	return out, nil
}
