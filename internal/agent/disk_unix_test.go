//go:build linux || darwin

package agent

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// Intent (README, "Setup file", minFreeDiskMB): the agent's free disk is
// the space df shows available on the volume, the space a job may still
// write. The disk moves while the test runs, so it allows 1 GB either way.
func TestDiskReadsWhatDfShowsAvailable(t *testing.T) {
	dir := t.TempDir()
	d, err := readDisk([]string{dir}, volumeFreeBytes)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("df", "-Pk", dir).Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	kb, err := strconv.Atoi(fields[3])
	if err != nil {
		t.Fatalf("df said %q", out)
	}
	if diff := d.FreeMB - kb/1024; diff < -1024 || diff > 1024 {
		t.Fatalf("read %d MB free, df shows %d MB available", d.FreeMB, kb/1024)
	}
}
