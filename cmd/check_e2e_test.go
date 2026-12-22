//go:build linux || darwin

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// recordCheck runs the machine's check as its timer does, with script as the
// owner's check program, keeping the result under the machine folder state.
func (e *e2e) recordCheck(state, script string, flags ...string) {
	e.t.Helper()
	args := append(append([]string{"agent", "record-check"}, flags...), "--", "sh", "-c", script)
	cmd := testrun.Command(e.t, runnerUp(e.t), args...)
	cmd.Env = append(slices.Clone(e.env), "XDG_STATE_HOME="+filepath.Join(e.dir, state))
	if out, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("agent record-check: %v: %s", err, out)
	}
}

// readCheck asks the agent for the latest result, as the coordinator does.
func (e *e2e) readCheck(state string) agent.Check {
	e.t.Helper()
	cmd := testrun.Command(e.t, runnerUp(e.t), "agent", "check")
	cmd.Env = append(slices.Clone(e.env), "XDG_STATE_HOME="+filepath.Join(e.dir, state))
	out, err := cmd.CombinedOutput()
	var c agent.Check
	if err == nil {
		err = json.Unmarshal(out, &c)
	}
	if err != nil {
		e.t.Fatalf("agent check: %v: %s", err, out)
	}
	return c
}

// Intent (README, "Machine check"): the machine's timer keeps a dated result
// of its owner's check, pass or fail, with the pools it narrows to and a
// one-line reason; a check that hangs, as with a stuck simulator service, is
// cut off and kept as failed; before any run there is no result.
func TestCheckAgentKeepsTheLatestResult(t *testing.T) {
	e := newE2E(t)
	if got := e.readCheck("machine"); got.Recorded || got.Pass {
		t.Fatalf("before any check ran: %+v", got)
	}
	e.recordCheck("machine", `echo "pools: mac-ci, mac-bench"; echo "simulators are not answering"`)
	got := e.readCheck("machine")
	if !got.Recorded || !got.Pass || !slices.Equal(got.Pools, []string{"mac-bench", "mac-ci"}) ||
		got.Reason != "simulators are not answering" || got.AgeSeconds > 60 {
		t.Fatalf("a passing, narrowing check was kept as %+v", got)
	}
	// A narrower list keeps every pool it names, however long its line.
	var names []string
	for i := range 40 {
		names = append(names, fmt.Sprintf("mac-pool-%02d", i))
	}
	e.recordCheck("machine", `echo "pools: `+strings.Join(names, ", ")+`"`)
	if got := e.readCheck("machine"); !slices.Equal(got.Pools, names) {
		t.Fatalf("a long list was kept as %v", got.Pools)
	}
	// A tool the check gave up on does not outlive it.
	left := filepath.Join(e.dir, "left-running")
	e.recordCheck("machine", `sleep 600 >/dev/null 2>&1 & echo $! > '`+left+`'`)
	data, err := os.ReadFile(left)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	e.eventually("the tool the check left running ends", func() bool { return !alive(pid) })
	e.recordCheck("machine", `echo "the lid is open" >&2; exit 3`)
	if got := e.readCheck("machine"); !got.Recorded || got.Pass || got.Pools != nil || got.Reason != "the lid is open" {
		t.Fatalf("a failing check was kept as %+v", got)
	}
	// Only the first 64 KB of each output stream is kept, so a check that
	// floods one cannot fill the machine's memory.
	e.recordCheck("machine", `printf '%70000s\nlate\n' ''; printf '%70000s\nlate\n' '' >&2; exit 3`)
	if got := e.readCheck("machine"); got.Pass || got.Reason != "exit status 3" {
		t.Fatalf("a check that flooded its output was kept as %+v", got)
	}
	// The check's own child holds its output open past the timeout.
	e.recordCheck("machine", `sleep 600 & wait`, "--timeout", "1s")
	if got := e.readCheck("machine"); got.Pass || got.Reason != "the check did not finish within 1s" {
		t.Fatalf("a hung check was kept as %+v", got)
	}
}

