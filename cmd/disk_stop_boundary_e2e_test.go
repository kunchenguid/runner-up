//go:build darwin && arm64

package cmd

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/coordinator"
	"github.com/kunchenguid/runner-up/internal/testbin"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// These tests execute the real coordinator, place processes, agent, and status
// CLI. Only the external SSH transport, GitHub service, and Tart guest boundary
// are emulated. Disk files and their permissions belong to this disposable Mac.
const boundarySSH = `#!/bin/sh
printf '%s %s\n' "$(date +%s)" "$*" >> "$E2E_DIR/ssh.log"
for last; do :; done
case "$last" in
*"'agent' 'run'"*"'box-3'"*)
  if [ -e "$E2E_DIR/fail-third" ]; then exit 255; fi;;
esac
case "$last" in
*"'agent' 'disk'"*|*"'agent' 'vm-disks'"*)
  if [ -e "$E2E_DIR/unread" ]; then echo 'disk inventory unavailable' >&2; exit 2; fi
  free=40960
  [ ! -e "$E2E_DIR/free" ] || free=$(cat "$E2E_DIR/free")
  case "$last" in
  *"'vm-disks'"*) [ ! -e "$E2E_DIR/vmfree" ] || free=$(cat "$E2E_DIR/vmfree");;
  esac
  out=$(sh -c "$last") || exit
  printf '%s\n' "$out" | sed "s/\"freeMB\":[0-9]*/\"freeMB\":$free/g"
  exit;;
esac
exec sh -c "$last"
`

