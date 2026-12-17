//go:build !windows

package coordinator

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
)

// Intent (README, "Setup file", minFreeDiskMB): a release check's macOS VM
// failed when its Mac fell to 0.12 GB free while the VM installed an
// update; the coordinator had started it with 11.8 GB free and no look at
// the disk. With a floor set, a place there starts only while the machine's
// agent reads at least the floor free; below it the place is busy, so the
// job waits at GitHub holding nothing, and the log and status say why. A
// reading that fails keeps the places waiting.

// diskDesk is desk (memfloor_test.go) keeping a 40 GB free-disk floor and no
// free-memory floor, so only the disk holds its places back.
func diskDesk(dir string) *config.Config {
	cfg := desk(dir)
	cfg.Machines[0].MinAvailableMemoryMB = 0
	cfg.Machines[0].MinFreeDiskMB = 40960
	return cfg
}

// diskAgent stands in for the machine's agent answering `agent disk`.
type diskAgent struct {
	mu    sync.Mutex
	disk  agent.Disk
	err   error
	reads int
}

func (a *diskAgent) read(_ context.Context, _ config.Machine) (agent.Disk, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	return a.disk, a.err
}

func (a *diskAgent) set(freeMB int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.disk, a.err = agent.Disk{FreeMB: freeMB, Path: "/home/ci/.local/state/runner-up/agent"}, err
}

func (a *diskAgent) times() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reads
}

func TestDiskFloorHoldsPlacesWhileTheDiskIsNearlyFull(t *testing.T) {
	f := loadFixture(t, "waiting-jobs.json")
	cfg := diskDesk(t.TempDir())
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	var buf bytes.Buffer
	h.svc.Log = slog.New(slog.NewJSONHandler(&buf, nil))
	h.now = f.Now
	disk := &diskAgent{}
	h.svc.DiskReader = disk.read
	desk1 := cfg.Machines[0].Places[0]

	// 11800 MB free, as the Mac had when the coordinator started the VM:
	// no place starts, and no job is acquired or runner registered.
	disk.set(11800, nil)
	h.feed(f)
	if got := h.placed(); len(got) != 0 {
		t.Fatalf("places %v run jobs with 11800 MB of disk free under a 40960 MB floor", got)
	}
	if n, r := h.acquiredJobs(), h.registrations(); n != 0 || r != 0 {
		t.Fatalf("%d jobs acquired and %d runners registered while the disk floor held every place", n, r)
	}
	want := BusyReason("free disk 11800 MB at /home/ci/.local/state/runner-up/agent, under the floor 40960 MB")
	if busy, why := h.svc.PlaceBusy(desk1); !busy || why != want {
		t.Fatalf("desk-1 reads busy=%v %q, want %q", busy, why, want)
	}
	if n := disk.times(); n != 1 {
		t.Fatalf("the machine's free disk was read %d times within %s, want once", n, memReadEvery)
	}
	h.later()
	if n := strings.Count(buf.String(), "the machine's free disk is under its floor"); n != 1 {
		t.Fatalf("logged the floor holding the places %d times over two readings, want once:\n%s", n, buf.String())
	}

	// The owner frees space: both places start.
	disk.set(61440, nil)
	h.later()
	if got := h.placed(); len(got) != 2 {
		t.Fatalf("places %v run jobs with 61440 MB of disk free, want both", got)
	}
	if !strings.Contains(buf.String(), "the machine's free disk is back over its floor") {
		t.Fatalf("did not log the disk coming back over its floor:\n%s", buf.String())
	}
}

