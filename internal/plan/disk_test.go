package plan

import (
	"fmt"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/config"
)

// Intent (README, "Free-disk floor", diskMB; a publishing release's two Mac
// jobs started a second apart on one reading and ran its disk out): in one
// plan, the jobs given places on a machine whose free disk counts never need
// together more than that machine's headroom says its new jobs may still
// need, and none start on a machine whose headroom is below zero, as under
// its floor or without a fresh reading.
//
// A bounded check: every case of two machines with two places each, each
// place serving pool a, pool b or both, each machine's disk headroom
// uncounted or one of -1, 0, 3, 7 and 10 MB, pool a needing 0, 3 or 7 MB and
// pool b 0 or 4 MB, and every line of up to three waiting jobs of those
// pools. Cores and memory always fit, so only disk holds a job back.
func TestPlanNeverGivesAMachineMoreDiskThanItsHeadroom(t *testing.T) {
	now := time.Date(2026, 12, 23, 17, 16, 19, 0, time.UTC)
	machines := []string{"m1", "m2"}
	servings := [][]string{{"a"}, {"b"}, {"a", "b"}}
	const uncounted = -1 << 30
	headrooms := []int{uncounted, -1, 0, 3, 7, 10}
	needsA, needsB := []int{0, 3, 7}, []int{0, 4}
	var lines [][]string
	for n := range 4 {
		var grow func(prefix []string)
		grow = func(prefix []string) {
			if len(prefix) == n {
				lines = append(lines, append([]string(nil), prefix...))
				return
			}
			for _, pool := range []string{"a", "b"} {
				grow(append(prefix, pool))
			}
		}
		grow(nil)
	}

	cases := 0
	for serve := range len(servings) * len(servings) * len(servings) * len(servings) {
		var places []PlaceView
		for i, k := 0, serve; i < 4; i, k = i+1, k/len(servings) {
			m := machines[i/2]
			places = append(places, PlaceView{Place: config.Place{ID: fmt.Sprintf("%s-%d", m, i%2+1), Machine: m,
				Pools: servings[k%len(servings)], Cores: 1, MemoryMB: 1024}})
		}
		for _, h1 := range headrooms {
			for _, h2 := range headrooms {
				headroom := map[string]Headroom{}
				for m, h := range map[string]int{"m1": h1, "m2": h2} {
					hr := Headroom{Cores: 64}
					if h != uncounted {
						hr.Disk, hr.DiskMB = true, h
					}
					headroom[m] = hr
				}
				for _, needA := range needsA {
					for _, needB := range needsB {
						need := map[string]int{"a": needA, "b": needB}
						for _, line := range lines {
							var jobs []Job
							for i, pool := range line {
								jobs = append(jobs, Job{Target: "octo-org/app", Repo: "octo-org/app", Pool: pool, RequestID: int64(i + 1),
									Name: fmt.Sprintf("job %d", i+1), QueueTime: now.Add(time.Duration(i) * time.Second), DiskMB: need[pool]})
							}
							cases++
							given := map[string]int{}
							started := map[string]int{}
							for _, a := range Plan(jobs, places, headroom, nil, now) {
								given[a.Place.Machine] += a.Job.DiskMB
								started[a.Place.Machine]++
							}
							for _, m := range machines {
								h := headroom[m]
								if h.Disk && started[m] > 0 && given[m] > h.DiskMB {
									t.Fatalf("%d jobs needing %d MB together started on %s with %d MB of disk headroom\nplaces %v\njobs %v",
										started[m], given[m], m, h.DiskMB, places, jobs)
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d cases", cases)
}

// Intent (README, "Free-disk floor": the first-ranked job waiting for disk
// keeps room on one machine, "so they do not take the space it waits for"):
// a release build first in line that does not fit the Mac's free disk keeps
// a job behind it from starting there, though that job needs no disk of its
// own; a machine with room for the build starts it.
func TestAJobWaitingForDiskKeepsItsRoom(t *testing.T) {
	now := time.Date(2026, 12, 23, 17, 16, 19, 0, time.UTC)
	places := []PlaceView{
		{Place: config.Place{ID: "mac-vm1", Machine: "mac", Pools: []string{"ru-mac-release-build"}, Cores: 4, MemoryMB: 16384}},
		{Place: config.Place{ID: "mac-real", Machine: "mac", Pools: []string{"ru-mac-light"}, Cores: 4, MemoryMB: 9216}},
	}
	jobs := []Job{
		{Target: "octo-org/app", Repo: "octo-org/app", Pool: "ru-mac-release-build", RequestID: 1, Name: "Build signed test copies (Mac)",
			QueueTime: now.Add(-time.Minute), DiskMB: 20480},
		{Target: "octo-org/app", Repo: "octo-org/app", Pool: "ru-mac-light", RequestID: 2, Name: "light checks", QueueTime: now},
	}
	// 14620 MB free under a 14336 MB floor leaves 284 MB for new jobs.
	headroom := map[string]Headroom{"mac": {Cores: 12, MemoryMB: 52224, Memory: true, Disk: true, DiskMB: 14620 - 14336}}
	if got := Plan(jobs, places, headroom, nil, now); len(got) != 0 {
		t.Fatalf("with the build waiting for disk, the plan started %v", got)
	}
	headroom["mac"] = Headroom{Cores: 12, MemoryMB: 52224, Memory: true, Disk: true, DiskMB: 20480}
	got := Plan(jobs, places, headroom, nil, now)
	if len(got) != 2 || got[0].Place.ID != "mac-vm1" || got[1].Place.ID != "mac-real" {
		t.Fatalf("with room for the build, the plan gave %v, want the build on mac-vm1 and the light checks on mac-real", got)
	}
}