func boundaryMac(t *testing.T, line int) (*e2e, string) {
	t.Helper()
	e := newE2E(t)
	home := filepath.Join(e.dir, "tart")
	e.env = append(e.env, "TART_HOME="+home, "HOME="+e.dir)
	tart := strings.Replace(diskTart, `delete) rm -r "$t/$1";;`, `delete)
  printf '%s delete %s\n' "$(date +%s)" "$1" >> "$E2E_DIR/tart.log"
  if [ -e "$E2E_DIR/retain" ]; then echo 'synthetic deletion denied' >&2; exit 1; fi
  rm -r "$t/$1";;`, 1)
	for name, body := range map[string]string{"tart": tart, "ssh": boundarySSH} {
		if err := os.WriteFile(filepath.Join(e.dir, "bin", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(testbin.Dir(t), "boundary-no-runner.tar.gz")
	if err := os.WriteFile(archive, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := &e.cfg.Machines[0]
	m.Agent = testbin.Build(t, "-X github.com/kunchenguid/runner-up/internal/agent.runnerArchive="+archive)
	m.Cores, m.MemoryMB, m.MinFreeDiskMB, m.StopBelowFreeDiskMB = 12, 24576, 14336, line
	first := m.Places[0]
	first.Provider, first.Image = config.ProviderTart, "ghcr.io/cirruslabs/macos-sequoia-base:latest"
	second := first
	second.ID = "box-2"
	m.Places = []config.Place{first, second}
	e.save()
	return e, home
}

func diskFlag(t *testing.T, e *e2e, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, name), []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func boundaryJobs(t *testing.T, e *e2e, home string, start bool, actualNames ...string) (map[string]int, map[string]coordinator.PlaceRun) {
	t.Helper()
	for _, job := range []scaleset.JobMessageBase{verifyJob(t), journeysJob(t)} {
		e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(job, scaleset.MessageTypeJobAvailable)})
	}
	e.serve()
	pids, runs := map[string]int{}, map[string]coordinator.PlaceRun{}
	for id, mb := range map[string]int{"box-1": 8, "box-2": 24} {
		e.eventually(id+" gets a runner", func() bool { pids[id], _ = e.containerIn(id); return pids[id] > 0 })
		var run coordinator.PlaceRun
		read := func() bool { return config.ReadJSON(filepath.Join(e.cfg.PlaceDir(id), "place.json"), &run) == nil }
		e.eventually(id+" records its runner", read)
		if start {
			name := run.JobName
			if id == "box-2" && len(actualNames) > 0 {
				name = actualNames[0]
			}
			e.startJobNamed(pids[id], name)
			e.eventually(id+" starts its job", func() bool { return read() && run.Started })
		}
		runs[id] = run
		data := make([]byte, mb<<20)
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "vms", "runner-up-"+id, "disk.img"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return pids, runs
}

func boundaryFinish(t *testing.T, e *e2e, pids map[string]int) {
	t.Helper()
	for _, pid := range pids {
		if alive(pid) {
			e.startJob(pid)
			e.endJob(pid)
		}
	}
	e.eventually("all synthetic guests finish", func() bool {
		for _, id := range []string{"box-1", "box-2"} {
			if e.heldBy(id).Runs() {
				return false
			}
		}
		return true
	})
	t.Logf("$ runner-up status\n%s", e.status())
	if code := e.stop(); code != 0 {
		t.Fatalf("serve exit=%d\n%s", code, e.logs())
	}
	for _, name := range []string{"coordinator-1.log", "coordinator-2.log", "tart.log"} {
		if data, err := os.ReadFile(filepath.Join(e.dir, name)); err == nil {
			t.Logf("%s\n%s", name, data)
		}
	}
}

// Intent: deleting a VM must actually reclaim its disk before another job is
// sacrificed. Failed cleanup and unreadable inventory must survive a restart;
// a subsequent stop requires a fresh reading after successful reclamation.
func TestStopLineReclamationBoundaryLive(t *testing.T) {
	e, home := boundaryMac(t, 5120)
	pids, _ := boundaryJobs(t, e, home, true)
	diskFlag(t, e, "retain", "")
	diskFlag(t, e, "free", "2000")
	e.eventually("largest job is stopped", func() bool { return len(e.saved().DiskStopped) == 1 })
	e.eventually("cleanup failure is reported", func() bool { return e.logged("stopping no other job until it is gone") })
	if !alive(pids["box-1"]) {
		t.Fatal("a second job was lost before disk reclamation")
	}
	if _, err := os.Stat(filepath.Join(home, "vms", "runner-up-box-2", "disk.img")); err != nil {
		t.Fatal(err)
	}
	if code := e.stop(); code != 0 {
		t.Fatalf("serve exit=%d", code)
	}
	e.serve()
	diskFlag(t, e, "unread", "")
	time.Sleep(11 * time.Second)
	if !alive(pids["box-1"]) || len(e.saved().DiskStopped) != 1 {
		t.Fatal("unread inventory or restart cost another job")
	}
	if err := os.Remove(filepath.Join(e.dir, "unread")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.dir, "retain")); err != nil {
		t.Fatal(err)
	}
	e.eventually("cleanup is retried and deletes retained disk", func() bool {
		_, err := os.Stat(filepath.Join(home, "vms", "runner-up-box-2"))
		return os.IsNotExist(err)
	})
	deleted := time.Now()
	if !alive(pids["box-1"]) {
		t.Fatal("second job stopped before disk was confirmed gone")
	}
	// Deletion, inventory confirmation, and the next eligible disk reading
	// span separate monitoring intervals. Bound each transition separately.
	e.eventually("inventory confirms retained disk is gone", func() bool { return len(e.saved().DiskOwed) == 0 })
	e.eventually("continued low disk eventually stops remaining job", func() bool { return len(e.saved().DiskStopped) == 2 })
	if time.Since(deleted) < 8*time.Second {
		t.Fatal("second stop used a reading from before reclamation")
	}
	t.Logf("Retained 24 MB disk across failed deletion and coordinator restart; unread inventory lost no additional job. Second stop followed deletion by %s.", time.Since(deleted))
	boundaryFinish(t, e, pids)
}

// Intent: an inventory must not turn EACCES into proof a disk was deleted.
// The public agent command must fail, then include the disk after permissions
// recover; an actually absent disk, in contrast, is legitimately omitted.
func TestVMDisksPermissionBoundaryCLI(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root enters every folder")
	}
	e, home := boundaryMac(t, 5120)
	dir := filepath.Join(home, "vms", "runner-up-denied")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disk.img"), make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	read := func() ([]byte, error) {
		cmd := testrun.Command(t, runnerUp(t), "agent", "vm-disks")
		cmd.Env = e.env
		return cmd.CombinedOutput()
	}
	out, err := read()
	t.Logf("$ runner-up agent vm-disks (disk directory mode 000)\n%s[exit error: %v]", out, err)
	if err == nil || !strings.Contains(string(out), "permission denied") {
		t.Fatalf("unreadable disk returned a successful inventory: %v %s", err, out)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err = read()
	t.Logf("$ runner-up agent vm-disks (permissions restored)\n%s", out)
	if err != nil || !strings.Contains(string(out), `"denied"`) {
		t.Fatalf("restored disk missing: %v %s", err, out)
	}
	if err := os.Remove(filepath.Join(dir, "disk.img")); err != nil {
		t.Fatal(err)
	}
	out, err = read()
	t.Logf("$ runner-up agent vm-disks (disk deleted)\n%s", out)
	if err != nil || strings.Contains(string(out), `"denied"`) {
		t.Fatalf("deleted disk still listed: %v %s", err, out)
	}
}

// Intent: an owner can spare running jobs by lowering or disabling a line,
// but enabling or raising it cannot cost an already running job. At the line
// (rather than under it), or with only a different volume low, nothing stops.
func TestStopLineOwnerBoundariesLive(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		before, after, free, vmfree int
	}{
		{"off by default", 0, 0, 2000, 2000},
		{"enabled after start", 0, 5120, 2000, 2000},
		{"raised after start", 1000, 5120, 2000, 2000},
		{"lowered after start", 5120, 1000, 2000, 2000},
		{"disabled after start", 5120, 0, 2000, 2000},
		{"at the line", 5120, 5120, 5120, 5120},
		{"different volume is low", 5120, 5120, 2000, 40960},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, home := boundaryMac(t, tc.before)
			pids, _ := boundaryJobs(t, e, home, true)
			if tc.after != tc.before {
				e.cfg.Machines[0].StopBelowFreeDiskMB = tc.after
				e.save()
				e.eventually("owner's new line is applied", func() bool { return e.logged("applied the changed setup") })
			}
			diskFlag(t, e, "free", strconv.Itoa(tc.free))
			diskFlag(t, e, "vmfree", strconv.Itoa(tc.vmfree))
			time.Sleep(11 * time.Second)
			if !alive(pids["box-1"]) || !alive(pids["box-2"]) || len(e.saved().DiskStopped) != 0 {
				t.Fatalf("owner boundary stopped a running job\n%s", e.logs())
			}
			t.Logf("Both jobs remained alive: launch line=%d, current line=%d, machine free=%d, VM volume free=%d MB", tc.before, tc.after, tc.free, tc.vmfree)
			boundaryFinish(t, e, pids)
		})
	}
}