// Intent (the machine check's owner: "a stale or failed result rests the
// machine with its reason"): no job is acquired or registered while the
// result is missing, failed or older than the maximum age, status says which,
// and a fresh passing result lets the waiting job start.
func TestStaleOrFailedCheckRestsTheMachine(t *testing.T) {
	e := newE2E(t)
	e.cfg.Machines[0].CheckMaxAgeSeconds = 600
	e.save()
	e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)})
	e.serve()
	rests := func(why string) {
		t.Helper()
		e.eventually("status says the machine rests: "+why, func() bool {
			return strings.Contains(e.status(), "resting ("+why)
		})
		e.passes(2)
		if seen := e.actions.read(); len(seen.acquired) != 0 || len(seen.jits) != 0 || e.busy() {
			t.Fatalf("a job was taken while the machine rests: %s", why)
		}
	}
	rests("check failed: no result recorded)")
	e.recordCheck("machine", `echo "the lid is open"; exit 1`)
	rests("check failed: the lid is open)")

	// A passing result the timer stopped renewing an hour ago.
	e.recordCheck("machine", `echo "on mains power"`)
	path := filepath.Join(e.dir, "machine", "runner-up", "agent", "check.json")
	var kept agent.CheckResult
	if err := config.ReadJSON(path, &kept); err != nil {
		t.Fatal(err)
	}
	kept.At = kept.At.Add(-time.Hour)
	if err := config.WriteJSON(path, kept); err != nil {
		t.Fatal(err)
	}
	rests("check failed: its result is 1h0m")

	// A clock set back leaves a result dated ahead: a reading that fails, not
	// a failed check.
	kept.At = kept.At.Add(2 * time.Hour)
	if err := config.WriteJSON(path, kept); err != nil {
		t.Fatal(err)
	}
	rests("check unread: exit status 1 the check result is dated in the future")

	e.recordCheck("machine", `echo "on mains power"`)
	e.eventually("the waiting job starts on a fresh passing result", func() bool { pid, _ := e.container(); return pid > 0 })
	pid, _ := e.container()
	e.startJob(pid)
	e.endJob(pid)
	e.eventually("the job finishes", func() bool { return !e.busy() })
}

// Intent (the machine check's owner: "a narrower list keeps other pools"): a
// check that names fewer pools leaves the machine taking those, while a job
// of a dropped pool waits at GitHub until the check names it again.
func TestCheckNarrowsThePoolsAMachineTakes(t *testing.T) {
	e := newE2E(t)
	e.cfg.Pools = append(e.cfg.Pools, config.Pool{Label: "ru-sim"})
	e.cfg.Machines[0].Places[0].Pools = []string{"ru-linux", "ru-sim"}
	e.cfg.Machines[0].CheckMaxAgeSeconds = 600
	e.save()
	e.recordCheck("machine", `echo "pools: ru-linux"; echo "simulators are not answering"`)
	// The dropped pool's job is first in line.
	sim := jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)
	sim.RunnerRequestID, sim.QueueTime = 9901, sim.QueueTime.Add(-time.Hour)
	e.actions.sendTo("ru-sim", scaleset.JobAvailable{JobMessageBase: sim})
	linux := jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)
	e.actions.send(scaleset.JobAvailable{JobMessageBase: linux})
	e.serve()
	e.eventually("the kept pool's job starts", func() bool { pid, _ := e.container(); return pid > 0 })
	pid, _ := e.container()
	e.startJob(pid)
	e.endJob(pid)
	want := "free, takes only ru-linux (check: simulators are not answering)"
	e.eventually("status names the pools the place takes", func() bool { return strings.Contains(e.status(), want) })
	e.passes(2)
	if seen := e.actions.read(); !slices.Equal(seen.acquired, []int64{linux.RunnerRequestID}) {
		t.Fatalf("acquired %v, want only the kept pool's job", seen.acquired)
	}
	e.recordCheck("machine", `echo "simulators answer"`)
	e.eventually("the dropped pool's job starts once the check names every pool", func() bool {
		return slices.Contains(e.actions.read().acquired, int64(9901))
	})
}

