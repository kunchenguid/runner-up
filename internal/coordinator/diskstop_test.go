//go:build !windows

package coordinator

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	// left are the places whose disk outlives their run, as when the agent
	// could not delete it.
	left map[string]bool
	// cleaned are the places the agent was asked to clean again, and asks
	// counts the times it was asked for its machines' disks.
	cleaned []string
	asks    int
	log     *bytes.Buffer
}

func newGuarded(t *testing.T, line int) *guarded {
	t.Helper()
	return newGuardedOn(t, guardMac(t.TempDir(), line), loadFixture(t, "waiting-jobs.json"))
}

func newGuardedOn(t *testing.T, cfg *config.Config, f fixture) *guarded {
	t.Helper()
	g := &guarded{harness: newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{}),
		disk: &diskAgent{}, left: map[string]bool{}, log: &bytes.Buffer{}}
	g.now = f.Now
	g.serve(g.svc)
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

// serve has svc read and clean g's Mac.
func (g *guarded) serve(svc *Service) {
	g.svc = svc
	svc.now = func() time.Time { return g.now }
	svc.Log = slog.New(slog.NewTextHandler(g.log, nil))
	svc.Reach = nil
	svc.DiskReader = g.disk.read
	svc.VMDiskReader = func(context.Context, config.Machine) (map[string]agent.VMDisk, error) {
		g.asks++
		disks := maps.Clone(g.vms)
		maps.DeleteFunc(disks, func(id string, _ agent.VMDisk) bool { return !held(g.t, g.cfg, id) && !g.left[id] })
		return disks, g.vmErr
	}
	svc.PlaceCleaner = func(_ context.Context, m config.Machine, p config.Place) error {
		g.cleaned = append(g.cleaned, m.Name+" "+p.Provider+" "+p.ID)
		return errors.New("tart delete runner-up-" + p.ID + ": Operation not permitted")
	}
}

// restart is the coordinator started again on what it saved.
func (g *guarded) restart() {
	g.t.Helper()
	svc, err := NewService(g.cfg, g.svc.Log, g.launcher)
	if err != nil {
		g.t.Fatal(err)
	}
	g.serve(svc)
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

// begins is GitHub's message that runner started job of workflow run id, in the
// repository and scale set of run.
func (g *guarded) begins(run PlaceRun, runner, job string, id int64) {
	owner, repo, _ := strings.Cut(run.Repo, "/")
	g.svc.Handle(run.Target, run.Pool, &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{RunnerName: runner,
		JobMessageBase: scaleset.JobMessageBase{OwnerName: owner, RepositoryName: repo, JobDisplayName: job, WorkflowRunID: id}}}})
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
		{name: "the owner's borrows", started: stopLine, now: stopLine, silent: true, spoil: func(g *guarded) {
			for _, id := range []string{"mac-vm1", "mac-vm2"} {
				if err := updatePlaceRun(g.cfg, id, func(run *PlaceRun) { run.BorrowID = "request-" + id }); err != nil {
					g.t.Fatal(err)
				}
			}
		}},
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

