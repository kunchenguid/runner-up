//go:build !windows

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/coordinator"
	"github.com/kunchenguid/runner-up/internal/lock"
)

// Intent (README, "Setting up" and "Job sizes and readings"): status must
// describe the pool's actual resource fit and a running job's frozen
// reservation, not its place's fallback size.
func TestStatusUsesPoolSizesAndRunningReservations(t *testing.T) {
	cfg := initialSetup(t)
	cfg.Pools[0].Cores, cfg.Pools[0].MemoryMB = 4, 8192
	cfg.Machines = []config.Machine{{Name: "mac", Cores: macTartProbe.Cores, RoomCores: 1, MemoryMB: macTartProbe.MemoryMB,
		Places: []config.Place{
			{ID: "busy", Provider: config.ProviderHost, Pools: []string{"ru-linux"}, Cores: 2, MemoryMB: 4096},
			{ID: "idle", Provider: config.ProviderHost, Pools: []string{"ru-linux"}, Cores: 2, MemoryMB: 4096},
		},
	}}
	cfg.Defaults()
	os.MkdirAll(cfg.PlaceDir("busy"), 0700)
	held, err := lock.Busy(filepath.Join(cfg.PlaceDir("busy"), "busy.lock"))
	if err != nil || held == nil {
		t.Fatalf("lock: %v", err)
	}
	defer held.Close()
	reservation := config.Share{Cores: 6, MemoryMB: 8192}
	if err := config.WriteJSON(filepath.Join(cfg.PlaceDir("busy"), "place.json"), coordinator.PlaceRun{Started: true, Reservation: reservation}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	status(cfg, &out)
	if !strings.Contains(out.String(), fmt.Sprintf("place busy on mac (host, %d cores, %d MB) busy (%s)", reservation.Cores, reservation.MemoryMB, coordinator.BusyJob)) ||
		!strings.Contains(out.String(), fmt.Sprintf("place idle on mac (host, 2 cores, 4096 MB) busy (cores %d of %d in use", reservation.Cores, cfg.Machines[0].Budget().Cores)) {
		t.Fatalf("status used fallback sizes:\n%s", out.String())
	}
	cfg.Pools[0].Cores = 2
	out.Reset()
	status(cfg, &out)
	if !strings.Contains(out.String(), "place idle on mac (host, 2 cores, 4096 MB) free") ||
		!strings.Contains(out.String(), fmt.Sprintf("place busy on mac (host, %d cores, %d MB) busy (%s)", reservation.Cores, reservation.MemoryMB, coordinator.BusyJob)) {
		t.Fatalf("status lost a running reservation or hid a fitting pool:\n%s", out.String())
	}
	t.Logf("$ runner-up status (after reducing the next job's pool size)\n%s", out.String())
}

// Intent (issue #91; README, "Holding starts while GitHub is down"): runner-up
// status says why no job starts while the coordinator holds starts for an
// outage, and says when the status page cannot be read; with the hold off in
// the setup, it says nothing of either.
func TestStatusShowsTheHoldForGitHubsOutage(t *testing.T) {
	cfg := &config.Config{StateDir: t.TempDir(), HoldWhileGitHubDown: true}
	cfg.Defaults()
	since := time.Date(2026, 12, 11, 15, 4, 0, 0, time.UTC)
	save := func(r coordinator.OutageReading) {
		t.Helper()
		if err := config.WriteJSON(filepath.Join(cfg.StateDir, "state.json"), coordinator.SavedState{Outage: &r}); err != nil {
			t.Fatal(err)
		}
	}
	statusText := func() string {
		var out bytes.Buffer
		status(cfg, &out)
		return out.String()
	}

	save(coordinator.OutageReading{At: since, Down: true, Since: since, Components: []string{"Actions major_outage"}})
	if got := statusText(); !strings.Contains(got, "hold: GitHub reports an outage (Actions major_outage) since "+since.Local().Format(time.RFC3339)) {
		t.Fatalf("status does not show the hold:\n%s", got)
	}
	save(coordinator.OutageReading{At: since, Err: "GitHub's status page answered 503 Service Unavailable"})
	if got := statusText(); !strings.Contains(got, "hold: GitHub's status could not be read (GitHub's status page answered 503 Service Unavailable); no start is held") {
		t.Fatalf("status does not show the failed reading:\n%s", got)
	}
	cfg.HoldWhileGitHubDown = false
	if got := statusText(); strings.Contains(got, "hold:") {
		t.Fatalf("status shows a hold the setup turned off:\n%s", got)
	}
}
