//go:build !windows

package coordinator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/actions/scaleset"
	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/plan"
)

// Intent (README, "Free-disk stop line"; a Mac's disk filled to its last byte
// while a job's virtual machine ran, since runner-up read free disk only
// before a start): under a machine's stop line the coordinator stops its own
// virtual machine that wrote the most, one at a time, and keeps the job to
// run again. VISION.md: only the owner's opt-in choice stops a running job,
// and a running job keeps the setup it started with.

const stopLine = 5120

// guardMac is a Mac with two tart places under the stop line and one host
// place, whose job no line covers.
func guardMac(dir string, line int) *config.Config {
	tart := func(id string) config.Place {
		return config.Place{ID: id, Provider: config.ProviderTart, Pools: []string{"ru-linux"}, Cores: 2, MemoryMB: 4096,
			Image: "ghcr.io/cirruslabs/macos-sequoia-base:latest"}
	}
	return &config.Config{StateDir: dir, GitHub: config.GitHub{Repos: []string{"octo-org/app", "octo-user/tool", "octo-user/wallet"}},
		Pools: []config.Pool{{Label: "ru-linux"}, {Label: "ru-large"}},
		Machines: []config.Machine{{Name: "mac", SSH: []string{"ci@mac"}, MinFreeDiskMB: 14336, StopBelowFreeDiskMB: line,
			Places: []config.Place{tart("mac-vm1"), tart("mac-vm2"),
				{ID: "mac-real", Provider: config.ProviderHost, Pools: []string{"ru-large"}, Cores: 2, MemoryMB: 4096}}}}}
}

// guarded is a guardMac whose three places run started jobs with 40 GB free.
type guarded struct {
	*harness
	disk  *diskAgent
	vms   map[string]agent.VMDisk
	vmErr error
	log   *bytes.Buffer
}

func newGuarded(t *testing.T, line int) *guarded {
	t.Helper()
	f := loadFixture(t, "waiting-jobs.json")
	g := &guarded{harness: newHarness(t, guardMac(t.TempDir(), line), newFakeLauncher(), map[string]*fakeSet{}),
		disk: &diskAgent{}, log: &bytes.Buffer{}}
	g.now = f.Now
	g.svc.Log = slog.New(slog.NewTextHandler(g.log, nil))
	g.svc.DiskReader = g.disk.read
	g.svc.VMDiskReader = func(context.Context, config.Machine) (map[string]agent.VMDisk, error) { return g.vms, g.vmErr }
	g.disk.set(40960, nil)
	g.feed(f)
	if got := g.placed(); len(got) != 3 {
		t.Fatalf("places %v run jobs, want all three", got)
	}
	for _, id := range []string{"mac-vm1", "mac-vm2", "mac-real"} {
		startedJob(t, g.cfg, id)
	}
	return g
}

// fall has the disk read free MB from now on, with what each machine wrote.
func (g *guarded) fall(free, vm1, vm2 int) {
	g.disk.set(free, nil)
	g.vms = map[string]agent.VMDisk{"mac-vm1": {WrittenMB: vm1, FreeMB: free}, "mac-vm2": {WrittenMB: vm2, FreeMB: free},
		// Nothing of the host place's is a virtual machine; were it read as
		// one, it wrote the most.
		"mac-real": {WrittenMB: 90000, FreeMB: free}}
}

// pass is the serve loop's next tick, a moment under its default ten seconds.
func (g *guarded) pass() {
	g.now = g.now.Add(guardReadEvery)
	g.svc.Tidy(context.Background())
	g.svc.Place(context.Background())
}

func (g *guarded) wantStopped(when string, ids ...string) {
	g.t.Helper()
	if !slices.Equal(g.launcher.stopped, ids) {
		g.t.Fatalf("%s: stopped %v, want %v\n%s", when, g.launcher.stopped, ids, g.log)
	}
}

