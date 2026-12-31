package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
)

// The free-disk floor's user contract is in README.md, "Free-disk floor".
// Missing, failed or stale readings fail closed, using the free-memory
// reader's cadence and freshness bounds (memfloor.go). A place starts only
// while
//
//	free disk >= floor + what its machine's running places need + the job's pool's diskMB
//
// A running place's need is its pool's diskMB frozen at launch (PlaceRun.DiskMB)
// and held whole until it ends: the agent reads one volume, not what each job
// has written, so a job's own writes are not told apart from what it may still
// write. The floor only gates new starts; a machine's stop line, when set, acts
// on running jobs by the same reading (diskstop.go).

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

// restingReadBudget is memReadBudget for a resting machine, which may be down:
// placement on the others waits no longer than this for it.
const restingReadBudget = 3 * time.Second

// readDisksAtOnce is readAtOnce with memReadBudget for the machines of due that
// answer, and restingReadBudget for those in resting.
func readDisksAtOnce[T any](ctx context.Context, due []config.Machine, resting map[string]time.Time,
	read func(context.Context, config.Machine) (T, error)) map[string]machineReading[T] {
	var up, rest []config.Machine
	for _, m := range due {
		if _, ok := resting[m.Name]; ok {
			rest = append(rest, m)
		} else {
			up = append(up, m)
		}
	}
	rested := make(chan map[string]machineReading[T], 1)
	go func() { rested <- readAtOnce(ctx, rest, restingReadBudget, read) }()
	got := readAtOnce(ctx, up, memReadBudget, read)
	maps.Copy(got, <-rested)
	return got
}

// refreshDisk reads the free disk of every machine whose free disk counts
// (snapshot.countsDisk) and that has a free place, at most every
// memReadEvery each, or that runs a job its stop line covers, at most every
// guardReadEvery (diskstop.go), outside the queue lock, all at once
// (readDisksAtOnce). A resting machine is read only for its stop line, which
// neither ends nor extends its rest. It logs a reading that fails, once until it fails
// differently or succeeds again, and the floor holding a machine's places
// back, once until the machine reads above it again.
func (s *Service) refreshDisk(ctx context.Context) {
	if s.DiskReader == nil {
		return
	}
	s.mu.Lock()
	v := s.snapshotLocked()
	// A machine whose free disk no longer counts keeps no reading.
	maps.DeleteFunc(s.Disk, func(name string, _ DiskReading) bool { return !v.countsDisk(s.Cfg.Machine(name)) })
	now, resting := s.now(), maps.Clone(s.unreachable)
	var due []config.Machine
	for _, m := range s.Cfg.Machines {
		age := now.Sub(s.Disk[m.Name].At)
		if !v.countsDisk(m) || age < guardReadEvery {
			continue
		}
		if v.diskGuarded(m) || age >= memReadEvery && !s.restingLocked(m.Name) && slices.ContainsFunc(m.Places, func(p config.Place) bool { return !s.runnerAlive(p.ID) }) {
			due = append(due, m)
		}
	}
	s.mu.Unlock()
	if len(due) == 0 {
		return
	}
	got := readDisksAtOnce(ctx, due, resting, s.DiskReader)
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

// diskFloor is machine m's latest free-disk reading against what its
// places need, leaving out place except.
type diskFloor struct {
	free int
	path string
	// held is what the machine's running places need (PlaceRun.DiskMB).
	held int
	// unread says why there is no reading; unreadPlain omits ssh/agent errors.
	unread      string
	unreadPlain string
}

func (v *snapshot) diskFloor(m config.Machine, except string) diskFloor {
	r, ok := v.s.Disk[m.Name]
	switch {
	case !ok:
		return diskFloor{unread: "free disk not read yet", unreadPlain: "free disk not read yet"}
	case r.Err != "":
		return diskFloor{unread: "free disk unread: " + r.Err, unreadPlain: "free disk unread"}
	case v.s.now != nil && v.s.now().Sub(r.At) > memReadStale():
		msg := "free disk not read since " + r.At.Format(time.RFC3339)
		return diskFloor{unread: msg, unreadPlain: msg}
	}
	f := diskFloor{free: r.FreeMB, path: r.Path}
	for _, q := range v.livePlaces(m.Name, except) {
		f.held += v.diskHeld(q)
	}
	return f
}

// countsDisk says whether machine m's free disk holds its places back: the
// setup counts it (config.Config.CountsDisk), or one of its running places
// still holds a need the setup has since dropped.
func (v *snapshot) countsDisk(m config.Machine) bool {
	return v.s.Cfg.CountsDisk(m) ||
		slices.ContainsFunc(v.livePlaces(m.Name, ""), func(q config.Place) bool { return v.diskHeld(q) > 0 })
}

// diskHeld is the free disk running place q needs, frozen in its place.json
// at launch. Until that can be read, the place holds the most any of its
// pools needs, so an unreadable record never frees disk a job may write.
func (v *snapshot) diskHeld(q config.Place) int {
	if st := v.place(q.ID); st.hasRun {
		return st.run.DiskMB
	}
	most := 0
	for _, l := range q.Pools {
		most = max(most, v.s.Cfg.PoolDiskMB(l))
	}
	return most
}

// left is what a new job may still need under the floor; below zero when
// none may, as without a reading.
func (f diskFloor) left(floor int) int {
	if f.unread != "" {
		return -1
	}
	return f.free - floor - f.held
}

// underDiskFloor says why a job whose pool needs diskMB does not start on
// machine m, beside its places but except, or "" when it may or the
// machine's free disk does not count. plain omits paths and ssh/agent errors.
func (v *snapshot) underDiskFloor(m config.Machine, except string, diskMB int) (detail, plain string) {
	if !v.countsDisk(m) {
		return "", ""
	}
	f := v.diskFloor(m, except)
	if f.unread != "" {
		return f.unread, f.unreadPlain
	}
	if diskMB <= f.left(m.MinFreeDiskMB) {
		return "", ""
	}
	var under []string
	if m.MinFreeDiskMB > 0 {
		under = append(under, fmt.Sprintf("the floor %d MB", m.MinFreeDiskMB))
	}
	if f.held > 0 {
		under = append(under, fmt.Sprintf("%d MB its places reserve", f.held))
	}
	if diskMB > 0 {
		under = append(under, fmt.Sprintf("%d MB for this job", diskMB))
	}
	need := strings.Join(under, " + ")
	return fmt.Sprintf("free disk %d MB at %s, under %s", f.free, f.path, need),
		fmt.Sprintf("free disk %d MB, under %s", f.free, need)
}
