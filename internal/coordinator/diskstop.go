package coordinator

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"time"

	"github.com/actions/scaleset"
	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
)

// The stop line's user contract is in README.md, "Free-disk stop line". The
// free-disk floor holds back starts, but a virtual machine already running
// goes on filling its machine's disk, and a full disk takes down everything
// on it. A machine that opts in (config.Machine.StopBelowFreeDiskMB) gives up
// one job instead. The agent deletes a stopped machine's disk before it lets
// go of the place, but may fail to, so the place owes its disk until the agent
// no longer lists it (DiskOwed). The next stop waits for that and for a reading
// taken since: a reading from before would cost a second job for space already
// on its way back.

// guardReadEvery is how often a machine whose running job a stop line covers
// is read. It is under the serve loop's default tick, which memReadEvery
// equals, so a pass that comes a moment early does not leave the disk unread
// for two ticks.
const guardReadEvery = memReadEvery - time.Second

// diskStopAsk is how long GitHub gets to answer for a runner still waiting
// for its job, before the next largest machine is tried.
const diskStopAsk = 5 * time.Second

// placeCleaner has machine m's agent remove anything left of place p.
type placeCleaner func(ctx context.Context, m config.Machine, p config.Place) error

// vmDiskReader reads what each place's virtual machine on machine m wrote.
type vmDiskReader func(ctx context.Context, m config.Machine) (map[string]agent.VMDisk, error)

// ReadVMDisks asks machine m's agent.
func ReadVMDisks(ctx context.Context, m config.Machine) (map[string]agent.VMDisk, error) {
	argv := AgentCommand(m, "agent", "vm-disks")
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
	if err != nil {
		return nil, fmt.Errorf("%v %s", err, agent.FirstLine(StderrOf(err), nil))
	}
	var disks map[string]agent.VMDisk
	if err := json.Unmarshal(out, &disks); err != nil {
		return nil, fmt.Errorf("unreadable answer: %w", err)
	}
	return disks, nil
}

// DiskOwed is a place stopped under its machine's stop line whose disk is not
// known to be gone.
type DiskOwed struct {
	Place config.Place `json:"place"`
	// Runner is the stopped one.
	Runner string `json:"runner"`
	// asked is when the agent was last asked for the disk, and said whether
	// it was logged that the disk is still there.
	asked time.Time
	said  bool
}

// DiskStop is why a runner was stopped, kept in its place.json.
type DiskStop struct {
	At        time.Time `json:"at"`
	FreeMB    int       `json:"freeMB"`
	LineMB    int       `json:"lineMB"`
	WrittenMB int       `json:"writtenMB"`
	// LostJob: the runner had a job GitHub had not finished, which has to run
	// again. Without one, the job waits again by itself.
	LostJob bool `json:"lostJob,omitempty"`
}

// DiskStopped is a job lost to a stop line, kept until a runner starts it
// again or for as long as logs are.
type DiskStopped struct {
	DiskStop
	Place   string `json:"place"`
	Machine string `json:"machine"`
	Runner  string `json:"runner"`
	// Repo and Job are the ones the runner was launched for until GitHub has
	// named the run, and WorkflowRunID is zero until then.
	Repo          string `json:"repo"`
	Job           string `json:"job"`
	WorkflowRunID int64  `json:"workflowRunId,omitempty"`
}

// Line words d for runner-up status.
func (d DiskStopped) Line() string {
	again := "run it again"
	if d.WorkflowRunID > 0 {
		again += ": gh run rerun " + strconv.FormatInt(d.WorkflowRunID, 10) + " --failed --repo " + d.Repo
	}
	return fmt.Sprintf("stopped for disk %s %q in %s at %s: free disk %d MB, under the stop line %d MB, and it had written %d MB; %s",
		d.Repo, d.Job, d.Place, d.At.Local().Format(time.RFC3339), d.FreeMB, d.LineMB, d.WrittenMB, again)
}

