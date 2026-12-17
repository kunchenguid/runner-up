package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Intent (README, "Setup file", minFreeDiskMB): a Mac's places write both
// to the agent's state folder and to Tart's home, where a VM clone grows;
// the floor holds against whichever volume has less free, and a folder not
// made yet reads the volume it will be made on.
func TestDiskReadsTheFullestVolumeThePlacesWriteTo(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state", "runner-up", "agent")
	tart := filepath.Join(root, "tart-home")
	// Neither folder exists yet: each reads its nearest existing parent,
	// root. The second volume stands in for an external disk holding Tart's
	// home, with 122 MB left as the Mac in the release check had.
	free := map[string]uint64{root: 11_800 << 20}
	read := func(path string) (uint64, error) {
		if n, ok := free[path]; ok {
			return n, nil
		}
		return 0, errors.New("no volume at " + path)
	}
	d, err := readDisk([]string{state, tart}, read)
	if err != nil {
		t.Fatal(err)
	}
	if d != (Disk{FreeMB: 11800, Path: state}) {
		t.Fatalf("read %+v, want 11800 MB at the state folder", d)
	}

	free[tart] = 122 << 20
	if err := os.MkdirAll(tart, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err = readDisk([]string{state, tart}, read)
	if err != nil {
		t.Fatal(err)
	}
	if d != (Disk{FreeMB: 122, Path: tart}) {
		t.Fatalf("read %+v, want 122 MB at Tart's home", d)
	}

	if _, err := readDisk([]string{state, filepath.Join(root, "gone")}, func(string) (uint64, error) {
		return 0, errors.New("statfs: input/output error")
	}); err == nil || !strings.Contains(err.Error(), "input/output error") {
		t.Fatalf("a volume that cannot be read gave %v, want its error", err)
	}
}