// Intent (VISION.md: a running job keeps the setup it started with): a setup
// change of a place's provider while its job runs neither puts that job under
// the line, even with an old machine's disk still listed for the place, nor
// takes it out, and the stopped machine's disk is deleted as what it is.
func TestStopLineCoversAJobByTheProviderItStartedWith(t *testing.T) {
	for _, tc := range []struct{ started, now, stops, cleaned string }{
		{config.ProviderDocker, config.ProviderKVM, "mac-vm1", "mac tart mac-vm1"},
		{config.ProviderKVM, config.ProviderDocker, "mac-vm2", "mac kvm mac-vm2"},
	} {
		t.Run(tc.started+" now "+tc.now, func(t *testing.T) {
			dir := t.TempDir()
			with := func(provider string) *config.Config {
				cfg := guardMac(dir, stopLine)
				p := &cfg.Machines[0].Places[1]
				p.Provider, p.Image = provider, map[string]string{config.ProviderKVM: "/images/ubuntu.qcow2"}[provider]
				return cfg
			}
			g := newGuardedOn(t, with(tc.started), loadFixture(t, "waiting-jobs.json"))
			reload(t, g.svc, with(tc.now))
			g.left[tc.stops] = true
			g.fall(2000, 3000, 15000)
			g.pass()
			g.wantStopped("under the line", tc.stops)
			g.launcher.finish(t, tc.stops)
			g.pass()
			if !slices.Equal(g.cleaned, []string{tc.cleaned}) {
				t.Fatalf("cleaned %v, want %s once", g.cleaned, tc.cleaned)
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
	g.begins(run, run.RunnerName, run.JobName, 5151)
	g.begins(run, "runner-up-mac-vm1-9", "another job", 5151)
	g.begins(run, "runner-up-mac-vm1-9", run.JobName, 5152)
	if d := g.svc.diskStopped; len(d) != 1 || d[0].WorkflowRunID != 5151 {
		t.Fatalf("kept %+v, want the job of run 5151", d)
	}
	want := fmt.Sprintf("free disk 2000 MB, under the stop line 5120 MB, and it had written 15000 MB; run it again: gh run rerun 5151 --failed --repo %s", run.Repo)
	if line := g.svc.diskStopped[0].Line(); !strings.HasSuffix(line, want) {
		t.Fatalf("status says %q, want it to end %q", line, want)
	}
	g.begins(run, "runner-up-mac-vm1-10", run.JobName, 5151)
	if len(g.svc.diskStopped) != 0 {
		t.Fatalf("still marked once it ran again: %+v", g.svc.diskStopped)
	}
}

// Intent (README, "Free-disk stop line": status lists the lost job until a
// runner starts it again): the agent may take minutes to delete the stopped
// machine, and the job may run again elsewhere before the place lets go. It is
// then not listed at all, while another job, or another run's, changes nothing.
func TestALostJobThatRanAgainBeforeItsPlaceLetGoIsNotListed(t *testing.T) {
	for _, tc := range []struct {
		name, job string
		id        int64
		listed    int
	}{
		{"the job runs again", "", 5151, 0},
		{"another job of the run starts", "another job", 5151, 1},
		{"the job of another run starts", "", 5152, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuarded(t, stopLine)
			run, _ := readPlaceRun(g.cfg, "mac-vm2")
			g.begins(run, run.RunnerName, run.JobName, 5151)
			g.fall(2000, 3000, 15000)
			g.pass()
			g.wantStopped("under the line", "mac-vm2")
			g.begins(run, "runner-up-mac-vm1-9", cmp.Or(tc.job, run.JobName), tc.id)
			g.launcher.finish(t, "mac-vm2")
			g.svc.Tidy(context.Background())
			if len(g.svc.diskStopped) != tc.listed {
				t.Fatalf("lists %+v, want %d", g.svc.diskStopped, tc.listed)
			}
		})
	}
}

// Intent (README, "Free-disk stop line": while the agent still lists the
// stopped machine's disk, its place is cleaned again and no other job is
// stopped): an agent whose clean-up failed ends its place all the same, and a
// second job stopped then would be lost while the first one's space is still
// taken. A coordinator restart must not forget that.
func TestADiskThatWasNotDeletedCostsNoOtherJob(t *testing.T) {
	g := newGuarded(t, stopLine)
	g.left["mac-vm2"] = true
	g.fall(2000, 3000, 15000)
	g.pass()
	g.launcher.finish(t, "mac-vm2")
	wantCleaned := func(when string, times int) {
		t.Helper()
		g.wantStopped(when, "mac-vm2")
		if want := slices.Repeat([]string{"mac tart mac-vm2"}, times); !slices.Equal(g.cleaned, want) {
			t.Fatalf("%s: cleaned %v, want %v", when, g.cleaned, want)
		}
	}
	g.pass()
	wantCleaned("the disk is left", 1)
	g.svc.Place(context.Background())
	wantCleaned("another pass at the same moment", 1)
	g.pass()
	g.pass()
	wantCleaned("the disk is still left", 3)
	if n := strings.Count(g.log.String(), "could not be deleted"); n != 1 {
		t.Fatalf("logged %d times that the disk is left, want once:\n%s", n, g.log)
	}
	g.restart()
	g.pass()
	wantCleaned("after a restart", 4)

	delete(g.left, "mac-vm2")
	g.pass()
	wantCleaned("the disk is gone, with no reading since", 4)
	g.pass()
	g.wantStopped("a reading since is still low", "mac-vm2", "mac-vm1")
}

// Intent (README, "Free-disk stop line": the next job is stopped only after
// the first one's disk is gone): what the setup makes of the stopped place, or
// a run that only holds it, does not delete its disk. Only the agent no longer
// listing it, or a later job started there in a machine made anew, does. Until
// then the place is cleaned as it was when stopped, unless a live run there
// would be ended by it.
func TestAStoppedPlaceOwesItsDiskUntilItIsProvedGone(t *testing.T) {
	// change applies the setup with mac-vm2 as edit leaves it.
	change := func(g *guarded, edit func(*config.Config)) {
		next := guardMac(g.cfg.StateDir, stopLine)
		edit(next)
		reload(g.t, g.svc, next)
	}
	remove := func(c *config.Config) { c.Machines[0].Places = slices.Delete(c.Machines[0].Places, 1, 2) }
	// newRun has mac-vm2 take a waiting job.
	newRun := func(g *guarded) {
		g.disk.set(40960, nil)
		g.pass()
		if !held(g.t, g.cfg, "mac-vm2") {
			g.t.Fatal("no new job took mac-vm2")
		}
	}
	unlisted := func(g *guarded) {
		delete(g.left, "mac-vm2")
		delete(g.vms, "mac-vm2")
	}
	for _, tc := range []struct {
		name  string
		after func(*guarded)
		// cleans: the place is cleaned at every pass while it owes.
		cleans bool
		proof  func(*guarded)
		next   string
	}{
		{"it left the setup", func(g *guarded) { change(g, remove) }, true, unlisted, "mac-vm1"},
		{"it runs a job on another machine", func(g *guarded) {
			change(g, func(c *config.Config) {
				moved := c.Machines[0].Places[1]
				remove(c)
				c.Machines = append(c.Machines, config.Machine{Name: "mac2", SSH: []string{"ci@mac2"}, Places: []config.Place{moved}})
			})
			newRun(g)
			startedJob(g.t, g.cfg, "mac-vm2")
		}, true, unlisted, "mac-vm1"},
		{"it runs a job of another provider", func(g *guarded) {
			change(g, func(c *config.Config) {
				p := &c.Machines[0].Places[1]
				p.Provider, p.Image = config.ProviderHost, ""
			})
			newRun(g)
			startedJob(g.t, g.cfg, "mac-vm2")
			change(g, func(*config.Config) {})
		}, false, unlisted, "mac-vm1"},
		{"a borrow holds it", func(g *guarded) {
			newRun(g)
			if err := updatePlaceRun(g.cfg, "mac-vm2", func(run *PlaceRun) { run.BorrowID, run.Started = "request-1", true }); err != nil {
				g.t.Fatal(err)
			}
		}, false, unlisted, "mac-vm1"},
		{"a new run waits for its job", newRun, false, func(g *guarded) { startedJob(g.t, g.cfg, "mac-vm2") }, "mac-vm2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuarded(t, stopLine)
			g.left["mac-vm2"] = true
			g.fall(2000, 3000, 15000)
			g.pass()
			g.launcher.finish(t, "mac-vm2")
			g.pass()
			tc.after(g)
			asks, cleaned := g.asks, len(g.cleaned)
			g.fall(2000, 3000, 15000)
			for range 3 {
				g.pass()
			}
			g.wantStopped("the disk is not proved gone", "mac-vm2")
			if g.asks != asks+3 {
				t.Fatalf("asked for the disk %d times in 3 passes", g.asks-asks)
			}
			if tc.cleans {
				cleaned += 3
			}
			if want := slices.Repeat([]string{"mac tart mac-vm2"}, cleaned); !slices.Equal(g.cleaned, want) {
				t.Fatalf("cleaned %v, want %v", g.cleaned, want)
			}
			tc.proof(g)
			g.pass()
			g.wantStopped("the disk is gone, with no reading since", "mac-vm2")
			g.pass()
			g.wantStopped("a reading since is low", "mac-vm2", tc.next)
		})
	}
}

// Intent (README, "Free-disk stop line": while the agent still lists the
// stopped machine's disk, its place is cleaned again): that holds when the
// stopped job was the last one the line covered, when the owner then drops the
// line, and while free disk cannot be read. With no job to spare the machine is
// asked once a minute, and not while it rests or once the disk is gone.
func TestTheLastCoveredJobsDiskIsCleanedUntilItIsGone(t *testing.T) {
	for _, line := range []int{stopLine, 0} {
		t.Run(fmt.Sprintf("line then %d", line), func(t *testing.T) {
			g := newGuarded(t, stopLine)
			g.left["mac-vm2"] = true
			g.fall(2000, 3000, 15000)
			g.launcher.finish(t, "mac-vm1")
			g.pass()
			g.wantStopped("under the line", "mac-vm2")
			g.launcher.finish(t, "mac-vm2")
			if line == 0 {
				reload(t, g.svc, guardMac(g.cfg.StateDir, 0))
			}
			g.disk.set(0, errors.New("exit status 255"))
			g.asks = 0
			want := func(when string, asks, cleaned int) {
				t.Helper()
				if g.asks != asks || len(g.cleaned) != cleaned {
					t.Fatalf("%s: asked %d times and cleaned %v, want %d and %d", when, g.asks, g.cleaned, asks, cleaned)
				}
			}
			// Six passes are 54 seconds, and seven are 63.
			passes := func(n int) {
				for range n {
					g.pass()
				}
			}
			passes(1)
			want("the disk is left", 1, 1)
			passes(6)
			want("within the minute", 1, 1)
			passes(1)
			want("a minute later", 2, 2)
			g.svc.unreachable["mac"] = g.now
			passes(7)
			want("while the machine rests", 2, 2)
			delete(g.svc.unreachable, "mac")
			passes(1)
			want("the machine answers again", 3, 3)
			delete(g.left, "mac-vm2")
			passes(7)
			want("the disk is gone", 4, 3)
			passes(14)
			want("nothing is owed", 4, 3)
			g.wantStopped("in the end", "mac-vm2")
		})
	}
}

// A machine that leaves the setup is the owner's to clean: nothing is asked of
// it for the disk it owed, nor when it comes back.
func TestAMachineThatLeftTheSetupOwesNoDisk(t *testing.T) {
	g := newGuarded(t, stopLine)
	g.left["mac-vm2"] = true
	g.fall(2000, 3000, 15000)
	g.launcher.finish(t, "mac-vm1")
	g.pass()
	g.launcher.finish(t, "mac-vm2")
	g.pass()
	asks := g.asks
	next := guardMac(g.cfg.StateDir, stopLine)
	next.Machines[0].Name = "mac2"
	reload(t, g.svc, next)
	g.pass()
	reload(t, g.svc, guardMac(g.cfg.StateDir, stopLine))
	for range 7 {
		g.pass()
	}
	if g.asks != asks || len(g.cleaned) != 1 {
		t.Fatalf("asked %d more times and cleaned %v, want no more than the first", g.asks-asks, g.cleaned)
	}
}

// Intent (README, "Free-disk stop line": status names the command that runs
// the lost job again): GitHub may give an organization's runner a job of
// another repository than the one it was launched for. The lost job is the one
// that ran, whether GitHub names it before the stop or after, and it leaves
// the list once it runs again. Until GitHub names it there is no command.
func TestStoppedJobIsTheOneAnOrganizationsRunnerRan(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("named before the stop %v", before), func(t *testing.T) {
			f := loadFixture(t, "waiting-jobs.json")
			var suiteJob scaleset.JobMessageBase
			for i := range f.Messages {
				f.Messages[i].Repo = "octo-org"
				for _, j := range f.Messages[i].Message.JobAvailableMessages {
					j.OwnerName = "octo-org"
					if j.JobDisplayName == "suite" {
						suiteJob = j.JobMessageBase
					}
				}
			}
			suiteJob.MessageType = scaleset.MessageTypeJobStarted
			cfg := guardMac(t.TempDir(), stopLine)
			cfg.GitHub = config.GitHub{Orgs: []string{"octo-org"}}
			g := newGuardedOn(t, cfg, f)
			run, _ := readPlaceRun(g.cfg, "mac-vm2")
			if run.Repo != "octo-org/app" {
				t.Fatalf("mac-vm2's runner was launched for %s, want octo-org/app", run.Repo)
			}
			begins := func(runner string) {
				g.svc.Handle("octo-org", "ru-linux", &scaleset.RunnerScaleSetMessage{
					JobStartedMessages: []*scaleset.JobStarted{{RunnerName: runner, JobMessageBase: suiteJob}}})
			}
			if err := updatePlaceRun(g.cfg, "mac-vm2", func(r *PlaceRun) { r.RanJob = "suite" }); err != nil {
				t.Fatal(err)
			}
			if before {
				begins(run.RunnerName)
				if now, _ := readPlaceRun(g.cfg, "mac-vm2"); now.Repo != "octo-org/app" {
					t.Fatalf("the runner now reads as launched for %s", now.Repo)
				}
			}
			g.fall(2000, 3000, 15000)
			g.pass()
			g.launcher.finish(t, "mac-vm2")
			g.svc.Tidy(context.Background())
			if len(g.svc.diskStopped) != 1 {
				t.Fatalf("kept %+v, want one lost job", g.svc.diskStopped)
			}
			if before {
				for _, l := range strings.Split(g.log.String(), "\n") {
					if strings.Contains(l, "stop line") && strings.Contains(l, "mac-vm2") && !strings.Contains(l, "repo=octo-org/tool") {
						t.Fatalf("the log names another repository: %s", l)
					}
				}
			} else {
				if line := g.svc.diskStopped[0].Line(); strings.Contains(line, "gh run rerun") {
					t.Fatalf("status has a command before GitHub named the run: %s", line)
				}
				begins(run.RunnerName)
			}
			line := g.svc.diskStopped[0].Line()
			if !strings.HasPrefix(line, `stopped for disk octo-org/tool "suite" in mac-vm2 `) ||
				!strings.HasSuffix(line, "gh run rerun 39370000001 --failed --repo octo-org/tool") {
				t.Fatalf("status says %q", line)
			}
			begins("runner-up-mac-vm1-9")
			if len(g.svc.diskStopped) != 0 {
				t.Fatalf("still marked once it ran again: %+v", g.svc.diskStopped)
			}
		})
	}
}

