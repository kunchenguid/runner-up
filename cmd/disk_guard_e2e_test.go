//go:build linux || darwin

package cmd

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/lock"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// Intent (README, "Free-disk floor"): check-config accepts an optional
// nonnegative floor on Linux and macOS, but rejects a floor on Windows.
// Run the public CLI so a validation rule disconnected from loading cannot pass.
func TestDiskFloorConfigCLI(t *testing.T) {
	for _, tc := range []struct {
		name  string
		os    string
		floor int
		want  string
	}{
		{"negative", "", -1, "minFreeDiskMB must not be negative"},
		{"windows-floor", "windows", 40960, "minFreeDiskMB is read only on Linux and macOS"},
		{"windows-disabled", "windows", 0, ""},
		{"unix", "", 40960, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newE2E(t)
			m := &e.cfg.Machines[0]
			m.OS, m.MinFreeDiskMB = tc.os, tc.floor
			if tc.os == "windows" {
				m.Places[0].Provider = config.ProviderAccount
			}
			if err := config.WriteJSON(e.config, e.cfg); err != nil {
				t.Fatal(err)
			}
			cmd := testrun.Command(t, runnerUp(t), "check-config", "--config", e.config)
			cmd.Env = e.env
			out, err := cmd.CombinedOutput()
			if tc.want != "" {
				if err == nil || !strings.Contains(string(out), tc.want) {
					t.Fatalf("check-config: %v: %s; want rejection %q", err, out, tc.want)
				}
			} else if err != nil {
				t.Fatalf("check-config: %v: %s", err, out)
			} else if tc.floor > 0 && !strings.Contains(string(out), "40960 MB of disk is free") {
				t.Fatalf("check-config omitted the disk floor: %s", out)
			}
			t.Logf("$ runner-up check-config (OS=%s minFreeDiskMB=%d)\n%s", tc.os, tc.floor, out)
		})
	}
}

// Intent (README, "Free-disk floor"): a reading older than half a minute
// cannot admit another job. Delay the external registration of the first
// runner past that boundary, then require a second real agent reading before
// the coordinator registers the next runner. Reusing the old placement plan
// without rechecking freshness would register both on the first reading.
func TestDiskFloorCoordinatorLiveStaleReading(t *testing.T) {
	e := newE2E(t)
	e.env = append(e.env, "TART_HOME="+filepath.Join(e.dir, "tart"))
	e.cfg.Machines[0].Cores = 8
	e.cfg.Machines[0].MemoryMB = 16384
	e.cfg.Machines[0].MinFreeDiskMB = 1
	p := e.cfg.Machines[0].Places[0]
	p.ID = "box-2"
	e.cfg.Machines[0].Places = append(e.cfg.Machines[0].Places, p)
	e.save()

	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	var once sync.Once
	handler := e.actions.Server.Config.Handler
	e.actions.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/generatejitconfig") {
			once.Do(func() {
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})
			ssh, err := os.ReadFile(filepath.Join(e.dir, "ssh.log"))
			if err != nil {
				t.Error(err)
			}
			reads := strings.Count(string(ssh), "'agent' 'disk'")
			e.actions.mu.Lock()
			registrations := len(e.actions.jits)
			e.actions.mu.Unlock()
			if registrations > 0 && reads < 2 {
				t.Errorf("second runner registered using stale disk reading: reads=%d", reads)
			}
			t.Logf("Registration %d: real agent disk commands=%d", registrations+1, reads)
		}
		handler.ServeHTTP(w, r)
	})
	e.actions.send(
		scaleset.JobAvailable{JobMessageBase: jobMessage(verifyJob(t), scaleset.MessageTypeJobAvailable)},
		scaleset.JobAvailable{JobMessageBase: jobMessage(journeysJob(t), scaleset.MessageTypeJobAvailable)},
	)
	e.serve()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("first registration did not reach the local Actions endpoint")
	}
	// The documented freshness limit is 30 seconds, independent of the
	// implementation's cadence constants. No disk space is consumed here.
	time.Sleep(32 * time.Second)
	unblock()
	e.eventually("both runners register after the stale reading is refreshed", func() bool {
		return len(e.actions.read().jits) == 2
	})
	for _, id := range []string{"box-1", "box-2"} {
		e.eventually("runner starts in "+id, func() bool { pid, _ := e.containerIn(id); return pid > 0 })
		pid, _ := e.containerIn(id)
		e.startJob(pid)
		e.endJob(pid)
	}
	e.eventually("both runners finish", func() bool {
		for _, id := range []string{"box-1", "box-2"} {
			held, err := lock.HeldBy(filepath.Join(e.cfg.PlaceDir(id), "busy.lock"))
			if err != nil || held {
				return false
			}
		}
		return true
	})
	if code := e.stop(); code != 0 {
		t.Fatalf("coordinator exit=%d\n%s", code, e.logs())
	}
	t.Log(e.logs())
}