func TestStopLineStopsTheLargestWriterOneAtATime(t *testing.T) {
	g := newGuarded(t, stopLine)
	g.fall(stopLine, 3000, 15000)
	g.pass()
	g.wantStopped("at the line, not under it")
	g.fall(stopLine-1, 3000, 15000)
	g.pass()
	g.wantStopped("under the line", "mac-vm2")

	// mac-vm2 is still being deleted: its space is on its way back.
	g.pass()
	g.wantStopped("while the first one stops", "mac-vm2")
	run, _ := readPlaceRun(g.cfg, "mac-vm2")
	g.launcher.finish(t, "mac-vm2")
	// A pass right after it let go reads what may be from before the space
	// came back.
	g.now = g.now.Add(guardReadEvery / 2)
	g.svc.Tidy(context.Background())
	g.svc.Place(context.Background())
	g.wantStopped("before a reading since the space came back", "mac-vm2")

	// The job is kept to run again, through a coordinator restart too.
	again, err := NewService(g.cfg, g.svc.Log, g.launcher)
	if err != nil {
		t.Fatal(err)
	}
	if d := again.diskStopped; len(d) != 1 || d[0].Runner != run.RunnerName || d[0].Job != run.JobName || d[0].Repo != run.Repo ||
		d[0].FreeMB != stopLine-1 || d[0].LineMB != stopLine || d[0].WrittenMB != 15000 {
		t.Fatalf("kept %+v of the stopped job %+v", d, run)
	}

	// Another program goes on filling the disk: the next one goes too.
	g.pass()
	g.pass()
	g.wantStopped("still under the line", "mac-vm2", "mac-vm1")
	g.launcher.finish(t, "mac-vm1")
	g.pass()
	g.pass()
	g.wantStopped("with only a host job left", "mac-vm2", "mac-vm1")
	if n := strings.Count(g.log.String(), "no job was stopped"); n != 1 {
		t.Fatalf("logged %d times that nothing is left to stop, want once:\n%s", n, g.log)
	}
}

// A line set, or raised, after a job started does not stop it; one lowered or
// dropped spares it. A reading that fails stops nothing, and neither does a
// machine whose disk is on another volume.
func TestStopLineLeavesJobsItDoesNotCover(t *testing.T) {
	for _, tc := range []struct {
		name          string
		started, now  int
		spoil         func(*guarded)
		stops, silent bool
	}{
		{name: "covered", started: stopLine, now: stopLine, stops: true},
		{name: "no line", silent: true},
		{name: "line set after the start", now: stopLine, silent: true},
		{name: "line raised after the start", started: 1000, now: stopLine},
		{name: "line lowered after the start", started: stopLine, now: 1000, silent: true},
		{name: "line dropped after the start", started: stopLine, silent: true},
		{name: "free disk unread", started: stopLine, now: stopLine, silent: true,
			spoil: func(g *guarded) { g.disk.set(0, errors.New("exit status 255")) }},
		{name: "written unread", started: stopLine, now: stopLine,
			spoil: func(g *guarded) { g.vmErr = errors.New("exit status 2 unknown agent command vm-disks") }},
		{name: "another volume is low", started: stopLine, now: stopLine, spoil: func(g *guarded) {
			g.vms = map[string]agent.VMDisk{"mac-vm1": {WrittenMB: 9000, FreeMB: 90000}, "mac-vm2": {WrittenMB: 9000, FreeMB: 90000}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuarded(t, tc.started)
			if tc.now != tc.started {
				reload(t, g.svc, guardMac(g.cfg.StateDir, tc.now))
			}
			g.fall(2000, 3000, 15000)
			if tc.spoil != nil {
				tc.spoil(g)
			}
			g.pass()
			g.pass()
			if tc.stops {
				g.wantStopped(tc.name, "mac-vm2")
				return
			}
			g.wantStopped(tc.name)
			if said := strings.Contains(g.log.String(), "no job was stopped"); said == tc.silent {
				t.Fatalf("logged that nothing was stopped: %v\n%s", said, g.log)
			}
		})
	}
}

// Intent (VISION.md: "runner-up removes a runner from its scale set before it
// stops the runner"): a runner still waiting for its job leaves GitHub first,
// and its job waits again rather than being lost. While GitHub does not
// answer for it, the next largest gives its space.
func TestStopLineRemovesAWaitingRunnerFirst(t *testing.T) {
	for _, answers := range []bool{true, false} {
		t.Run(fmt.Sprintf("GitHub answers %v", answers), func(t *testing.T) {
			g := newGuarded(t, stopLine)
			if err := updatePlaceRun(g.cfg, "mac-vm2", func(run *PlaceRun) { run.Started = false }); err != nil {
				t.Fatal(err)
			}
			run, _ := readPlaceRun(g.cfg, "mac-vm2")
			set := g.sets[setKey(run.Target, run.Pool)]
			if !answers {
				set.unreachable = 1
			}
			g.fall(2000, 3000, 15000)
			g.pass()
			if !answers {
				g.wantStopped("GitHub silent", "mac-vm1")
				return
			}
			g.wantStopped("GitHub answered", "mac-vm2")
			if !slices.Equal(set.removed, []int64{int64(run.RunnerID)}) {
				t.Fatalf("removed %v, want runner %d", set.removed, run.RunnerID)
			}
			g.launcher.giveUp(t, "mac-vm2")
			g.svc.Tidy(context.Background())
			if len(g.svc.diskStopped) != 0 || !slices.ContainsFunc(g.svc.waitingLocked(), func(j plan.Job) bool { return j.RequestID == run.RequestID }) {
				t.Fatalf("a job no runner had begun was kept as lost: %+v", g.svc.diskStopped)
			}
		})
	}
}

// A stopped job stays marked until a runner starts that job of that run
// again, and its mark names the run even when GitHub's word that the job
// began comes only after the stop.
func TestStoppedJobStaysMarkedUntilItRunsAgain(t *testing.T) {
	g := newGuarded(t, stopLine)
	g.fall(2000, 3000, 15000)
	g.pass()
	g.launcher.finish(t, "mac-vm2")
	g.svc.Tidy(context.Background())
	var run PlaceRun
	if err := config.ReadJSON(filepath.Join(g.cfg.PlaceDir("mac-vm2"), "last-place.json"), &run); err != nil {
		t.Fatal(err)
	}
	begins := func(runner, job string, id int64) {
		owner, repo, _ := strings.Cut(run.Repo, "/")
		g.svc.Handle(run.Target, run.Pool, &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{RunnerName: runner,
			JobMessageBase: scaleset.JobMessageBase{OwnerName: owner, RepositoryName: repo, JobDisplayName: job, WorkflowRunID: id}}}})
	}
	begins(run.RunnerName, run.JobName, 5151)
	begins("runner-up-mac-vm1-9", "another job", 5151)
	begins("runner-up-mac-vm1-9", run.JobName, 5152)
	if d := g.svc.diskStopped; len(d) != 1 || d[0].WorkflowRunID != 5151 {
		t.Fatalf("kept %+v, want the job of run 5151", d)
	}
	want := fmt.Sprintf("free disk 2000 MB, under the stop line 5120 MB, and it had written 15000 MB; run it again: gh run rerun 5151 --failed --repo %s", run.Repo)
	if line := g.svc.diskStopped[0].Line(); !strings.HasSuffix(line, want) {
		t.Fatalf("status says %q, want it to end %q", line, want)
	}
	begins("runner-up-mac-vm1-10", run.JobName, 5151)
	if len(g.svc.diskStopped) != 0 {
		t.Fatalf("still marked once it ran again: %+v", g.svc.diskStopped)
	}
}