// Intent (README, "Free-disk stop line" and "Free-disk floor"): a machine that
// rests because one runner could not reach it still runs its other jobs, and
// they still fill its disk. It is read for a job its line covers, for at most
// three seconds so that a machine really down holds up no other, and its
// answer does not end the rest. Without such a job it is not read.
func TestARestingMachineIsReadOnlyForItsStopLine(t *testing.T) {
	for _, line := range []int{stopLine, 0} {
		t.Run(fmt.Sprintf("line %d", line), func(t *testing.T) {
			g := newGuarded(t, line)
			g.launcher.cannotReach(t, "mac-real")
			g.svc.Tidy(context.Background())
			rests, ok := g.svc.unreachable["mac"]
			if !ok {
				t.Fatal("the Mac does not rest")
			}
			var longest time.Duration
			g.svc.DiskReader = func(ctx context.Context, m config.Machine) (agent.Disk, error) {
				if until, ok := ctx.Deadline(); !ok {
					t.Error("the reading has no deadline")
				} else {
					longest = max(longest, time.Until(until))
				}
				return g.disk.read(ctx, m)
			}
			reads := g.disk.times()
			g.fall(2000, 3000, 15000)
			g.disk.set(0, errors.New("exit status 255"))
			g.pass()
			g.wantStopped("the reading failed")
			g.disk.set(2000, nil)
			g.pass()
			if line == 0 {
				g.wantStopped("no line covers its jobs")
				if n := g.disk.times() - reads; n != 0 {
					t.Fatalf("read %d times while it rests, want none", n)
				}
			} else {
				g.wantStopped("under the line", "mac-vm2")
				if longest > 3*time.Second {
					t.Fatalf("a reading may take %s, want at most 3s", longest)
				}
			}
			if at, ok := g.svc.unreachable["mac"]; !ok || !at.Equal(rests) {
				t.Fatalf("rests %v since %s, want still since %s", ok, at, rests)
			}
		})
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
