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
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// The public agent command reports ordinary writable space, not total free
// blocks. df is the independent oracle. Nonexistent place folders must not
// require creating them; on macOS TART_HOME must participate in the minimum.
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

// The real coordinator uses the real agent's filesystem reading. A floor
// above the entire host capacity must hold the job at the local Actions
// endpoint without acquiring or registering it. Lowering the floor releases
// it; raising it again must not kill the already-started job.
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

// A real filesystem failure (a symlink loop, not a mocked disk value) must
// fail closed. Repairing the folder must restore starts on the next reading.
// With no floor the coordinator must never ask for a disk reading at all.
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

// The documented setup contract rejects negative floors and Windows floors,
// accepts Linux/macOS floors, and the public CLI describes the chosen floor.
// Synthetic persisted state also exercises missing, equal, and low readings
// through the actual status command without substituting a status function.
func TestDiskFloorCLIConfigAndStatus(t *testing.T) {
	e := newE2E(t)
	for _, tc := range []struct {
		os    string
		floor int
		want  string
	}{
		{"", -1, "minFreeDiskMB must not be negative"},
		{"windows", 40960, "minFreeDiskMB is read only on Linux and macOS machines"},
		{"", 40960, "a place starts only while 40960 MB of disk is free"},
	} {
		e.cfg.Machines[0].OS = tc.os
		e.cfg.Machines[0].MinFreeDiskMB = tc.floor
		if err := config.SaveConfig(e.config, e.cfg); err != nil {
			t.Fatal(err)
		}
		cmd := testrun.Command(t, runnerUp(t), "check-config", "--config", e.config)
		cmd.Env = e.env
		out, err := cmd.CombinedOutput()
		if !strings.Contains(string(out), tc.want) || (tc.floor < 0 || tc.os == "windows") != (err != nil) {
			t.Fatalf("check-config os=%s floor=%d: %v\n%s", tc.os, tc.floor, err, out)
		}
		t.Logf("$ runner-up check-config (os=%s minFreeDiskMB=%d)\n%s", tc.os, tc.floor, out)
	}
	for _, tc := range []struct {
		reading any
		want    string
	}{
		{nil, "busy (free disk not read yet)"},
		{map[string]any{"at": time.Now().UTC(), "freeMB": 40959, "path": "/synthetic-volume"}, "busy (free disk 40959 MB at /synthetic-volume, under the floor 40960 MB)"},
		{map[string]any{"at": time.Now().UTC(), "freeMB": 40960, "path": "/synthetic-volume"}, ") free\n"},
	} {
		st := map[string]any{}
		if tc.reading != nil {
			st["disk"] = map[string]any{"box": tc.reading}
		}
		if err := config.WriteJSON(filepath.Join(e.cfg.StateDir, "state.json"), st); err != nil {
			t.Fatal(err)
		}
		out := e.status()
		if !strings.Contains(out, tc.want) {
			t.Fatalf("status: %s, want %q", out, tc.want)
		}
		t.Logf("$ runner-up status (synthetic saved disk reading %v)\n%s", tc.reading, out)
	}
}
