package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// Disk is a machine's free disk as its agent reads it, for the floor its
// owner keeps free (config.Machine.MinFreeDiskMB). It is a reading, not a
// size: the coordinator only holds places back by it.
type Disk struct {
	// FreeMB is the least space an ordinary process may still write among
	// the volumes checked by diskFolders.
	FreeMB int `json:"freeMB"`
	// Path is a folder on that volume.
	Path string `json:"path"`
}

// diskFolders checks the agent's state folder and, on a Mac, Tart's home.
// Separate Docker storage and absolute work folders on other volumes are
// not covered; see README.md, "Free-disk floor", for the coverage contract.
func diskFolders(stateDir string) []string {
	folders := []string{stateDir}
	if runtime.GOOS == "darwin" {
		if home := os.Getenv("TART_HOME"); home != "" {
			folders = append(folders, home)
		} else if home, err := os.UserHomeDir(); err == nil {
			folders = append(folders, filepath.Join(home, ".tart"))
		}
	}
	return folders
}

// readDisk reads the least free of the volumes holding folders, with
// freeBytes reading one folder's volume. A folder not made yet is read on
// the volume it would be made on, its nearest existing parent's.
func readDisk(folders []string, freeBytes func(string) (uint64, error)) (Disk, error) {
	if len(folders) == 0 {
		return Disk{}, errors.New("no folder to read the free disk of")
	}
	var least Disk
	for i, f := range folders {
		at, err := existingParent(f)
		if err != nil {
			return Disk{}, err
		}
		n, err := freeBytes(at)
		if err != nil {
			return Disk{}, err
		}
		mb := int(n >> 20)
		if i == 0 || mb < least.FreeMB {
			least = Disk{FreeMB: mb, Path: f}
		}
	}
	return least, nil
}

func existingParent(path string) (string, error) {
	path = filepath.Clean(path)
	for {
		_, err := os.Stat(path)
		if err == nil || !errors.Is(err, fs.ErrNotExist) {
			return path, err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", err
		}
		path = parent
	}
}