// Intent: a waiting runner leaves GitHub before it is stopped; a started job
// can be stopped even when GitHub refuses to delete its busy runner.
func TestStopLineWaitingAndBusyRunnersLive(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("started=%v", started), func(t *testing.T) {
			e, home := boundaryMac(t, 5120)
			pids, runs := boundaryJobs(t, e, home, started)
			e.actions.mu.Lock()
			e.actions.containerUp = func() bool { return alive(pids["box-2"]) }
			e.actions.mu.Unlock()
			if started {
				e.actions.giveJob(int64(runs["box-2"].RunnerID))
			}
			diskFlag(t, e, "free", "2000")
			e.eventually("largest runner is stopped", func() bool { return !alive(pids["box-2"]) })
			e.passes(2)
			seen := e.actions.read()
			if started {
				if len(e.saved().DiskStopped) != 1 {
					t.Fatal("started job not marked lost")
				}
				for _, up := range seen.up {
					if up {
						t.Fatal("asked GitHub to remove a busy runner before stopping its job")
					}
				}
			} else {
				if len(seen.removed) != 1 || seen.removed[0] != int64(runs["box-2"].RunnerID) || len(seen.up) != 1 || !seen.up[0] {
					t.Fatalf("waiting runner not removed while guest alive: ids=%v alive=%v", seen.removed, seen.up)
				}
				if len(e.saved().DiskStopped) != 0 {
					t.Fatal("waiting job incorrectly marked lost")
				}
			}
			if !alive(pids["box-1"]) {
				t.Fatal("second job stopped without reclaimed space reading")
			}
			t.Logf("Local scale-set API removals=%v, guest alive at removal=%v, refused busy removals=%v; DiskStopped=%+v", seen.removed, seen.up, seen.refused, e.saved().DiskStopped)
			boundaryFinish(t, e, pids)
		})
	}
}

