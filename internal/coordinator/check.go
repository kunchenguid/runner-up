package coordinator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/lock"
)

// The machine check's user contract is in README.md, "Machine check". A
// machine that was not read, or whose reading failed, keeps its places
// waiting, using the free-memory reader's cadence and freshness bounds
// (memfloor.go). Only a reading that succeeded and says the check fails ends a
// job (endCheckFailed): a machine runner-up cannot hear from keeps its jobs.

// checkReader reads the latest result of machine m's own check.
type checkReader func(ctx context.Context, m config.Machine) (agent.Check, error)

// CheckReading is the latest reading of a machine's check, kept in the state
// file so runner-up status can say why a place rests.
type CheckReading struct {
	// At is when the reading was asked for.
	At time.Time `json:"at"`
	agent.Check
	// Err says why there is no reading.
	Err string `json:"err,omitempty"`
}

// ReadCheck asks machine m's agent the latest result of its check.
func ReadCheck(ctx context.Context, m config.Machine) (agent.Check, error) {
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	argv := AgentCommand(m, "agent", "check")
	out, err := exec.CommandContext(c, argv[0], argv[1:]...).Output()
	if err != nil {
		return agent.Check{}, fmt.Errorf("%v %s", err, agent.FirstLine(StderrOf(err), nil))
	}
	var check agent.Check
	if err := json.Unmarshal(out, &check); err != nil {
		return agent.Check{}, fmt.Errorf("unreadable answer: %w", err)
	}
	return check, nil
}

// refreshCheck reads the check of every machine that keeps one and has a
// free place, or may have its jobs stopped, at most every memReadEvery each,
// outside the queue lock, all at once within memReadBudget. It logs what a
// machine's check comes to each time that changes.
func (s *Service) refreshCheck(ctx context.Context) {
	if s.CheckReader == nil {
		return
	}
	s.mu.Lock()
	// A machine the setup no longer checks keeps no reading.
	gone := func(name string) bool { return s.Cfg.Machine(name).CheckMaxAgeSeconds == 0 }
	maps.DeleteFunc(s.Checks, func(name string, _ CheckReading) bool { return gone(name) })
	maps.DeleteFunc(s.checkSaid, func(name, _ string) bool { return gone(name) })
	now := s.now()
	var due []config.Machine
	for _, m := range s.Cfg.Machines {
		if m.CheckMaxAgeSeconds == 0 || now.Sub(s.Checks[m.Name].At) < memReadEvery || s.restingLocked(m.Name) {
			continue
		}
		if m.StopWhenCheckFails || slices.ContainsFunc(m.Places, func(p config.Place) bool { return !s.runnerAlive(p.ID) }) {
			due = append(due, m)
		}
	}
	s.mu.Unlock()
	if len(due) == 0 {
		return
	}
	got := readAtOnce(ctx, due, memReadBudget, s.CheckReader)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range due {
		r := got[m.Name]
		read := CheckReading{At: now, Check: r.value}
		if r.err != nil {
			read = CheckReading{At: now, Err: r.err.Error()}
		}
		s.Checks[m.Name] = read
		s.logCheckLocked(m)
	}
}

// logCheckLocked logs what machine m's check comes to when that differs from
// what was last logged. The age of a stale result changes every reading, so
// it is told apart by its state alone.
func (s *Service) logCheckLocked(m config.Machine) {
	v := s.checkVerdict(m)
	said := v.why
	if v.stale {
		said = "stale"
	}
	if unknown := slices.DeleteFunc(slices.Clone(v.pools), func(l string) bool {
		return slices.ContainsFunc(s.Cfg.Pools, func(p config.Pool) bool { return p.Label == l })
	}); len(unknown) > 0 {
		said += " (names no pool of the setup: " + strings.Join(unknown, ", ") + ")"
	}
	last := s.checkSaid[m.Name]
	s.checkSaid[m.Name] = said
	switch {
	case said == last:
	case said == "":
		if last != "" {
			s.Log.Info("the machine's check passes; its places take every pool they serve", "machine", m.Name)
		}
	case v.pools != nil:
		s.Log.Warn("the machine's check narrows the pools it takes", "machine", m.Name, "pools", strings.Join(v.pools, ","), "why", said)
	default:
		s.Log.Warn("the machine's check keeps its places from taking jobs", "machine", m.Name, "why", said)
	}
}

// checkVerdict is what machine m's latest reading comes to.
type checkVerdict struct {
	// pools are the only pools the machine takes: nil is every pool, empty
	// none.
	pools []string
	// why says why the machine does not take every pool, or "" when it does.
	why string
	// failed: the check was read and counts as failed, which may end jobs.
	// Without a reading the machine only takes nothing new.
	failed, stale bool
}

