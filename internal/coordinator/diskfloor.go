package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"time"

	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
)

// A machine may keep a floor of free disk (config.Machine.MinFreeDiskMB), so
// a job never starts on a machine whose disk is nearly full: a VM clone or a
// job's work folder that runs out of room fails, and the machine's owner
// runs out with it. Before a place there starts, the coordinator holds the
// machine's latest reading of its free disk against the floor: a place
// starts only while
//
//	free disk >= floor
//
// Unlike memory, a place reserves no disk, so the floor holds only new
// starts: places already running keep writing, and the floor must leave
// room for what the jobs that may start together will write. Below the
// floor the place is busy, so the job waits at GitHub holding nothing. A
// missing, failed or stale reading keeps the machine's places waiting until
// one succeeds, as the free-memory floor does (memfloor.go), on the same
// cadence.

// diskReader reads machine m's free disk.
type diskReader func(ctx context.Context, m config.Machine) (agent.Disk, error)

// DiskReading is the latest reading of a machine's free disk, kept in the
// state file so runner-up status can say why a place waits.
type DiskReading struct {
	// At is when the reading was asked for.
	At time.Time `json:"at"`
	agent.Disk
	// Err says why there is no reading.
	Err string `json:"err,omitempty"`
}

// ReadDisk asks machine m's agent its free disk.
func ReadDisk(ctx context.Context, m config.Machine) (agent.Disk, error) {
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	argv := AgentCommand(m, "agent", "disk")
	out, err := exec.CommandContext(c, argv[0], argv[1:]...).Output()
	if err != nil {
		return agent.Disk{}, fmt.Errorf("%v %s", err, agent.FirstLine(StderrOf(err), nil))
	}
	var d agent.Disk
	if err := json.Unmarshal(out, &d); err != nil {
		return agent.Disk{}, fmt.Errorf("unreadable answer: %w", err)
	}
	return d, nil
}

// refreshDisk reads the free disk of every machine with a floor and a free
// place, at most every memReadEvery each, outside the queue lock, all at
// once within memReadBudget. It logs a reading that fails, once until it
// fails differently or succeeds again, and the floor holding a machine's
// places back, once until the machine reads above it again.
func (s *Service) refreshDisk(ctx context.Context) {
	if s.DiskReader == nil {
		return
	}
	s.mu.Lock()
	// A machine the setup no longer gives a floor keeps no reading.
	maps.DeleteFunc(s.Disk, func(name string, _ DiskReading) bool { return s.Cfg.Machine(name).MinFreeDiskMB == 0 })
	now := s.now()
	var due []config.Machine
	for _, m := range s.Cfg.Machines {
		if m.MinFreeDiskMB == 0 || now.Sub(s.Disk[m.Name].At) < memReadEvery || s.restingLocked(m.Name) {
			continue
		}
		if slices.ContainsFunc(m.Places, func(p config.Place) bool { return !s.runnerAlive(p.ID) }) {
			due = append(due, m)
		}
	}
	s.mu.Unlock()
	if len(due) == 0 {
		return
	}
	got := readAtOnce(ctx, due, memReadBudget, s.DiskReader)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range due {
		r, last := got[m.Name], s.Disk[m.Name]
		read := DiskReading{At: now, Disk: r.value}
		under := read.FreeMB < m.MinFreeDiskMB
		wasUnder := last.Err == "" && !last.At.IsZero() && last.FreeMB < m.MinFreeDiskMB
		switch {
		case r.err != nil:
			read = DiskReading{At: now, Err: r.err.Error()}
			if read.Err != last.Err {
				s.Log.Warn("could not read the machine's free disk; its places wait until a reading succeeds",
					"machine", m.Name, "err", r.err)
			}
		case under && !wasUnder:
			s.Log.Warn("the machine's free disk is under its floor; its places wait",
				"machine", m.Name, "freeMB", read.FreeMB, "floorMB", m.MinFreeDiskMB, "path", read.Path)
		case !under && wasUnder:
			s.Log.Info("the machine's free disk is back over its floor", "machine", m.Name, "freeMB", read.FreeMB, "floorMB", m.MinFreeDiskMB)
		case !under && last.Err != "":
			s.Log.Info("the machine's free disk reads again", "machine", m.Name, "freeMB", read.FreeMB)
		}
		s.Disk[m.Name] = read
	}
}

// underDiskFloor says why no place on machine m starts under its free-disk
// floor, or "" when one may or the machine keeps no floor.
func (v *snapshot) underDiskFloor(m config.Machine) string {
	if m.MinFreeDiskMB == 0 {
		return ""
	}
	r, ok := v.s.Disk[m.Name]
	switch {
	case !ok:
		return "free disk not read yet"
	case r.Err != "":
		return "free disk unread: " + r.Err
	case v.s.now != nil && v.s.now().Sub(r.At) > memReadStale():
		return "free disk not read since " + r.At.Format(time.RFC3339)
	case r.FreeMB < m.MinFreeDiskMB:
		return fmt.Sprintf("free disk %d MB at %s, under the floor %d MB", r.FreeMB, r.Path, m.MinFreeDiskMB)
	}
	return ""
}
