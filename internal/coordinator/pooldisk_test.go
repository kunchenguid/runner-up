//go:build !windows

package coordinator

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
)

// Intent (README, "Free-disk floor", diskMB; a publishing release failed with
// "No space left on device"): the Mac kept a 14336 MB free-disk floor, read
// 14620 MB free, and the coordinator started the release's signing job and
// its installer build a second apart on that one reading; together they draw
// about 30 GB, and the build ran the disk out. With each pool's need set, a
// job starts only while the machine's fresh reading holds its floor, what its
// running jobs' pools need and its own pool's need, so the release waits for
// room instead of failing mid-build.

// The release pair's needs, from the Mac's readings while the same pair ran:
// together they took free disk from 41770 to 11474 MB, the build alone from
// 26563 to 7930 MB, so signing drew about 11700 MB and the build about
// 18600 MB.
const (
	signDiskMB  = 12288
	buildDiskMB = 20480
)

// The release pair's jobs, as places run them (release-mac-pair.json).
const (
	releaseSign  = "octo-org/app Automatic alpha · Build, sign and notarize (Mac)"
	releaseBuild = "octo-org/app Automatic alpha · Signed installer publication gate / Automatic alpha · Build signed test copies (Mac)"
)

// releaseMac is the Mac the release ran on, renamed: 14 cores and 64 GB, 2
// cores and 13 GB kept for its owner, a 14336 MB free-disk floor, a host
// place that signs and a tart place that builds, with each pool's size and
// need.
func releaseMac(dir string) *config.Config {
	return &config.Config{
		StateDir: dir,
		GitHub:   config.GitHub{Repos: []string{"octo-org/app"}},
		Pools: []config.Pool{
			{Label: "ru-mac-release-sign", Cores: 6, MemoryMB: 16384, DiskMB: signDiskMB},
			{Label: "ru-mac-release-build", Cores: 6, MemoryMB: 16384, DiskMB: buildDiskMB},
		},
		Machines: []config.Machine{{Name: "mac", Cores: 14, MemoryMB: 65536, RoomCores: 2, RoomMemoryMB: 13312, MinFreeDiskMB: 14336,
			Places: []config.Place{
				{ID: "mac-vm1", Provider: config.ProviderTart, Pools: []string{"ru-mac-release-build"}, Cores: 4, MemoryMB: 16384,
					Image: "ghcr.io/cirruslabs/macos-sequoia-base:latest"},
				{ID: "mac-real", Provider: config.ProviderHost, Pools: []string{"ru-mac-release-sign"}, Cores: 6, MemoryMB: 16384},
			}}},
	}
}

// macDisk is the Mac's agent answering `agent disk` with freeMB free at
// Tart's home, its fullest volume.
func macDisk(freeMB int) *diskAgent {
	a := &diskAgent{}
	a.setMac(freeMB)
	return a
}

func (a *diskAgent) setMac(freeMB int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.disk, a.err = agent.Disk{FreeMB: freeMB, Path: "/Users/ci/.tart"}, nil
}

func TestPoolDiskHoldsTheReleasePairUntilTheDiskHasRoom(t *testing.T) {
	f := loadFixture(t, "release-mac-pair.json")
	cfg := releaseMac(t.TempDir())
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	var buf bytes.Buffer
	h.svc.Log = slog.New(slog.NewJSONHandler(&buf, nil))
	h.now = f.Now
	disk := macDisk(14620)
	h.svc.DiskReader = disk.read
	real, vm := cfg.Machines[0].Places[1], cfg.Machines[0].Places[0]

	// The reading both jobs started on: over the floor, but not with room for
	// either job beside it. Nothing is acquired or registered.
	h.feed(f)
	h.want(map[string]string{})
	if n, r := h.acquiredJobs(), h.registrations(); n != 0 || r != 0 {
		t.Fatalf("%d jobs acquired and %d runners registered with 14620 MB free", n, r)
	}
	want := BusyReason("free disk 14620 MB at /Users/ci/.tart, under the floor 14336 MB + 12288 MB for this job")
	if busy, why := h.svc.PlaceBusyFor(real, "ru-mac-release-sign"); !busy || why != want {
		t.Fatalf("mac-real reads busy=%v %q, want %q", busy, why, want)
	}

	// The pair's own earlier start, 41770 MB free: room for signing, the
	// first in line, but not for the build beside it.
	disk.setMac(41770)
	h.later()
	h.want(map[string]string{"mac-real": releaseSign})
	want = "free disk 41770 MB at /Users/ci/.tart, under the floor 14336 MB + 12288 MB its places reserve + 20480 MB for this job"
	if busy, why := h.svc.PlaceBusyFor(vm, "ru-mac-release-build"); !busy || why != want {
		t.Fatalf("mac-vm1 reads busy=%v %q, want %q", busy, why, want)
	}
	h.now = h.now.Add(waitWhyAfter)
	h.later()
	h.want(map[string]string{"mac-real": releaseSign})
	if !strings.Contains(buf.String(), "mac-vm1: "+string(want)) {
		t.Fatalf("the wait log does not say why the build waits:\n%s", buf.String())
	}

	// Signing ends and gives its space back: the build starts.
	h.finishAndPlace("mac-real")
	h.want(map[string]string{"mac-vm1": releaseBuild})
	h.launcher.finish(t, "mac-vm1")
}