func TestDiskFloorWaitsWhileTheMachineCannotBeRead(t *testing.T) {
	f := loadFixture(t, "waiting-jobs.json")
	cfg := diskDesk(t.TempDir())
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	var buf bytes.Buffer
	h.svc.Log = slog.New(slog.NewJSONHandler(&buf, nil))
	h.now = f.Now
	desk1 := cfg.Machines[0].Places[0]

	h.feed(f)
	if got := h.placed(); len(got) != 0 {
		t.Fatalf("places %v run jobs before the machine's free disk was read", got)
	}
	if _, why := h.svc.PlaceBusy(desk1); why != "free disk not read yet" {
		t.Fatalf("desk-1 reads %q", why)
	}

	// An agent too old to know `agent disk`: the places wait, and the
	// failure is logged once while it fails the same way.
	disk := &diskAgent{}
	disk.set(0, errors.New("exit status 2 unknown agent command disk"))
	h.svc.DiskReader = disk.read
	h.later()
	h.later()
	if got := h.placed(); len(got) != 0 {
		t.Fatalf("places %v run jobs while the machine's free disk cannot be read", got)
	}
	if _, why := h.svc.PlaceBusy(desk1); why != "free disk unread: exit status 2 unknown agent command disk" {
		t.Fatalf("desk-1 reads %q", why)
	}
	if n := strings.Count(buf.String(), "could not read the machine's free disk"); n != 1 {
		t.Fatalf("logged the failed reading %d times, want once:\n%s", n, buf.String())
	}

	disk.set(61440, nil)
	h.later()
	if got := h.placed(); len(got) != 2 {
		t.Fatalf("places %v run jobs once 61440 MB reads free, want both", got)
	}
	if !strings.Contains(buf.String(), "the machine's free disk reads again") {
		t.Fatalf("did not log the reading coming back:\n%s", buf.String())
	}
}

// A machine with no disk floor is never read and places as before.
func TestNoDiskFloorReadsNothing(t *testing.T) {
	f := loadFixture(t, "waiting-jobs.json")
	cfg := diskDesk(t.TempDir())
	cfg.Machines[0].MinFreeDiskMB = 0
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	h.now = f.Now
	disk := &diskAgent{}
	disk.set(122, nil)
	h.svc.DiskReader = disk.read
	h.feed(f)
	if got := h.placed(); len(got) != 2 {
		t.Fatalf("places %v run jobs on a machine with no disk floor, want both", got)
	}
	if n := disk.times(); n != 0 {
		t.Fatalf("a machine with no disk floor was read %d times", n)
	}
}

// The wait log names the floor as why each place does not take a job.
func TestDiskFloorShowsInTheWaitLog(t *testing.T) {
	f := loadFixture(t, "waiting-jobs.json")
	cfg := diskDesk(t.TempDir())
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	var buf bytes.Buffer
	h.svc.Log = slog.New(slog.NewJSONHandler(&buf, nil))
	h.now = f.Now
	disk := &diskAgent{}
	disk.set(122, nil)
	h.svc.DiskReader = disk.read
	h.feed(f)
	h.now = h.now.Add(waitWhyAfter + memReadEvery)
	h.svc.Place(context.Background())
	want := "desk-1: free disk 122 MB at /home/ci/.local/state/runner-up/agent, under the floor 40960 MB"
	if !strings.Contains(buf.String(), want) {
		t.Fatalf("the wait log does not say %q:\n%s", want, buf.String())
	}
}

// Intent (README, "Free-disk floor"): a reading more than half a minute old
// keeps the places waiting, so a place never starts on a disk read long
// before, such as one read while all its places were busy.
func TestDiskFloorWaitsOnAStaleReading(t *testing.T) {
	f := loadFixture(t, "waiting-jobs.json")
	cfg := diskDesk(t.TempDir())
	launcher := newFakeLauncher()
	h := newHarness(t, cfg, launcher, map[string]*fakeSet{})
	h.now = f.Now
	disk := &diskAgent{}
	disk.set(61440, nil)
	h.svc.DiskReader = disk.read
	h.feed(f)
	if got := h.placed(); len(got) != 2 {
		t.Fatalf("places %v run jobs with 61440 MB free, want both", got)
	}
	// Both places run, so the machine is not read again. A minute on,
	// desk-1's job ends before the next reading: the last one is too old to
	// start a place on.
	h.now = h.now.Add(time.Minute)
	launcher.finish(t, "desk-1")
	want := BusyReason("free disk not read since " + f.Now.Format(time.RFC3339))
	if _, why := h.svc.PlaceBusy(cfg.Machines[0].Places[0]); why != want {
		t.Fatalf("desk-1 reads %q, want %q", why, want)
	}
}
