//go:build !windows

package coordinator

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
)

// Intent (VISION.md: "a running job keeps the setup and reservation it
// started with"): a place a setup change moves while its job runs is still
// judged by the check of the machine the job runs on.
func TestMovedPlaceIsStoppedOnlyByItsOwnMachinesCheck(t *testing.T) {
	dir := t.TempDir()
	box1 := config.Place{ID: "box-1", Provider: config.ProviderDocker, Pools: []string{"ru-linux"}, Cores: 2, MemoryMB: 4096}
	setup := func(boxPlaces, bigPlaces []config.Place) *config.Config {
		machine := func(name string, places []config.Place) config.Machine {
			return config.Machine{Name: name, SSH: []string{"ci@" + name}, CheckMaxAgeSeconds: 600,
				StopWhenCheckFails: true, Places: places}
		}
		return &config.Config{StateDir: dir, GitHub: config.GitHub{Repos: []string{"octo-org/app"}},
			Pools: []config.Pool{{Label: "ru-linux"}}, Machines: []config.Machine{machine("box", boxPlaces), machine("big", bigPlaces)}}
	}
	launcher := newFakeLauncher()
	f := loadFixture(t, "waiting-jobs.json")
	h := newHarness(t, setup([]config.Place{box1}, nil), launcher, map[string]*fakeSet{})
	h.now = f.Now
	failing := map[string]bool{}
	h.svc.CheckReader = func(_ context.Context, m config.Machine) (agent.Check, error) {
		return agent.Check{Recorded: true, Pass: !failing[m.Name]}, nil
	}
	h.feedRange(f, 0, 1)
	h.want(map[string]string{"box-1": verify})
	startedJob(t, h.cfg, "box-1")
	reload(t, h.svc, setup(nil, []config.Place{box1}))

	failing["big"] = true
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	if len(launcher.stopped) != 0 {
		t.Fatalf("the check of the machine box-1 moved to ended its job: stopped %v", launcher.stopped)
	}
	failing["big"], failing["box"] = false, true
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	if !slices.Equal(launcher.stopped, []string{"box-1"}) {
		t.Fatalf("stopped %v, want box-1, whose job runs on the machine that fails", launcher.stopped)
	}
}

// Intent (README, "Machine check": the job stops even when GitHub cannot be
// asked): a failed check ends an opted-in machine's job whose scale set has no
// open session, and the runner is removed at GitHub once a session opens. A
// runner still waiting for a job keeps its place meanwhile (VISION.md: a runner
// leaves its scale set before it stops), since GitHub can still give it one.
func TestFailedCheckStopsAJobWhoseScaleSetHasNoSession(t *testing.T) {
	cfg := &config.Config{StateDir: t.TempDir(), GitHub: config.GitHub{Repos: []string{"octo-org/app"}},
		Pools: []config.Pool{{Label: "ru-linux"}},
		Machines: []config.Machine{{Name: "box", SSH: []string{"ci@box"}, CheckMaxAgeSeconds: 600, StopWhenCheckFails: true,
			Places: []config.Place{{ID: "box-1", Provider: config.ProviderDocker, Pools: []string{"ru-linux"}, Cores: 2, MemoryMB: 4096}}}}}
	launcher := newFakeLauncher()
	f := loadFixture(t, "waiting-jobs.json")
	h := newHarness(t, cfg, launcher, map[string]*fakeSet{})
	h.now = f.Now
	pass := true
	h.svc.CheckReader = func(context.Context, config.Machine) (agent.Check, error) {
		return agent.Check{Recorded: true, Pass: pass}, nil
	}
	h.feedRange(f, 0, 1)
	h.want(map[string]string{"box-1": verify})
	run, _ := readPlaceRun(h.cfg, "box-1")
	set := h.sets[setKey("octo-org/app", "ru-linux")]
	h.svc.RemoveSet("octo-org/app", "ru-linux", set)

	pass = false
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	if len(launcher.stopped) != 0 {
		t.Fatalf("stopped %v, a runner still registered and waiting for a job", launcher.stopped)
	}
	startedJob(t, h.cfg, "box-1")
	for range 2 {
		h.now = h.now.Add(time.Minute)
		h.svc.Place(context.Background())
	}
	if !slices.Equal(launcher.stopped, []string{"box-1"}) {
		t.Fatalf("stopped %v, want box-1 once", launcher.stopped)
	}
	launcher.finish(t, "box-1")
	h.svc.Tidy(context.Background())
	if len(set.removed) != 0 {
		t.Fatalf("removed %v through a closed session", set.removed)
	}
	h.svc.AddSet("octo-org/app", "ru-linux", set)
	h.svc.Tidy(context.Background())
	if !slices.Equal(set.removed, []int64{int64(run.RunnerID)}) {
		t.Fatalf("removed %v once a session opened, want runner %d", set.removed, run.RunnerID)
	}
}

// Intent (README, "Machine check": a passing machine takes jobs): another
// Mac that keeps no check and is slow to say which VMs it runs does not age a
// checked machine's reading past use.
func TestSlowMacWithoutACheckLeavesCheckedMachinesTakingJobs(t *testing.T) {
	cfg := &config.Config{StateDir: t.TempDir(), GitHub: config.GitHub{Repos: []string{"octo-org/app"}},
		Pools: []config.Pool{{Label: "ru-linux"}, {Label: "ru-mac"}},
		Machines: []config.Machine{
			{Name: "box", SSH: []string{"ci@box"}, CheckMaxAgeSeconds: 600, Places: []config.Place{
				{ID: "box-1", Provider: config.ProviderDocker, Pools: []string{"ru-linux"}, Cores: 2, MemoryMB: 4096}}},
			{Name: "mac", SSH: []string{"ci@mac"}, Places: []config.Place{
				{ID: "mac-1", Provider: config.ProviderTart, Pools: []string{"ru-mac"}, Cores: 2, MemoryMB: 4096,
					Image: "ghcr.io/cirruslabs/macos-sequoia-base:latest"}}},
		}}
	f := loadFixture(t, "waiting-jobs.json")
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	h.now = f.Now
	h.svc.CheckReader = func(context.Context, config.Machine) (agent.Check, error) {
		return agent.Check{Recorded: true, Pass: true}, nil
	}
	// The Mac answers only once the whole of ReadVMs' wait has passed.
	h.svc.VmReader = func(context.Context, config.Machine) ([]string, error) {
		h.now = h.now.Add(vmReadBudget + time.Second)
		return nil, errNoAnswer
	}
	h.feedRange(f, 0, 1)
	h.want(map[string]string{"box-1": verify})
}
