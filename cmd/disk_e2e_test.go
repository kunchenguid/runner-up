//go:build linux || darwin

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// Intent (README, "Free-disk floor"): `runner-up agent disk` reports the
// space df shows available on the fullest volume its places write to,
// without making folders not made yet; on a Mac, Tart's home counts too.
func TestDiskAgentCLIReadsRealVolumes(t *testing.T) {
	e := newE2E(t)
	state := filepath.Join(e.dir, "not-created", "state")
	for _, tart := range []string{filepath.Join(e.dir, "not-created", "tart"), "/dev"} {
		cmd := testrun.Command(t, runnerUp(t), "agent", "disk")
		cmd.Env = append(e.env, "XDG_STATE_HOME="+state, "TART_HOME="+tart)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("agent disk: %v: %s", err, out)
		}
		var disk agent.Disk
		if err := json.Unmarshal(out, &disk); err != nil {
			t.Fatal(err)
		}
		paths := []string{e.dir}
		if runtime.GOOS == "darwin" && tart == "/dev" {
			paths = append(paths, tart)
		}
		least := int64(1 << 62)
		for _, path := range paths {
			df, err := testrun.Command(t, "df", "-kP", path).CombinedOutput()
			if err != nil {
				t.Fatalf("df: %v: %s", err, df)
			}
			lines := strings.Split(strings.TrimSpace(string(df)), "\n")
			fields := strings.Fields(lines[len(lines)-1])
			kb, err := strconv.ParseInt(fields[3], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			if kb/1024 < least {
				least = kb / 1024
			}
			t.Logf("$ df -kP %s\n%s", path, df)
		}
		// Another process may write between these two real volume readings.
		if delta := int64(disk.FreeMB) - least; delta < -64 || delta > 64 {
			t.Fatalf("agent disk %s disagrees with df minimum %d MB", out, least)
		}
		wantPath := filepath.Join(state, "runner-up", "agent")
		if runtime.GOOS == "darwin" && tart == "/dev" {
			wantPath = tart
		}
		if disk.Path != wantPath {
			t.Fatalf("agent reports path %q, want fullest volume %q", disk.Path, wantPath)
		}
		t.Logf("$ runner-up agent disk (XDG_STATE_HOME=%s TART_HOME=%s)\n%s", state, tart, out)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("agent disk created its state directory: %v", err)
	}
}

// Intent (README, "Free-disk floor"): the coordinator holds a job at GitHub,
// acquiring and registering nothing, while the agent's real reading is under
// the floor, and status and the log say so; a lower floor lets it start, and
// the floor never stops a job that has started.
func TestDiskFloorCoordinatorLiveRecovery(t *testing.T) {
	e := newE2E(t)
	e.env = append(e.env, "TART_HOME="+filepath.Join(e.dir, "tart"))
	e.cfg.Machines[0].MinFreeDiskMB = 1 << 50
	e.save()
	e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)})
	e.serve()
	e.eventually("the coordinator saves a real disk reading and the waiting job", func() bool {
		return !e.saved().Disk["box"].At.IsZero() && len(e.waiting()) == 1
	})
	e.passes(2)
	seen := e.actions.read()
	if len(seen.acquired) != 0 || len(seen.jits) != 0 || e.busy() {
		t.Fatal("a job was acquired, registered, or locked below the disk floor")
	}
	out := e.status()
	if !strings.Contains(out, "under the floor 1125899906842624 MB") {
		t.Fatalf("status omitted the disk floor: %s", out)
	}
	t.Logf("Below floor: acquired=%d registered=%d lockHeld=%v\n$ runner-up status\n%s", len(seen.acquired), len(seen.jits), e.busy(), out)
	if !e.logged("the machine's free disk is under its floor") {
		t.Fatal("missing floor transition log")
	}

	e.cfg.Machines[0].MinFreeDiskMB = 1
	e.save()
	e.eventually("a job starts after the floor is lowered", func() bool { pid, _ := e.container(); return pid > 0 })
	pid, _ := e.container()
	e.startJob(pid)
	e.eventually("the runner reports the job started", func() bool { r, ok := e.placeRun(); return ok && r.Started })
	seen = e.actions.read()
	if len(seen.acquired) != 1 || len(seen.jits) != 1 {
		t.Fatalf("after recovery: acquired=%v registrations=%d", seen.acquired, len(seen.jits))
	}
	e.cfg.Machines[0].MinFreeDiskMB = 1 << 50
	e.save()
	e.passes(4)
	if !alive(pid) {
		t.Fatal("raising the floor killed an already-started job")
	}
	t.Logf("Recovered: acquired=%v registered=%d; raised floor again, running PID %d remains alive\n$ runner-up status\n%s", seen.acquired, len(seen.jits), pid, e.status())
	e.endJob(pid)
	e.eventually("the completed job frees its place", func() bool { return !e.busy() })
	if code := e.stop(); code != 0 {
		t.Fatalf("coordinator exit=%d\n%s", code, e.logs())
	}
	t.Log(e.logs())
}