// Intent (README, "Free-disk stop line"): whatever a machine's places run, at
// most one is stopped, only one the line covers, on a volume under it, and
// none that covers and gives back more is passed over. Every pair and triple
// of runs is tried, with free disk and writes on both sides of each edge.
func TestStopOrderInEveryCase(t *testing.T) {
	var one []guardedRun
	for _, line := range []int{0, 5, 6} {
		for _, ending := range []bool{false, true} {
			for _, has := range []bool{true, false} {
				for free := 4; free <= 6; free++ {
					for written := 0; written <= 2; written++ {
						one = append(one, guardedRun{lineMB: line, ending: ending, hasDisk: has,
							disk: agent.VMDisk{FreeMB: free, WrittenMB: written}})
					}
				}
			}
		}
	}
	cases := 0
	check := func(runs ...guardedRun) {
		cases++
		ending, most := false, 0
		for i := range runs {
			runs[i].place.ID = fmt.Sprint(i)
			r := runs[i]
			ending = ending || r.ending
			if r.lineMB != 0 && r.hasDisk && r.disk.FreeMB < r.lineMB {
				most = max(most, r.disk.WrittenMB)
			}
		}
		got := stopOrder(runs)
		if ending || most == 0 {
			if len(got) != 0 {
				t.Fatalf("%+v: would stop %+v, want none", runs, got[0])
			}
			return
		}
		if len(got) == 0 {
			t.Fatalf("%+v: stops nothing, want one that wrote %d", runs, most)
		}
		for i, r := range got {
			if r.lineMB == 0 || !r.hasDisk || r.disk.FreeMB >= r.lineMB || r.disk.WrittenMB == 0 || i > 0 && r.disk.WrittenMB > got[i-1].disk.WrittenMB {
				t.Fatalf("%+v: would stop %+v", runs, got)
			}
		}
		if got[0].disk.WrittenMB != most {
			t.Fatalf("%+v: stops %+v first, want one that wrote %d", runs, got[0], most)
		}
	}
	check()
	for _, a := range one {
		check(a)
		for _, b := range one {
			check(a, b)
			for _, c := range one {
				check(a, b, c)
			}
		}
	}
	t.Logf("%d cases", cases)
}