// Both jobs start on one reading only when it holds the floor and both
// needs: 14336 + 12288 + 20480 MB. One megabyte less starts only the first
// in line, though the reading was taken before either started.
func TestPoolDiskCountsJobsStartedOnTheSameReading(t *testing.T) {
	for _, tc := range []struct {
		freeMB int
		want   map[string]string
	}{
		{14336 + signDiskMB + buildDiskMB, map[string]string{"mac-real": releaseSign, "mac-vm1": releaseBuild}},
		{14336 + signDiskMB + buildDiskMB - 1, map[string]string{"mac-real": releaseSign}},
	} {
		f := loadFixture(t, "release-mac-pair.json")
		cfg := releaseMac(t.TempDir())
		h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
		h.now = f.Now
		disk := macDisk(tc.freeMB)
		h.svc.DiskReader = disk.read
		// Both jobs wait before the first placement pass, as they did at
		// GitHub while the disk was under its floor.
		for _, m := range f.Messages {
			msg := m.Message
			h.svc.Handle(m.Repo, m.Label, &msg)
		}
		h.svc.Place(context.Background())
		if n := disk.times(); n != 1 {
			t.Fatalf("%d MB free: the disk was read %d times in one pass, want once", tc.freeMB, n)
		}
		got := h.placed()
		if len(got) != len(tc.want) || got["mac-real"] != tc.want["mac-real"] || got["mac-vm1"] != tc.want["mac-vm1"] {
			t.Errorf("%d MB free: places run %v, want %v", tc.freeMB, got, tc.want)
		}
		for id := range got {
			h.launcher.finish(t, id)
		}
	}
}

// Intent (README, "Free-disk floor": a running job's need is "as it was when
// the job started, held whole until the job ends"): a coordinator restart
// with a setup that no longer gives signing a need still holds the running
// signing job's need, so the build does not start into the room signing may
// still write.
func TestPoolDiskNeedIsHeldThroughARestart(t *testing.T) {
	f := loadFixture(t, "release-mac-pair.json")
	cfg := releaseMac(t.TempDir())
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	h.now = f.Now
	disk := macDisk(41770)
	h.svc.DiskReader = disk.read
	h.feed(f)
	h.want(map[string]string{"mac-real": releaseSign})

	cfg.Pools[0].DiskMB = 0
	restarted := newHarness(t, cfg, h.launcher, h.sets)
	restarted.now = f.Now.Add(time.Minute)
	restarted.svc.DiskReader = disk.read
	restarted.feedRange(f, 1, 2)
	restarted.want(map[string]string{"mac-real": releaseSign})
	want := BusyReason("free disk 41770 MB at /Users/ci/.tart, under the floor 14336 MB + 12288 MB its places reserve + 20480 MB for this job")
	if _, why := restarted.svc.PlaceBusyFor(cfg.Machines[0].Places[0], "ru-mac-release-build"); why != want {
		t.Fatalf("mac-vm1 reads %q after the restart, want %q", why, want)
	}
	h.launcher.finish(t, "mac-real")
}