// Intent (README, "Free-disk floor"): after a busy place lets its last
// successful reading age past thirty seconds, a waiting job must not reuse
// that reading when the disk command becomes unavailable. The oracle is
// zero new acquisitions and registrations until a real agent read succeeds.
func TestDiskFloorCoordinatorLiveStaleReading(t *testing.T) {
	e := newE2E(t)
	e.env = append(e.env, "TART_HOME="+filepath.Join(e.dir, "tart"))
	e.cfg.Machines[0].MinFreeDiskMB = 1
	e.save()
	// Only the disk transport fails after the marker appears. All other
	// commands still execute the real agent, including the active job.
	ssh := strings.Replace(fakeSSH, "cd \"$HOME\"", `case "$last" in
*"'agent' 'disk'"*)
  if [ -e "$E2E_DIR/disk-offline" ]; then
    echo 'disk command temporarily unavailable' >&2
    exit 1
  fi
  ;;
esac
cd "$HOME"`, 1)
	if err := os.WriteFile(filepath.Join(e.dir, "bin", "ssh"), []byte(ssh), 0o755); err != nil {
		t.Fatal(err)
	}
	e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)})
	e.serve()
	e.eventually("the first runner starts", func() bool { pid, _ := e.container(); return pid > 0 })
	pid, _ := e.container()
	e.startJob(pid)
	e.eventually("the first job is running", func() bool { r, ok := e.placeRun(); return ok && r.Started })
	first := e.saved().Disk["box"]
	if first.At.IsZero() || first.Err != "" || first.FreeMB < 1 {
		t.Fatalf("no initial successful real disk reading: %+v", first)
	}
	if err := os.WriteFile(filepath.Join(e.dir, "disk-offline"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Wall-clock aging exercises the real freshness bound, not a fake clock.
	if wait := time.Until(first.At.Add(32 * time.Second)); wait > 0 {
		time.Sleep(wait)
	}
	if got := e.saved().Disk["box"]; !got.At.Equal(first.At) {
		t.Fatalf("disk was read while the only place was busy: first=%+v latest=%+v", first, got)
	}
	job := jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)
	job.RunnerRequestID++
	e.actions.send(scaleset.JobAvailable{JobMessageBase: job})
	e.endJob(pid)
	e.eventually("the second job waits on a failed refresh", func() bool {
		return !e.busy() && len(e.waiting()) == 1 && e.saved().Disk["box"].Err != ""
	})
	e.passes(2)
	seen := e.actions.read()
	if len(seen.acquired) != 1 || len(seen.jits) != 1 {
		t.Fatalf("stale success admitted another job: acquisitions=%v registrations=%d", seen.acquired, len(seen.jits))
	}
	t.Logf("Initial real disk reading: %+v; age=%s. After the first job ends, acquisitions=%v registrations=%d (no second acquisition).\n$ runner-up status\n%s", first, time.Since(first.At), seen.acquired, len(seen.jits), e.status())
	if err := os.Remove(filepath.Join(e.dir, "disk-offline")); err != nil {
		t.Fatal(err)
	}
	e.eventually("the second runner starts after a real disk refresh", func() bool { pid, _ := e.container(); return pid > 0 })
	pid, _ = e.container()
	seen = e.actions.read()
	if len(seen.acquired) != 2 || len(seen.jits) != 2 {
		t.Fatalf("second job did not acquire exactly once: acquisitions=%v registrations=%d", seen.acquired, len(seen.jits))
	}
	e.startJob(pid)
	e.endJob(pid)
	e.eventually("the second job finishes", func() bool { return !e.busy() })
	if code := e.stop(); code != 0 {
		t.Fatalf("coordinator exit=%d\n%s", code, e.logs())
	}
	t.Log(e.logs())
}

