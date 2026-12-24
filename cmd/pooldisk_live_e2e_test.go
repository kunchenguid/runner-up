//go:build linux || darwin

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/lock"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// poolDiskPairE2E gives two pools a dedicated place each, with enough CPU and
// memory for both. The actual agent reads disk; only SSH, GitHub and Docker
// are external-boundary fixtures, as in the other coordinator E2E tests.
func poolDiskPairE2E(t *testing.T) *e2e {
	t.Helper()
	e := newE2E(t)
	e.env = append(e.env, "TART_HOME="+filepath.Join(e.dir, "tart"), "HOME="+e.dir)
	e.cfg.Pools = append(e.cfg.Pools, config.Pool{Label: "ru-second"})
	m := &e.cfg.Machines[0]
	m.Cores, m.MemoryMB = 8, 16384
	p := m.Places[0]
	p.ID, p.Pools = "box-2", []string{"ru-second"}
	m.Places = append(m.Places, p)
	e.save()
	return e
}

func poolDiskRead(t *testing.T, e *e2e) agent.Disk {
	t.Helper()
	cmd := testrun.Command(t, runnerUp(t), "agent", "disk")
	cmd.Env = e.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("agent disk: %v: %s", err, out)
	}
	var d agent.Disk
	if err := json.Unmarshal(out, &d); err != nil {
		t.Fatal(err)
	}
	t.Logf("$ runner-up agent disk\n%s", out)
	return d
}

func poolDiskSend(t *testing.T, e *e2e, pool string, id int64, age time.Duration) {
	t.Helper()
	j := jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)
	j.RunnerRequestID = id
	j.JobDisplayName = fmt.Sprintf("disk job %d", id)
	j.QueueTime = time.Now().Add(-age)
	e.actions.sendTo(pool, scaleset.JobAvailable{JobMessageBase: j})
}

func poolDiskPlaceFree(e *e2e, id string) bool {
	held, err := lock.HeldBy(filepath.Join(e.cfg.PlaceDir(id), "busy.lock"))
	return err == nil && !held
}

// Intent (README, "Free-disk floor"): jobs that each fit a real volume alone
// must not start together when their combined needs plus the floor do not
// fit. A launch-time claim survives a pool edit and coordinator restart, then
// disappears when its job ends. The oracle is the two independent claims
// each exceeding half the measured free disk, not an implementation formula.
func TestPoolDiskCoordinatorLivePairReservation(t *testing.T) {
	e := poolDiskPairE2E(t)
	d := poolDiskRead(t, e)
	if d.FreeMB < 1024 {
		t.Fatal("requires at least 1 GB free for a stable live-volume comparison")
	}
	need := d.FreeMB * 2 / 3
	e.cfg.Machines[0].MinFreeDiskMB = 1
	e.cfg.Pools[0].DiskMB, e.cfg.Pools[1].DiskMB = need, need
	e.save()
	poolDiskSend(t, e, "ru-linux", 91001, time.Hour)
	poolDiskSend(t, e, "ru-second", 91002, 0)
	e.serve()
	e.eventually("the first job starts", func() bool { pid, _ := e.container(); return pid > 0 })
	pid, _ := e.container()
	e.startJob(pid)
	e.passes(2)
	seen := e.actions.read()
	if len(seen.acquired) != 1 || seen.acquired[0] != 91001 || len(seen.jits) != 1 {
		t.Fatalf("two individually fitting jobs overlapped: acquired=%v jits=%d", seen.acquired, len(seen.jits))
	}
	if p, _ := e.containerIn("box-2"); p != 0 {
		t.Fatal("second job started without enough combined disk")
	}
	t.Logf("Measured free=%d MB; each job needs=%d MB. Only first acquired: %v\n$ runner-up status\n%s", d.FreeMB, need, seen.acquired, e.status())
	e.cfg.Pools[0].DiskMB = 0
	e.save()
	e.passes(2)
	if code := e.stop(); code != 0 {
		t.Fatalf("stop=%d", code)
	}
	e.serve()
	e.passes(2)
	run, ok := e.placeRun()
	if !ok || run.DiskMB != need || !alive(pid) || len(e.actions.read().acquired) != 1 {
		t.Fatalf("reload/restart lost frozen claim: run=%+v acquired=%v", run, e.actions.read().acquired)
	}
	out := e.status()
	if !strings.Contains(out, fmt.Sprintf("%d MB its places reserve", need)) {
		t.Fatalf("status lost frozen disk claim: %s", out)
	}
	t.Logf("After pool diskMB=0 and coordinator restart, original claim remains: %d MB\n$ runner-up status\n%s", run.DiskMB, out)
	e.endJob(pid)
	e.eventually("second job starts after first finishes", func() bool { p, _ := e.containerIn("box-2"); return p > 0 })
	second, _ := e.containerIn("box-2")
	if got := e.actions.read().acquired; len(got) != 2 || got[1] != 91002 {
		t.Fatalf("second not acquired exactly once after release: %v", got)
	}
	e.startJob(second)
	e.endJob(second)
	e.eventually("second job releases its place", func() bool { return poolDiskPlaceFree(e, "box-2") })
	if code := e.stop(); code != 0 {
		t.Fatalf("stop=%d", code)
	}
	t.Logf("After completion, second acquired: %v; both jobs finished.\n%s", e.actions.read().acquired, e.logs())
}

