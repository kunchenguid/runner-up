//go:build linux || darwin

package agent

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/kunchenguid/runner-up/internal/testrun"
)

// Intent (README, "Free-disk stop line"; a Mac's disk filled while its job's
// virtual machine, whose disk file always reads 140 GB long, wrote 15 GB): the
// agent says what deleting each place's virtual machine gives back, which is
// what the machine wrote, not its disk's length or the image it shares.
func TestVMDisksCountsOnlyWhatEachMachineWrote(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the agent as a program")
	}
	const mb = 1 << 20
	dir := t.TempDir()
	wrote := func(path string, n int) {
		t.Helper()
		b := make([]byte, n*mb)
		rand.Read(b)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
		if err == nil {
			_, err = f.Write(b)
		}
		if err == nil {
			err = f.Sync()
		}
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	image := filepath.Join(dir, "image")
	wrote(image, 64)
	// Each place id's machine has a disk 1 GB long that shares image, where
	// this system's places share one.
	disk := func(id string) string {
		if runtime.GOOS == "darwin" {
			return filepath.Join(dir, "tart", "vms", "runner-up-"+id, "disk.img")
		}
		return filepath.Join(dir, "runner-up", "agent", "places", id, "vm", "disk.qcow2")
	}
	for _, id := range []string{"mac-1", "mac-2"} {
		if err := os.MkdirAll(filepath.Dir(disk(id)), 0o700); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "darwin" {
			if out, err := testrun.Command(t, "cp", "-c", image, disk(id)).CombinedOutput(); err != nil {
				t.Fatalf("clone: %v: %s", err, out)
			}
		} else {
			wrote(disk(id), 0)
		}
		if err := os.Truncate(disk(id), 1024*mb); err != nil {
			t.Fatal(err)
		}
	}
	wrote(disk("mac-1"), 8)
	wrote(disk("mac-2"), 24)
	// A machine that is no place's, such as one the owner runs.
	if runtime.GOOS == "darwin" {
		other := filepath.Join(dir, "tart", "vms", "proof-a")
		os.MkdirAll(other, 0o700)
		wrote(filepath.Join(other, "disk.img"), 1)
	}

	cmd := testrun.Command(t, runnerUpWithFakeRunner(t), "agent", "vm-disks")
	cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+dir, "TART_HOME="+filepath.Join(dir, "tart"))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("agent vm-disks: %v", err)
	}
	var got map[string]VMDisk
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("read %s, want mac-1 and mac-2 alone", out)
	}
	for id, want := range map[string]int{"mac-1": 8, "mac-2": 24} {
		// A volume may add a block or so of its own.
		if d := got[id]; d.WrittenMB < want || d.WrittenMB > want+1 || d.FreeMB <= 0 {
			t.Errorf("%s reads %+v, want %d MB written and its volume's free space", id, d, want)
		}
	}
}