// Intent: an organization's runner may take a different repository's job.
// Status and its rerun command must name that actual job, whether GitHub's
// JobStarted arrives before or after retirement, and disappear when it reruns.
func TestStopLineActualOrganizationJobLive(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%v", late), func(t *testing.T) {
			e, home := boundaryMac(t, 5120)
			e.cfg.GitHub.Repos = nil
			e.cfg.GitHub.Orgs = []string{"octo-org"}
			e.save()
			pids, runs := boundaryJobs(t, e, home, true, "actual organization job")
			actual := journeysJob(t)
			actual.RepositoryName, actual.JobDisplayName, actual.WorkflowRunID = "tool", "actual organization job", 987654321
			message := scaleset.JobStarted{RunnerName: runs["box-2"].RunnerName, JobMessageBase: jobMessage(actual, scaleset.MessageTypeJobStarted)}
			if !late {
				e.actions.send(message)
				e.eventually("actual job identity reaches running place", func() bool {
					var run coordinator.PlaceRun
					return config.ReadJSON(filepath.Join(e.cfg.PlaceDir("box-2"), "place.json"), &run) == nil && run.WorkflowRunID == actual.WorkflowRunID
				})
			}
			diskFlag(t, e, "free", "2000")
			e.eventually("job is retired for disk", func() bool { return len(e.saved().DiskStopped) == 1 })
			if late {
				e.actions.send(message)
			}
			want := "gh run rerun 987654321 --failed --repo octo-org/tool"
			e.eventually("status names actual repo and run", func() bool { return strings.Contains(e.status(), want) })
			out := e.status()
			if !strings.Contains(out, `stopped for disk octo-org/tool "actual organization job"`) {
				t.Fatalf("wrong job identity:\n%s", out)
			}
			t.Logf("$ runner-up status (late JobStarted=%v)\n%s", late, out)
			// The reclaimed disk brings the machine back over its line. Keeping
			// the synthetic reading low across restart would legitimately cost
			// the other job and add an unrelated lost-job record.
			diskFlag(t, e, "free", "40960")
			if code := e.stop(); code != 0 {
				t.Fatalf("serve exit=%d", code)
			}
			e.serve()
			e.passes(2)
			if !strings.Contains(e.status(), want) || len(e.actions.read().jits) != 2 {
				t.Fatal("restart lost status or automatically relaunched lost job")
			}
			message.RunnerName = "another-runner-rerunning-the-job"
			e.actions.send(message)
			e.eventually("rerunning actual job clears status", func() bool { return len(e.saved().DiskStopped) == 0 })
			boundaryFinish(t, e, pids)
		})
	}
}

// Intent: resting new starts after a transient SSH failure must not suspend
// disk protection for existing VMs. Busy machines are still read about every
// ten seconds, and the largest VM can be stopped before the one-minute probe.
func TestStopLineProtectsRestingMachineLive(t *testing.T) {
	e, home := boundaryMac(t, 5120)
	pids, _ := boundaryJobs(t, e, home, true)
	firstRead := e.saved().Disk["box"].At
	e.eventually("fully busy machine gets a new disk reading", func() bool { return e.saved().Disk["box"].At.Sub(firstRead) >= 8*time.Second })
	secondRead := e.saved().Disk["box"].At
	if secondRead.Sub(firstRead) > 13*time.Second {
		t.Fatalf("busy disk reading gap=%s", secondRead.Sub(firstRead))
	}
	diskFlag(t, e, "fail-third", "")
	third := config.Place{ID: "box-3", Provider: config.ProviderDocker, Pools: []string{"ru-linux"}, Cores: 2, MemoryMB: 4096}
	e.cfg.Machines[0].Places = append(e.cfg.Machines[0].Places, third)
	e.save()
	e.eventually("third place is applied", func() bool { return e.logged("applied the changed setup") })
	job := verifyJob(t)
	job.RunnerRequestID, job.JobDisplayName = 999001, "third place fails to connect"
	e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(job, scaleset.MessageTypeJobAvailable)})
	e.eventually("transient SSH failure rests new starts", func() bool { return e.logged("the machine's agent could not be reached") })
	rested := time.Now()
	diskFlag(t, e, "free", "2000")
	e.eventually("disk guard stops largest VM despite rest", func() bool { return len(e.saved().DiskStopped) == 1 })
	if time.Since(rested) > 15*time.Second || !alive(pids["box-1"]) || alive(pids["box-2"]) {
		t.Fatal("rest delayed guard or stopped wrong VM")
	}
	t.Logf("Busy disk reading gap=%s; protected a resting machine in %s, without waiting for the one-minute reachability probe.", secondRead.Sub(firstRead), time.Since(rested))
	boundaryFinish(t, e, pids)
}