// Intent (README, "Free-disk floor"; review R1): even when the setup drops
// every disk need and optionally removes the running place, its frozen need
// still gates new starts through reload and restart. On macOS, pointing the
// real disk reader at the real /dev volume produces zero free MB without
// filling or mocking the operator's disk. No VM or disk data is created there.
func TestPoolDiskCoordinatorLiveDroppedNeeds(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("uses macOS TART_HOME volume selection to read zero free space at /dev")
	}
	for _, departed := range []bool{false, true} {
		t.Run(fmt.Sprintf("departed=%v", departed), func(t *testing.T) {
			e := poolDiskPairE2E(t)
			e.cfg.Pools[0].DiskMB = 1
			e.save()
			poolDiskSend(t, e, "ru-linux", 92001, time.Hour)
			e.serve()
			e.eventually("first job starts", func() bool { pid, _ := e.container(); return pid > 0 })
			pid, _ := e.container()
			e.startJob(pid)
			e.eventually("first job is running", func() bool { r, ok := e.placeRun(); return ok && r.Started })
			e.cfg.Pools[0].DiskMB = 0
			if departed {
				run, _ := e.placeRun()
				t.Cleanup(func() {
					if run.PID > 1 {
						syscall.Kill(-run.PID, syscall.SIGKILL)
					}
				})
				e.cfg.Machines[0].Places = e.cfg.Machines[0].Places[1:]
				e.cfg.Machines[0].Places[0].Pools = []string{"ru-linux", "ru-second"}
			}
			e.save()
			e.passes(2)
			if code := e.stop(); code != 0 {
				t.Fatalf("stop=%d", code)
			}
			e.env = append(e.env, "TART_HOME=/dev")
			if d := poolDiskRead(t, e); d.FreeMB != 0 {
				t.Fatalf("/dev is not the expected real zero-free volume: %+v", d)
			}
			// Refresh before submitting work: a still-fresh pre-restart reading
			// is allowed by the documented thirty-second freshness window.
			e.serve()
			e.eventually("real zero-free reading is persisted despite all configured needs being removed", func() bool {
				d := e.saved().Disk["box"]
				return d.Path == "/dev" && d.FreeMB == 0 && d.Err == ""
			})
			poolDiskSend(t, e, "ru-second", 92002, 0)
			e.eventually("second job waits", func() bool { return len(e.waiting()) == 1 })
			e.passes(2)
			out := e.status()
			if len(e.actions.read().acquired) != 1 || !alive(pid) {
				t.Fatalf("claim vanished after dropping every need: acquired=%v\n%s", e.actions.read().acquired, out)
			}
			if !strings.Contains(out, "under 1 MB its places reserve") {
				t.Fatalf("status omitted the frozen claim holding the second job: acquired=%v\n%s", e.actions.read().acquired, out)
			}
			t.Logf("All pools now need zero, no floor, departed=%v; /dev has zero free MB, running job still claims 1 MB.\n$ runner-up status\n%s", departed, out)
			e.endJob(pid)
			e.eventually("zero-need second job starts after frozen claim ends", func() bool { p, _ := e.containerIn("box-2"); return p > 0 })
			second, _ := e.containerIn("box-2")
			e.startJob(second)
			e.endJob(second)
			e.eventually("second job finishes and disk reading is no longer needed", func() bool { return poolDiskPlaceFree(e, "box-2") && len(e.saved().Disk) == 0 })
			if code := e.stop(); code != 0 {
				t.Fatalf("stop=%d", code)
			}
			t.Logf("After first completion: acquired=%v; disk readings discarded, both jobs finished.\n%s", e.actions.read().acquired, e.logs())
		})
	}
}