func (s *Service) checkVerdict(m config.Machine) checkVerdict {
	none := func(why string, failed bool) checkVerdict {
		return checkVerdict{pools: []string{}, why: why, failed: failed}
	}
	if m.CheckMaxAgeSeconds == 0 {
		return checkVerdict{}
	}
	r, ok := s.Checks[m.Name]
	switch {
	case !ok:
		return none("check not read yet", false)
	case r.Err != "":
		return none("check unread: "+r.Err, false)
	// runner-up status has no clock of its own: it says what the coordinator
	// last read.
	case s.now != nil && s.now().Sub(r.At) > memReadStale():
		return none("check not read since "+r.At.Format(time.RFC3339), false)
	case !r.Recorded:
		return none("check failed: no result recorded", true)
	}
	age := time.Duration(r.AgeSeconds) * time.Second
	if s.now != nil {
		age += s.now().Sub(r.At).Truncate(time.Second)
	}
	if limit := time.Duration(m.CheckMaxAgeSeconds) * time.Second; age > limit {
		v := none(fmt.Sprintf("check failed: its result is %s old, over the %s maximum", age, limit), true)
		v.stale = true
		return v
	}
	reason := ""
	if r.Reason != "" {
		reason = ": " + r.Reason
	}
	switch {
	case !r.Pass:
		return none("check failed"+reason, true)
	case r.Pools != nil && len(r.Pools) == 0:
		return none("check takes no pool"+reason, false)
	case r.Pools != nil:
		return checkVerdict{pools: r.Pools, why: "check takes only " + strings.Join(r.Pools, ", ") + reason}
	}
	return checkVerdict{}
}

// CheckedPools are the pools place p takes under its machine's check, and why
// they are not all it serves, or "" when they are.
func (s *Service) CheckedPools(p config.Place) (pools []string, why string) {
	v := s.checkVerdict(s.Cfg.Machine(p.Machine))
	if v.pools == nil {
		return p.Pools, ""
	}
	pools = slices.DeleteFunc(slices.Clone(p.Pools), func(l string) bool { return !slices.Contains(v.pools, l) })
	if len(pools) == len(p.Pools) {
		return pools, ""
	}
	return pools, v.why
}

// checkStop is a runner to end because its machine's check fails, through set,
// its scale set's client, which the stopper lets go of with done.
type checkStop struct {
	place string
	run   PlaceRun
	why   string
	set   SetClient
	done  func()
}

// endCheckFailed ends the runner of every place whose machine opted in
// (stopWhenCheckFails) and whose check was read as failed, job or no job. The
// runner's registration goes first, as in giveUp; GitHub refuses to remove one
// that is running a job, and the owner's choice ends that job all the same.
// GitHub is then asked to remove it again once its place is stopped
// (removeUnused). Without an answer from GitHub the runner keeps its place
// until the next pass. A borrow is the owner's own command and is left alone.
// It is called with pass held, and calls out with mu let go.
func (s *Service) endCheckFailed(ctx context.Context) {
	s.mu.Lock()
	var stops []checkStop
	for _, p := range s.placesLocked() {
		m := s.Cfg.Machine(p.Machine)
		if !m.StopWhenCheckFails {
			continue
		}
		v := s.checkVerdict(m)
		if !v.failed {
			continue
		}
		if held, err := lock.HeldBy(filepath.Join(s.Cfg.PlaceDir(p.ID), "busy.lock")); err != nil || !held {
			continue
		}
		run, ok := readPlaceRun(s.Cfg, p.ID)
		if !ok || run.BorrowID != "" || !run.StopWhenCheckFails || s.checkStopped[run.RunnerName] {
			continue
		}
		stop := checkStop{place: p.ID, run: run, why: v.why, done: func() {}}
		if run.RunnerID > 0 {
			stop.set, stop.done = s.setLocked(run.Target, run.Pool)
		}
		stops = append(stops, stop)
	}
	s.mu.Unlock()
	for _, stop := range stops {
		s.stopForCheck(ctx, stop)
		stop.done()
	}
}

func (s *Service) stopForCheck(ctx context.Context, c checkStop) {
	log := s.Log.With("place", c.place, "runner", c.run.RunnerName, "why", c.why)
	removed, running := false, false
	if c.run.RunnerID > 0 {
		if c.set == nil {
			return
		}
		err := c.set.RemoveRunner(ctx, int64(c.run.RunnerID))
		switch {
		case errors.Is(err, scaleset.JobStillRunningError):
			running = true
		case err != nil && !runnerGone(err):
			log.Warn("the machine's check fails, but the runner could not be removed from its scale set; trying again", "err", err)
			return
		default:
			removed = true
		}
	}
	if running {
		log.Warn("the machine's check fails; stopping the running job", "repo", c.run.Repo, "job", cmp.Or(c.run.RanJob, c.run.JobName))
	} else {
		log.Warn("the machine's check fails; removed the runner from its scale set, stopping it")
	}
	if err := s.launcher.Stop(c.place); err != nil {
		log.Warn("stop failed", "err", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkStopped[c.run.RunnerName] = true
	s.givenUp[c.run.RunnerName] = removed
	if running {
		c.run.CheckStopped = true
		s.unused[unusedKey(c.run)] = c.run
		s.saveLocked()
	}
}