// Intent (the machine check's owner: "a busy opt-in machine's job ends on
// failure while others keep theirs"; VISION.md: stopping a running job is the
// owner's explicit choice, the runner leaves its scale set first, and a job
// keeps the setup it started with): a failed check ends the opted-in
// machine's job even though GitHub refuses to remove a busy runner. A reading
// that fails ends nothing, and neither does a machine not opted in when its
// job started.
func TestStopWhenCheckFailsEndsOnlyTheOptedInMachinesJob(t *testing.T) {
	e := newE2E(t)
	// The second machine keeps its own check result.
	spare := filepath.Join(e.dir, "bin", "spare-agent")
	script := "#!/bin/sh\nXDG_STATE_HOME='" + filepath.Join(e.dir, "spare") + "' exec '" + runnerUp(t) + "' \"$@\"\n"
	if err := os.WriteFile(spare, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	other := e.cfg.Machines[0]
	other.Name, other.Agent, other.CheckMaxAgeSeconds = "spare", spare, 600
	other.Places = []config.Place{{ID: "spare-1", Provider: config.ProviderDocker, Pools: []string{"ru-linux"}, Cores: 2, MemoryMB: 4096}}
	e.cfg.Machines[0].CheckMaxAgeSeconds, e.cfg.Machines[0].StopWhenCheckFails = 600, true
	e.cfg.Machines = append(e.cfg.Machines, other)
	e.save()
	e.recordCheck("machine", "true")
	e.recordCheck("spare", "true")
	e.actions.containerUp = func() bool { pid, _ := e.container(); return alive(pid) }
	e.actions.send(
		scaleset.JobAvailable{JobMessageBase: jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)},
		scaleset.JobAvailable{JobMessageBase: jobMessage(journeysJob(t), scaleset.MessageTypeJobAvailable)})
	e.serve()
	e.eventually("both runners start", func() bool {
		a, _ := e.container()
		b, _ := e.containerIn("spare-1")
		return a > 0 && b > 0
	})
	mine, _ := e.container()
	theirs, _ := e.containerIn("spare-1")
	e.startJob(mine)
	e.startJob(theirs)
	e.eventually("box's job is running", func() bool { r, ok := e.placeRun(); return ok && r.Started })
	run, _ := e.placeRun()
	// GitHub gave the runner its job, so it will not remove it.
	e.actions.giveJob(int64(run.RunnerID))

	path := filepath.Join(e.dir, "machine", "runner-up", "agent", "check.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.eventually("a reading fails", func() bool { return e.saved().Checks["box"].Err != "" })
	e.passes(2)
	if !alive(mine) {
		t.Fatal("a reading that failed ended the job")
	}

	e.recordCheck("spare", "exit 1")
	e.recordCheck("machine", `echo "unplugged"; exit 1`)
	e.eventually("the opted-in machine's job ends", func() bool { return !alive(mine) && !e.busy() })
	seen := e.actions.read()
	if !slices.Contains(seen.refused, int64(run.RunnerID)) || len(seen.up) == 0 || !seen.up[0] {
		t.Fatalf("GitHub was not asked to remove the runner before it stopped: refused=%v up=%v", seen.refused, seen.up)
	}
	e.passes(2)
	if !alive(theirs) {
		t.Fatal("a job of a machine not opted in was ended")
	}
	// Opting in has the busy machine's check read; its job keeps the choice it
	// started with.
	e.cfg.Machines[1].StopWhenCheckFails = true
	e.save()
	e.eventually("the other machine's check is read as failed", func() bool {
		c := e.saved().Checks["spare"]
		return c.Recorded && !c.Pass
	})
	e.passes(2)
	if !alive(theirs) {
		t.Fatal("a job of a machine not opted in when it started was ended")
	}
	e.endJob(theirs)
}

// Intent (the machine check's owner: stopWhenCheckFails ends the job,
// "removing its runner from the scale set first"): a runner still waiting for
// its job is removed at GitHub before it stops, and its job waits again.
func TestStopWhenCheckFailsRemovesAWaitingRunnerFirst(t *testing.T) {
	e := newE2E(t)
	e.cfg.Machines[0].CheckMaxAgeSeconds, e.cfg.Machines[0].StopWhenCheckFails = 600, true
	e.save()
	e.recordCheck("machine", "true")
	e.actions.containerUp = func() bool { pid, _ := e.container(); return alive(pid) }
	e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)})
	e.serve()
	e.eventually("the runner starts", func() bool { pid, _ := e.container(); return pid > 0 })
	pid, _ := e.container()
	e.recordCheck("machine", `echo "unplugged"; exit 1`)
	e.eventually("the runner stops and its job waits again", func() bool {
		return !alive(pid) && !e.busy() && len(e.waiting()) == 1
	})
	seen := e.actions.read()
	if len(seen.removed) != 1 || len(seen.up) == 0 || !seen.up[0] {
		t.Fatalf("the runner was not removed while it still ran: removed=%v up=%v", seen.removed, seen.up)
	}
}