// Intent (README, "Free-disk floor": a running job's need is "as it was when
// the job started, held whole until the job ends"): a running job's need is
// held until it ends, whatever the setup says meanwhile. On a Mac with no
// floor, a setup change that drops every pool's need while signing runs still
// keeps the build out of the room signing may write, until signing ends.
func TestPoolDiskNeedIsHeldAfterTheSetupDropsEveryNeed(t *testing.T) {
	f := loadFixture(t, "release-mac-pair.json")
	cfg := releaseMac(t.TempDir())
	cfg.Machines[0].MinFreeDiskMB = 0
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	h.now = f.Now
	disk := macDisk(signDiskMB)
	h.svc.DiskReader = disk.read
	h.feed(f)
	h.want(map[string]string{"mac-real": releaseSign})

	next := releaseMac(cfg.StateDir)
	next.Machines[0].MinFreeDiskMB = 0
	next.Pools[0].DiskMB, next.Pools[1].DiskMB = 0, 0
	reload(t, h.svc, next)
	disk.setMac(signDiskMB - 1)
	h.later()
	h.want(map[string]string{"mac-real": releaseSign})
	want := BusyReason("free disk 12287 MB at /Users/ci/.tart, under 12288 MB its places reserve")
	if _, why := h.svc.PlaceBusyFor(next.Machines[0].Places[0], "ru-mac-release-build"); why != want {
		t.Fatalf("mac-vm1 reads %q after the setup change, want %q", why, want)
	}

	h.finishAndPlace("mac-real")
	h.want(map[string]string{"mac-vm1": releaseBuild})
	h.launcher.finish(t, "mac-vm1")
}

// Intent (README, "Free-disk floor": "A machine is read only when it sets a
// floor, one of its places serves a pool with diskMB, or a job running on it
// still holds the need it started with"): a Mac with no floor whose place
// serves a pool with a need is read, and its job waits until a reading shows
// room; the need alone, with no floor, is what it holds.
func TestPoolDiskIsReadWithoutAFloor(t *testing.T) {
	f := loadFixture(t, "release-mac-pair.json")
	cfg := releaseMac(t.TempDir())
	cfg.Machines[0].MinFreeDiskMB = 0
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	h.now = f.Now
	h.feedRange(f, 1, 2)
	h.want(map[string]string{})
	if _, why := h.svc.PlaceBusyFor(cfg.Machines[0].Places[0], "ru-mac-release-build"); why != "free disk not read yet" {
		t.Fatalf("mac-vm1 reads %q before any reading", why)
	}
	disk := macDisk(14620)
	h.svc.DiskReader = disk.read
	h.later()
	h.want(map[string]string{})
	want := BusyReason("free disk 14620 MB at /Users/ci/.tart, under 20480 MB for this job")
	if _, why := h.svc.PlaceBusyFor(cfg.Machines[0].Places[0], "ru-mac-release-build"); why != want {
		t.Fatalf("mac-vm1 reads %q, want %q", why, want)
	}
	disk.setMac(buildDiskMB)
	h.later()
	h.want(map[string]string{"mac-vm1": releaseBuild})
	h.launcher.finish(t, "mac-vm1")
}

// Intent (README, "Borrowing a virtual Mac": "While waiting, it prints its
// rank and why it waits"; "Free-disk floor", diskMB): a borrow waits for its
// pool's need as a job does, and its waiting terminal names the free disk that
// keeps it, until a reading shows room and it takes the place.
func TestPoolDiskIsWhyABorrowWaits(t *testing.T) {
	cfg := releaseMac(t.TempDir())
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	h.now = time.Now()
	disk := macDisk(14336 + buildDiskMB - 1)
	h.svc.DiskReader = disk.read
	enqueueBorrow(t, cfg, borrowRequest{ID: "request-check", Label: "native check", Pool: "ru-mac-release-build", Minutes: 20, Queued: h.now})
	h.svc.Place(context.Background())

	var r borrowRequest
	if err := config.ReadJSON(filepath.Join(borrowDir(cfg, "request-check"), "request.json"), &r); err != nil {
		t.Fatal(err)
	}
	want := "mac-vm1: free disk 34815 MB at /Users/ci/.tart, under the floor 14336 MB + 20480 MB for this job"
	if r.Position != 1 || r.Reason != want {
		t.Fatalf("the borrow waits at rank %d for %q, want rank 1 for %q", r.Position, r.Reason, want)
	}
	if h.svc.runnerAlive("mac-vm1") || r.Place != "" {
		t.Fatalf("the borrow holds place %q while the disk has no room for it", r.Place)
	}

	disk.setMac(14336 + buildDiskMB)
	h.later()
	if err := config.ReadJSON(filepath.Join(borrowDir(cfg, "request-check"), "granted.json"), &r); err != nil {
		t.Fatal(err)
	}
	if !h.svc.runnerAlive("mac-vm1") || r.Place != "mac-vm1" {
		t.Fatalf("the borrow holds place %q once the disk has room, want mac-vm1", r.Place)
	}
	h.launcher.finish(t, "mac-vm1")
}
