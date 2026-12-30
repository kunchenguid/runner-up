package coordinator

import (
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

// unreached says a reading failed because the machine itself did not answer.
func unreached(err error) bool {
	var exit *exec.ExitError
	return errors.Is(err, errNoAnswer) || errors.As(err, &exit) && exit.ExitCode() == sshFailed
}

// ReadCheck asks machine m's agent the latest result of its check.
func ReadCheck(ctx context.Context, m config.Machine) (agent.Check, error) {
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	argv := AgentCommand(m, "agent", "check")
	out, err := exec.CommandContext(c, argv[0], argv[1:]...).Output()
	if err != nil {
		if c.Err() != nil {
			return agent.Check{}, fmt.Errorf("%w from the machine: %v", errNoAnswer, err)
		}
		return agent.Check{}, fmt.Errorf("%w %s", err, agent.FirstLine(StderrOf(err), nil))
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
		// Resting keeps later passes from waiting on the machine again. A
		// stopping coordinator cuts its readings short, which says nothing.
		if ctx.Err() == nil && unreached(r.err) {
			s.restLocked(m.Name)
		}
	}
}

// logCheckLocked logs what machine m's check comes to when that differs from
// what was last logged.
func (s *Service) logCheckLocked(m config.Machine) {
	v := s.checkVerdict(m)
	said := v.why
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
		s.Log.Info("the machine's check passes; its places take every pool they serve", "machine", m.Name)
	case len(v.pools) > 0:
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
	// It changes only when the cause does, so it can be logged on a change.
	// plainWhy is why without what an error or the check itself says, which
	// may name hosts and paths.
	why      string
	plainWhy string
	// failed: the check was read and counts as failed, which may end jobs.
	// Without a reading the machine only takes nothing new.
	failed bool
	// age is a stale result's, which status shows beside limit.
	age, limit time.Duration
	// reason is the check's own, on a result that narrows.
	reason string
}

func (s *Service) checkVerdict(m config.Machine) checkVerdict {
	none := func(why string, failed bool) checkVerdict {
		return checkVerdict{pools: []string{}, why: why, plainWhy: why, failed: failed}
	}
	if m.CheckMaxAgeSeconds == 0 {
		return checkVerdict{}
	}
	r, ok := s.Checks[m.Name]
	switch {
	case !ok:
		return none("check not read yet", false)
	case r.Err != "":
		v := none("check unread: "+r.Err, false)
		v.plainWhy = "check unread"
		return v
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
		v := none(fmt.Sprintf("check failed: its result is over the %s maximum age", limit), true)
		v.age, v.limit = age, limit
		return v
	}
	reason := ""
	if r.Reason != "" {
		reason = ": " + r.Reason
	}
	switch {
	case !r.Pass:
		v := none("check failed"+reason, true)
		v.plainWhy = "check failed"
		return v
	case r.Pools != nil && len(r.Pools) == 0:
		v := none("check takes no pool"+reason, false)
		v.plainWhy = "check takes no pool"
		return v
	case r.Pools != nil:
		return checkVerdict{pools: r.Pools, why: "check takes only " + strings.Join(r.Pools, ", ") + reason,
			plainWhy: "check takes none of this place's pools", reason: reason}
	}
	return checkVerdict{}
}

// CheckStatus words for runner-up status what place p's check keeps from it:
// resting when the check leaves it no pool, and narrowed beside the pools it
// still takes, which status names itself.
func (s *Service) CheckStatus(p config.Place) (resting, narrowed string) {
	v := s.checkVerdict(s.Cfg.Machine(p.Machine))
	if v.age > 0 {
		return fmt.Sprintf("check failed: its result is %s old, over the %s maximum", v.age, v.limit), "check"
	}
	return v.why, "check" + v.reason
}

// CheckStatusPlain is CheckStatus for machine-readable output, without error
// text or what the check itself says.
func (s *Service) CheckStatusPlain(p config.Place) (resting, narrowed string) {
	v := s.checkVerdict(s.Cfg.Machine(p.Machine))
	if v.age > 0 {
		return fmt.Sprintf("check failed: its result is %s old, over the %s maximum", v.age, v.limit), "check"
	}
	return v.plainWhy, "check"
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

// endCheckFailed ends the runner of every place whose machine opted in
// (stopWhenCheckFails) and whose check was read as failed, job or no job,
// through giveUp: the owner's choice ends a job GitHub will not let the
// runner be removed from, or a started job whose scale set has no live session
// to ask through, and GitHub is asked to remove that runner once its place is
// stopped and a session is live (removeUnused). A runner still waiting for a
// job keeps its place until a session is live. A borrow is the owner's own
// command and is left alone. It is called with pass held, and calls out with
// mu let go.
func (s *Service) endCheckFailed(ctx context.Context) {
	s.mu.Lock()
	var stops []idleRunner
	for _, p := range s.placesLocked() {
		// A moved place's runner is still where the place was.
		if d, ok := s.departed[p.ID]; ok {
			p = d
		}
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
		if !ok || run.BorrowID != "" || !run.StopWhenCheckFails || s.stopping[run.RunnerName] {
			continue
		}
		stop := idleRunner{place: p.ID, run: run, why: "the machine's " + v.why, stopBusy: true, done: func() {}}
		if run.RunnerID > 0 {
			stop.set, stop.done = s.setLocked(run.Target, run.Pool)
		}
		stops = append(stops, stop)
	}
	s.mu.Unlock()
	answers := s.giveUp(ctx, stops)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, stop := range stops {
		a := answers[i]
		if !a.answered {
			continue
		}
		s.stopping[stop.run.RunnerName] = true
		s.givenUp[stop.run.RunnerName] = a.removed
		if !a.removed {
			stop.run.CheckStopped = true
			s.unused[unusedKey(stop.run)] = stop.run
			s.saveLocked()
		}
	}
}