// guardedRun is a running place as the stop line sees it.
type guardedRun struct {
	place config.Place
	run   PlaceRun
	// lineMB is the line that covers it, or zero for none.
	lineMB int
	// ending: it was told to stop, so its disk is on its way back.
	ending bool
	// disk is its virtual machine's; hasDisk says one was read.
	disk    agent.VMDisk
	hasDisk bool
}

// stopOrder lists the runs a machine's stop line may stop, the one to stop
// first: those it covers, on a volume read under it, whose disk gives space
// back, by the most given back. While any run is ending there is none.
func stopOrder(runs []guardedRun) []guardedRun {
	var out []guardedRun
	for _, r := range runs {
		if r.ending {
			return nil
		}
		if r.lineMB > 0 && r.hasDisk && r.disk.FreeMB < r.lineMB && r.disk.WrittenMB > 0 {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b guardedRun) int { return cmp.Compare(b.disk.WrittenMB, a.disk.WrittenMB) })
	return out
}

// guardedRuns reads machine m's running places for its stop line. The line
// is the lower of the setup's now and the one the job started under, so a
// setup change can spare a running job but never cost it. A borrow is the
// owner's own command, and no line covers it.
func (v *snapshot) guardedRuns(m config.Machine) []guardedRun {
	var out []guardedRun
	for _, p := range v.livePlaces(m.Name, "") {
		st := v.place(p.ID)
		if !st.hasRun {
			continue
		}
		r := guardedRun{place: p, run: st.run,
			ending: st.run.DiskStop != nil || st.run.LimitSeconds > 0 || v.s.stopping[st.run.RunnerName] || v.s.givenUp[st.run.RunnerName]}
		if st.run.BorrowID == "" && p.VMDisk() {
			r.lineMB = min(m.StopBelowFreeDiskMB, st.run.StopBelowFreeDiskMB)
		}
		out = append(out, r)
	}
	return out
}

func (v *snapshot) diskGuarded(m config.Machine) bool {
	return m.StopBelowFreeDiskMB > 0 && slices.ContainsFunc(v.guardedRuns(m), func(r guardedRun) bool { return r.lineMB > 0 })
}