// Intent (VISION.md: "A machine that cannot be reached rests"): a checked
// machine that stops answering rests like any unreachable one, so no later
// pass waits on it, and status says so rather than repeat an old check.
func TestCheckedMachineThatDoesNotAnswerRests(t *testing.T) {
	e := newE2E(t)
	// ssh exits 255 when it cannot reach a machine.
	down := filepath.Join(e.dir, "down")
	agentPath := filepath.Join(e.dir, "bin", "flaky-agent")
	script := "#!/bin/sh\n[ -e '" + down + "' ] && exit 255\nexec '" + runnerUp(t) + "' \"$@\"\n"
	if err := os.WriteFile(agentPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e.cfg.Machines[0].Agent, e.cfg.Machines[0].CheckMaxAgeSeconds = agentPath, 600
	e.save()
	e.recordCheck("machine", `echo "the lid is open"; exit 1`)
	e.serve()
	e.eventually("the check is read", func() bool { return strings.Contains(e.status(), "resting (check failed: the lid is open)") })
	if err := os.WriteFile(down, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.eventually("status says the machine does not answer", func() bool {
		return strings.Contains(e.status(), "resting (agent unreachable since ")
	})
}

// Intent (the machine check's owner: "a pool's repository list holds"; the
// public fork reaches only its own pool): a scale set session opens only for
// the repositories a pool lists, and follows the list when the setup changes.
func TestPoolServesOnlyItsRepositories(t *testing.T) {
	e := newE2E(t)
	e.cfg.GitHub.Repos = []string{"octo-org/app", "octo-org/public-fork"}
	e.cfg.Pools = []config.Pool{{Label: "ru-linux", Repos: []string{"octo-org/app"}},
		{Label: "fork-linux", Repos: []string{"octo-org/public-fork"}}}
	e.cfg.Machines[0].Places[0].Pools = []string{"ru-linux", "fork-linux"}
	e.save()
	e.serve()
	opened := func() []string {
		data, _ := os.ReadFile(filepath.Join(e.dir, "coordinator-1.log"))
		var out []string
		for _, line := range strings.Split(string(data), "\n") {
			if _, rest, ok := strings.Cut(line, `msg="scale set session open" `); ok {
				pair, _, _ := strings.Cut(rest, " scaleSetId=")
				out = append(out, pair)
			}
		}
		slices.Sort(out)
		return out
	}
	want := []string{"target=octo-org/app pool=ru-linux", "target=octo-org/public-fork pool=fork-linux"}
	e.eventually("the listed sessions open", func() bool { return len(opened()) >= 2 })
	e.passes(3)
	if got := opened(); !slices.Equal(got, want) {
		t.Fatalf("sessions opened: %v, want %v", got, want)
	}
	e.cfg.Pools[0].Repos = nil
	e.save()
	want = []string{"target=octo-org/app pool=ru-linux", "target=octo-org/public-fork pool=fork-linux",
		"target=octo-org/public-fork pool=ru-linux"}
	e.eventually("the pool without a list serves both repositories", func() bool { return slices.Equal(opened(), want) })
}
