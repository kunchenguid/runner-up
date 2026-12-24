package coordinator

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"time"

	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
)

// A machine whose agent cannot be reached rests. Its place runner records it
// when ssh to the machine fails, which ssh says by exiting 255: the
// connection was refused, timed out or dropped. A reading of the machine's
// check that gets no answer records it too (refreshCheck). While a machine rests its
// free places take no job, so no job is acquired and no runner registered for
// them, and the job the runner was started for, waiting again, goes to
// another place. Every reachAskEvery the coordinator asks the machine's agent
// its version, which costs no call to GitHub; once it answers, the machine's
// places take jobs again.

// machines is what the coordinator knows of its machines beyond the setup:
// which rest because their agent could not be reached, which macOS VMs
// each Mac runs (vmlimit.go), the readings that gate placement
// (memfloor.go, diskfloor.go), and what each machine's own check says
// (check.go).
type machines struct {
	// unreachable are the resting machines, by name, with when each was found
	// unreachable, and reachAsked when each was last asked.
	unreachable map[string]time.Time
	reachAsked  map[string]time.Time
	// Reach asks a resting machine's agent for an answer; asking counts the
	// questions not yet answered.
	Reach  reacher
	asking sync.WaitGroup

	// VmReader, set when a place runs in tart, reads each Mac's running macOS
	// VMs; vms is the latest reading by machine, and vmsRead when it was
	// taken.
	VmReader vmReader
	vms      map[string][]string
	vmsRead  map[string]time.Time

	// MemReader, set while serving, reads the free memory of each machine
	// with a floor; Memory is the latest reading by machine.
	MemReader memReader
	Memory    map[string]MemoryReading

	// DiskReader, set while serving, reads free disk when it counts
	// (snapshot.countsDisk); Disk is the latest reading by machine.
	DiskReader diskReader
	Disk       map[string]DiskReading

	// VMDiskReader, set while serving, reads what each virtual machine wrote
	// on a machine under its stop line (diskstop.go). lowDiskSaid is what was
	// last logged of a machine there with nothing to stop, diskOwed the place
	// stopped there whose disk may still be there, which PlaceCleaner cleans
	// again, and diskGivenBack when such a disk was last known to be gone, all
	// by machine.
	VMDiskReader  vmDiskReader
	PlaceCleaner  placeCleaner
	lowDiskSaid   map[string]string
	diskOwed      map[string]*DiskOwed
	diskGivenBack map[string]time.Time

	// CheckReader, set while serving, reads the check of each machine that
	// keeps one; Checks is the latest reading by machine, and checkSaid what
	// was last logged of it.
	CheckReader checkReader
	Checks      map[string]CheckReading
	checkSaid   map[string]string

	// StatusReader, set while serving, reads GitHub's status for a setup that
	// holds starts for an outage (outage.go); Outage is the latest reading.
	StatusReader statusReader
	Outage       OutageReading
}

func newMachines() machines {
	return machines{
		unreachable: map[string]time.Time{},
		reachAsked:  map[string]time.Time{},
		Reach:       ReachAgent,
		vms:         map[string][]string{},
		vmsRead:     map[string]time.Time{},
		Memory:      map[string]MemoryReading{},
		Disk:        map[string]DiskReading{},

		lowDiskSaid:   map[string]string{},
		diskOwed:      map[string]*DiskOwed{},
		diskGivenBack: map[string]time.Time{},
		Checks:        map[string]CheckReading{},
		checkSaid:     map[string]string{},
	}
}

// sshFailed is ssh's exit code when it could not reach the machine or lost
// it. The agent itself exits 0 to 4.
const sshFailed = 255

// reachAskEvery is how often the coordinator asks a resting machine's agent.
const reachAskEvery = time.Minute

// reacher asks machine m's agent for an answer.
type reacher func(ctx context.Context, m config.Machine) error

// ReachAgent asks machine m's agent its version.
func ReachAgent(ctx context.Context, m config.Machine) error {
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	argv := AgentCommand(m, "version")
	if out, err := exec.CommandContext(c, argv[0], argv[1:]...).CombinedOutput(); err != nil {
		return errors.New(agent.FirstLine(string(out), err))
	}
	return nil
}

// restLocked rests machine name from now, unless it rests already. Its agent
// is first asked after reachAskEvery.
func (s *Service) restLocked(name string) {
	if s.restingLocked(name) {
		return
	}
	now := s.now()
	s.unreachable[name] = now
	s.reachAsked[name] = now
	s.Log.Warn("the machine's agent could not be reached; its places take no jobs until it answers", "machine", name)
	s.saveLocked()
}

func (s *Service) restingLocked(name string) bool {
	_, ok := s.unreachable[name]
	return ok
}

// askRestingLocked asks each resting machine's agent, at most every
// reachAskEvery, in the background: Place never waits for an answer, and the
// first Place after one gives the machine's places jobs again. A machine
// still resting after a restart is asked at once.
func (s *Service) askRestingLocked(ctx context.Context) {
	if s.Reach == nil {
		return
	}
	now := s.now()
	for _, m := range s.Cfg.Machines {
		if !s.restingLocked(m.Name) || now.Sub(s.reachAsked[m.Name]) < reachAskEvery {
			continue
		}
		s.reachAsked[m.Name] = now
		s.asking.Add(1)
		go func() {
			defer s.asking.Done()
			err := s.Reach(ctx, m)
			s.mu.Lock()
			defer s.mu.Unlock()
			if err != nil {
				s.Log.Warn("the machine's agent still cannot be reached", "machine", m.Name, "err", err)
				return
			}
			if s.restingLocked(m.Name) {
				delete(s.unreachable, m.Name)
				s.Log.Info("the machine's agent answers again; its places take jobs", "machine", m.Name)
				s.saveLocked()
			}
		}()
	}
}