// endLowDisk stops, on each machine whose free disk was read under its stop
// line, the one job whose virtual machine wrote the most, and none while the
// last one stopped there owes its disk. It is called with pass held, and calls
// out with mu let go.
func (s *Service) endLowDisk(ctx context.Context) {
	if s.VMDiskReader == nil {
		return
	}
	s.mu.Lock()
	v, now, resting := s.snapshotLocked(), s.now(), maps.Clone(s.unreachable)
	runs, owed := map[string][]guardedRun{}, map[string]config.Place{}
	var due []config.Machine
	for _, m := range s.Cfg.Machines {
		r, ok := s.Disk[m.Name]
		if !ok || r.Err != "" || now.Sub(r.At) > memReadStale() {
			continue
		}
		low := r.FreeMB < m.StopBelowFreeDiskMB
		if !low {
			delete(s.lowDiskSaid, m.Name)
		}
		if !low && s.diskOwed[m.Name] == nil {
			continue
		}
		on := v.guardedRuns(m)
		if slices.ContainsFunc(on, func(r guardedRun) bool { return r.ending }) {
			continue
		}
		if v.diskGuarded(m) && s.owesDiskLocked(v, m) {
			if o := s.diskOwed[m.Name]; !v.place(o.Place.ID).alive && now.Sub(o.asked) >= guardReadEvery {
				o.asked = now
				owed[m.Name] = o.Place
				due = append(due, m)
			}
			continue
		}
		if back, ok := s.diskGivenBack[m.Name]; !low || ok && r.At.Sub(back) < guardReadEvery {
			continue
		}
		runs[m.Name] = on
		if v.diskGuarded(m) {
			due = append(due, m)
		} else {
			s.sayLowDiskLocked(m, "it runs no job in a virtual machine that started under a stop line")
		}
	}
	s.mu.Unlock()
	if len(due) == 0 {
		return
	}
	got := readDisksAtOnce(ctx, due, resting, s.VMDiskReader)
	var left []config.Machine
	for _, m := range due {
		read := got[m.Name]
		if read.err != nil {
			s.mu.Lock()
			s.sayLowDiskLocked(m, "what its virtual machines wrote could not be read: "+read.err.Error())
			s.mu.Unlock()
			continue
		}
		if p, ok := owed[m.Name]; ok {
			if _, there := read.value[p.ID]; there {
				left = append(left, m)
				continue
			}
			s.mu.Lock()
			s.noteDiskBackLocked(m.Name)
			s.mu.Unlock()
			continue
		}
		for i := range runs[m.Name] {
			r := &runs[m.Name][i]
			r.disk, r.hasDisk = read.value[r.place.ID]
		}
		s.stopForDisk(ctx, m, stopOrder(runs[m.Name]))
	}
	cleaned := readDisksAtOnce(ctx, left, resting, func(ctx context.Context, m config.Machine) (struct{}, error) {
		return struct{}{}, s.PlaceCleaner(ctx, m, owed[m.Name])
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range left {
		o := s.diskOwed[m.Name]
		if o.said {
			continue
		}
		o.said = true
		log := s.Log.With("machine", m.Name, "place", o.Place.ID, "runner", o.Runner)
		if err := cleaned[m.Name].err; err != nil {
			log = log.With("err", err)
		}
		log.Warn("the disk of a virtual machine stopped for free disk could not be deleted when it stopped; cleaning its place again, and stopping no other job until it is gone")
	}
}

// owesDiskLocked says whether the place last stopped on machine m still owes
// its disk. One that a new run holds, or that left the setup, owes nothing.
func (s *Service) owesDiskLocked(v *snapshot, m config.Machine) bool {
	o := s.diskOwed[m.Name]
	if o == nil {
		return false
	}
	st := v.place(o.Place.ID)
	p, ok := s.Cfg.Place(o.Place.ID)
	if ok && p.Machine == m.Name && (!st.hasRun || st.run.RunnerName == o.Runner) {
		return true
	}
	s.noteDiskBackLocked(m.Name)
	return false
}

// noteDiskBackLocked records that the place last stopped on machine name owes
// no disk from now on.
func (s *Service) noteDiskBackLocked(name string) {
	delete(s.diskOwed, name)
	s.diskGivenBack[name] = s.now()
	s.saveLocked()
}

// stopForDisk stops the first of runs it can. A started job is stopped
// without asking GitHub to remove its runner first: GitHub gives that runner
// no other job, and the disk may fill while GitHub does not answer. A runner
// still waiting for its job is removed first, as anywhere (giveUp).
func (s *Service) stopForDisk(ctx context.Context, m config.Machine, runs []guardedRun) {
	for _, r := range runs {
		stop := idleRunner{place: r.place.ID, run: r.run, stopBusy: true, done: func() {},
			why: fmt.Sprintf("the machine's free disk is %d MB, under its stop line %d MB, and this place's virtual machine wrote the most, %d MB",
				r.disk.FreeMB, r.lineMB, r.disk.WrittenMB),
			unasked: "stopping its running job"}
		s.mu.Lock()
		_, finished := s.finished[r.run.RunnerName]
		if !r.run.Started && r.run.RunnerID > 0 {
			stop.unasked = ""
			stop.set, stop.done = s.setLocked(r.run.Target, r.run.Pool)
		}
		s.mu.Unlock()
		ask, cancel := context.WithTimeout(ctx, diskStopAsk)
		a := s.giveUp(ask, []idleRunner{stop})[0]
		cancel()
		if !a.answered {
			continue
		}
		why := &DiskStop{At: s.now(), FreeMB: r.disk.FreeMB, LineMB: r.lineMB, WrittenMB: r.disk.WrittenMB, LostJob: !a.removed && !finished}
		if err := updatePlaceRun(s.Cfg, r.place.ID, func(run *PlaceRun) { run.DiskStop = why }); err != nil {
			s.Log.Warn("could not record that the job was stopped for disk", "place", r.place.ID, "err", err)
		}
		s.mu.Lock()
		s.stopping[r.run.RunnerName] = true
		s.givenUp[r.run.RunnerName] = a.removed
		if !a.removed && r.run.RunnerID > 0 {
			r.run.DiskStop = why
			s.unused[unusedKey(r.run)] = r.run
		}
		s.diskOwed[m.Name] = &DiskOwed{Place: r.place, Runner: r.run.RunnerName}
		delete(s.lowDiskSaid, m.Name)
		s.saveLocked()
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sayLowDiskLocked(m, "none of its jobs' virtual machines can be stopped to give space back")
}

// sayLowDiskLocked logs that machine m is under its stop line and stays
// there, once until why changes or it reads above the line.
func (s *Service) sayLowDiskLocked(m config.Machine, why string) {
	if s.Disk[m.Name].FreeMB >= m.StopBelowFreeDiskMB || s.lowDiskSaid[m.Name] == why {
		return
	}
	s.lowDiskSaid[m.Name] = why
	s.Log.Warn("the machine's free disk is under its stop line, and no job was stopped", "machine", m.Name,
		"freeMB", s.Disk[m.Name].FreeMB, "stopLineMB", m.StopBelowFreeDiskMB, "why", why)
}

// noteDiskStopLocked keeps the job of place p's ended run, if a stop line
// cost it, as retireLocked finds it.
func (s *Service) noteDiskStopLocked(p config.Place, run PlaceRun) {
	if run.DiskStop == nil {
		return
	}
	// A crash after this was saved and before place.json was retired finds
	// the same run again.
	if !run.DiskStop.LostJob || slices.ContainsFunc(s.diskStopped, func(d DiskStopped) bool { return d.Runner == run.RunnerName }) {
		return
	}
	d := DiskStopped{DiskStop: *run.DiskStop, Place: p.ID, Machine: p.Machine, Runner: run.RunnerName, Repo: cmp.Or(run.RanRepo, run.Repo),
		Job: cmp.Or(run.RanJob, run.JobName), WorkflowRunID: run.WorkflowRunID}
	s.diskStopped = append(s.diskStopped, d)
	s.Log.Warn("job stopped for free disk; run it again", "place", d.Place, "machine", d.Machine, "runner", d.Runner,
		"repo", d.Repo, "job", d.Job, "run", d.WorkflowRunID, "freeMB", d.FreeMB, "stopLineMB", d.LineMB, "writtenMB", d.WrittenMB)
	s.saveLocked()
}

// noteDiskStopRunLocked reads GitHub's message that a job started: it names
// the lost job, and its run, of a runner stopped before the message came, and a
// lost job started on another runner is no longer lost.
func (s *Service) noteDiskStopRunLocked(target string, m *scaleset.JobStarted) {
	for i := range s.diskStopped {
		if d := &s.diskStopped[i]; d.Runner == m.RunnerName && d.WorkflowRunID == 0 {
			d.Repo, d.Job, d.WorkflowRunID = repoOf(target, m.JobMessageBase), m.JobDisplayName, m.WorkflowRunID
		}
	}
	s.diskStopped = slices.DeleteFunc(s.diskStopped, func(d DiskStopped) bool {
		return d.Runner != m.RunnerName && d.WorkflowRunID > 0 && d.WorkflowRunID == m.WorkflowRunID &&
			d.Repo == repoOf(target, m.JobMessageBase) && d.Job == m.JobDisplayName
	})
}

func (s *Service) forgetDiskStopsLocked(before time.Time) {
	s.diskStopped = slices.DeleteFunc(s.diskStopped, func(d DiskStopped) bool { return d.At.Before(before) })
}