// Intent (README, "Free-disk floor"): a reading that fails keeps the places
// waiting, and status shows the failure, until a reading succeeds; a machine
// with no floor is never read.
func TestDiskFloorCoordinatorLiveReadFailure(t *testing.T) {
	for _, floor := range []int{1, 0} {
		t.Run(fmt.Sprintf("floor-%d", floor), func(t *testing.T) {
			e := newE2E(t)
			loop := filepath.Join(e.dir, "tart-loop")
			if err := os.Symlink(loop, loop); err != nil {
				t.Fatal(err)
			}
			e.env = append(e.env, "TART_HOME="+loop)
			if runtime.GOOS != "darwin" && floor != 0 {
				e.env = append(e.env, "XDG_STATE_HOME="+loop)
			}
			e.cfg.Machines[0].MinFreeDiskMB = floor
			e.save()
			e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)})
			e.serve()
			if floor != 0 {
				e.eventually("a failed disk reading is persisted", func() bool { return e.saved().Disk["box"].Err != "" })
				e.passes(2)
				seen := e.actions.read()
				if len(seen.acquired) != 0 || len(seen.jits) != 0 || e.busy() {
					t.Fatal("a failed disk reading allowed an acquisition, registration, or lock")
				}
				out := e.status()
				if !strings.Contains(out, "free disk unread:") || !strings.Contains(out, "too many levels of symbolic links") {
					t.Fatalf("status omitted filesystem error: %s", out)
				}
				t.Logf("Unread disk: acquired=0 registered=0 lockHeld=false\n$ runner-up status\n%s", out)
				if err := os.Remove(loop); err != nil {
					t.Fatal(err)
				}
			}
			e.eventually("a job starts with a successful reading or no floor", func() bool { pid, _ := e.container(); return pid > 0 })
			pid, _ := e.container()
			if floor == 0 {
				ssh, _ := os.ReadFile(filepath.Join(e.dir, "ssh.log"))
				if strings.Contains(string(ssh), "'agent' 'disk'") || len(e.saved().Disk) != 0 {
					t.Fatalf("no-floor machine was read: %s", ssh)
				}
				t.Log("No floor: registered a runner without any agent disk command or persisted disk reading")
			} else if !e.logged("the machine's free disk reads again") {
				t.Fatal("missing reading recovery log")
			}
			e.startJob(pid)
			e.endJob(pid)
			e.eventually("the job finishes", func() bool { return !e.busy() })
			if code := e.stop(); code != 0 {
				t.Fatalf("coordinator exit=%d\n%s", code, e.logs())
			}
			t.Log(e.logs())
		})
	}
}

// Intent (README, "Free-disk floor", diskMB): on a machine with no floor, a
// pool's free-disk need alone has the coordinator read the agent's real disk
// and hold the pool's job at GitHub, acquiring and registering nothing, while
// the reading is under the need, and status says so; a smaller need lets it
// start.
func TestPoolDiskCoordinatorLive(t *testing.T) {
	e := newE2E(t)
	e.env = append(e.env, "TART_HOME="+filepath.Join(e.dir, "tart"))
	e.cfg.Pools[0].DiskMB = 1 << 50
	e.save()
	e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)})
	e.serve()
	e.eventually("the coordinator saves a real disk reading and the waiting job", func() bool {
		return !e.saved().Disk["box"].At.IsZero() && len(e.waiting()) == 1
	})
	e.passes(2)
	seen := e.actions.read()
	if len(seen.acquired) != 0 || len(seen.jits) != 0 || e.busy() {
		t.Fatal("a job was acquired, registered, or locked with less free disk than its pool needs")
	}
	out := e.status()
	if !strings.Contains(out, "under 1125899906842624 MB for this job)") {
		t.Fatalf("status omitted the pool's disk need: %s", out)
	}
	t.Logf("Under the pool's need: acquired=%d registered=%d lockHeld=%v\n$ runner-up status\n%s", len(seen.acquired), len(seen.jits), e.busy(), out)

	e.cfg.Pools[0].DiskMB = 1
	e.save()
	e.eventually("the job starts once its pool needs less", func() bool { pid, _ := e.container(); return pid > 0 })
	pid, _ := e.container()
	run, ok := e.placeRun()
	if !ok || run.DiskMB != 1 {
		t.Fatalf("the place's record holds %+v, want the pool's need of 1 MB", run)
	}
	e.startJob(pid)
	e.endJob(pid)
	e.eventually("the job finishes", func() bool { return !e.busy() })
	if code := e.stop(); code != 0 {
		t.Fatalf("coordinator exit=%d\n%s", code, e.logs())
	}
	t.Log(e.logs())
}
