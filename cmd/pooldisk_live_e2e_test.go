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

// Intent (README, "Free-disk floor"): after a setup edit drops every disk
// need, even if it removes the running place, that place's held need still
// holds new starts through a coordinator restart, and runner-up status says
// so for the remaining place. On macOS, pointing the real disk reader at the
// real /dev volume produces zero free MB without filling or mocking the
// operator's disk. No VM or disk data is created there.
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

// Intent (README, "Borrowing a virtual Mac", "Free-disk floor"):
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
	e.eventually("borrow explains its actual pool disk need", func() bool {
		return strings.Contains(readBorrowOutput(output), "under 1125899906842624 MB for this job")
	})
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