// Intent (README, "Free-disk floor"): the highest-ranked disk-blocked job
// keeps room on its machine even against a later job needing no disk. A
// smaller need lets both proceed without changing the real volume.
func TestPoolDiskCoordinatorLiveQueueGuard(t *testing.T) {
	e := poolDiskPairE2E(t)
	e.cfg.Pools[0].DiskMB = 1 << 50
	e.save()
	poolDiskSend(t, e, "ru-linux", 93001, time.Hour)
	poolDiskSend(t, e, "ru-second", 93002, 0)
	e.serve()
	e.eventually("both jobs queued and real disk read", func() bool { return len(e.waiting()) == 2 && !e.saved().Disk["box"].At.IsZero() })
	e.passes(2)
	if got := e.actions.read(); len(got.acquired) != 0 || len(got.jits) != 0 {
		t.Fatalf("later zero-need job stole reserved room: acquired=%v jits=%d", got.acquired, len(got.jits))
	}
	t.Logf("Highest-ranked job needs 1125899906842624 MB, later job needs zero; neither acquired.\n$ runner-up status\n%s", e.status())
	e.cfg.Pools[0].DiskMB = 1
	e.save()
	e.eventually("both jobs start after the leader's need fits", func() bool { a, _ := e.container(); b, _ := e.containerIn("box-2"); return a > 0 && b > 0 })
	for _, id := range []string{"box-1", "box-2"} {
		pid, _ := e.containerIn(id)
		e.startJob(pid)
		e.endJob(pid)
	}
	e.eventually("both jobs finish", func() bool { return !e.busy() && poolDiskPlaceFree(e, "box-2") })
	if code := e.stop(); code != 0 {
		t.Fatalf("stop=%d", code)
	}
	t.Logf("After need falls to 1 MB: acquired=%v; both jobs completed.\n%s", e.actions.read().acquired, e.logs())
}

// Intent (README, "Borrowing a virtual Mac", "Free-disk floor"; review R2):
// the actual borrow CLI must report its pool's disk shortage, not merely
// "waiting for placement", then grant and freeze the need when it fits.
// Only VM inventory/cleanup are simulated; disk dispatch runs the real agent.
func TestPoolDiskBorrowCLILiveReasonAndRecovery(t *testing.T) {
	e := borrowE2E(t)
	e.env = append(e.env, "TART_HOME="+filepath.Join(e.dir, "tart"), "HOME="+e.dir)
	path := e.cfg.Machines[0].Agent
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body = []byte(strings.Replace(string(body), "case \"$2\" in", "case \"$2\" in\ndisk) exec '"+runnerUp(t)+"' \"$@\" ;;", 1))
	if err := os.WriteFile(path, body, 0700); err != nil {
		t.Fatal(err)
	}
	e.cfg.Pools[0].DiskMB = 1 << 50
	e.save()
	e.serve()
	client, output := startLiveBorrow(t, e, "disk-borrow", 5)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("borrow CLI transcript:\n%s", readBorrowOutput(output))
		}
	})
	e.eventually("borrow explains its actual pool disk need", func() bool { return strings.Contains(readBorrowOutput(output), "under 1125899906842624 MB for this job") })
	if _, err := os.Stat(filepath.Join(e.dir, "disk-borrow-started")); !os.IsNotExist(err) {
		t.Fatal("disk-blocked borrow command started")
	}
	t.Logf("Disk-blocked borrow CLI:\n%s", readBorrowOutput(output))
	e.cfg.Pools[0].DiskMB = 1
	e.save()
	borrowStarted(t, e, "disk-borrow")
	run, ok := e.runIn("box-1")
	if !ok || run.DiskMB != 1 {
		t.Fatalf("granted borrow did not freeze its pool's disk need: %+v", run)
	}
	finishLiveBorrow(t, e, "disk-borrow", client)
	e.eventually("borrow releases place", func() bool { return !e.busy() })
	if code := e.stop(); code != 0 {
		t.Fatalf("stop=%d", code)
	}
	t.Logf("Borrow grant froze 1 MB and command finished successfully:\n%s\n%s", readBorrowOutput(output), e.logs())
}