// Intent: failed GitHub removal must not kill a runner still waiting for its
// job. A smaller VM already running a job can give space instead.
func TestStopLineWaitingRemovalFailureLive(t *testing.T) {
	e, home := boundaryMac(t, 5120)
	pids, runs := boundaryJobs(t, e, home, false)
	e.startJobNamed(pids["box-1"], runs["box-1"].JobName)
	e.eventually("smaller job starts", func() bool { run, ok := e.placeRun(); return ok && run.Started })
	e.actions.mu.Lock()
	e.actions.removeErrorFor = int64(runs["box-2"].RunnerID)
	e.actions.mu.Unlock()
	diskFlag(t, e, "free", "2000")
	e.eventually("a started job gives space instead", func() bool { return len(e.saved().DiskStopped) == 1 })
	if !alive(pids["box-2"]) || alive(pids["box-1"]) || e.saved().DiskStopped[0].Place != "box-1" {
		t.Fatalf("waiting runner killed despite unanswered removal: %+v", e.saved().DiskStopped)
	}
	t.Logf("24 MB waiting VM remained alive after local API returned 503; 8 MB started VM stopped instead.\n$ runner-up status\n%s", e.status())
	boundaryFinish(t, e, pids)
}

// Intent: the owner's borrow and non-VM jobs are excluded, even when they
// occupy more disk than the eligible job. An unrelated VM is never deleted.
func TestStopLineExcludesBorrowAndOtherProgramsLive(t *testing.T) {
	e, home := boundaryMac(t, 5120)
	e.cfg.Machines[0].Places = append(e.cfg.Machines[0].Places, config.Place{
		ID: "box-3", Provider: config.ProviderDocker, Pools: []string{"ru-linux"}, Cores: 2, MemoryMB: 4096,
	})
	e.save()
	e.serve()
	client, output := startLiveBorrow(t, e, "disk-spared-borrow", 5)
	borrowStarted(t, e, "disk-spared-borrow")
	run, ok := e.placeRun()
	if !ok || run.BorrowID == "" {
		t.Fatal("borrow did not take box-1")
	}
	for _, id := range []string{"runner-up-box-1", "owner-vm"} {
		dir := filepath.Join(home, "vms", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		data := make([]byte, 32<<20)
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "disk.img"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, job := range []scaleset.JobMessageBase{verifyJob(t), journeysJob(t)} {
		e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(job, scaleset.MessageTypeJobAvailable)})
	}
	pids := map[string]int{}
	for _, id := range []string{"box-2", "box-3"} {
		e.eventually(id+" gets runner", func() bool { pids[id], _ = e.containerIn(id); return pids[id] > 0 })
		e.startJob(pids[id])
		e.eventually(id+" starts job", func() bool {
			var r coordinator.PlaceRun
			return config.ReadJSON(filepath.Join(e.cfg.PlaceDir(id), "place.json"), &r) == nil && r.Started
		})
	}
	data := make([]byte, 8<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "vms", "runner-up-box-2", "disk.img"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	diskFlag(t, e, "free", "2000")
	e.eventually("only eligible VM stops", func() bool { return len(e.saved().DiskStopped) == 1 })
	time.Sleep(11 * time.Second)
	if e.saved().DiskStopped[0].Place != "box-2" || e.heldBy("box-1") != coordinator.BusyBorrow || !alive(pids["box-3"]) {
		t.Fatal("guard stopped excluded work")
	}
	if _, err := os.Stat(filepath.Join(home, "vms", "owner-vm", "disk.img")); err != nil {
		t.Fatal("unrelated VM deleted:", err)
	}
	t.Logf("32 MB borrow and 32 MB owner's VM spared; 8 MB eligible VM stopped; Docker job remains alive.\n$ runner-up status\n%s\nBorrow CLI:\n%s", e.status(), readBorrowOutput(output))
	finishLiveBorrow(t, e, "disk-spared-borrow", client)
	e.endJob(pids["box-3"])
	e.eventually("borrow and Docker place release", func() bool { return !e.heldBy("box-1").Runs() && !e.heldBy("box-3").Runs() })
	if code := e.stop(); code != 0 {
		t.Fatalf("serve exit=%d", code)
	}
}
