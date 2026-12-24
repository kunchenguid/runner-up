//go:build linux || darwin

package cmd

import (
	"strings"
	"testing"

	"github.com/kunchenguid/runner-up/internal/config"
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

// Intent (README, "Free-disk floor", diskMB): check-config accepts a pool's
// nonnegative free-disk need on Linux and macOS machines and says it, but
// rejects a negative one and one a Windows machine's place serves, whose
// disk is never read.
func TestPoolDiskConfigCLI(t *testing.T) {
	for _, tc := range []struct {
		name string
		os   string
		need int
		want string
	}{
		{"negative", "", -1, `pool "ru-linux": diskMB must not be negative`},
		{"windows", "windows", 20480, `place "box-1", pool "ru-linux": the pool's diskMB is read only on Linux and macOS machines`},
		{"windows-none", "windows", 0, ""},
		{"unix", "", 20480, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newE2E(t)
			e.cfg.Pools[0].DiskMB = tc.need
			m := &e.cfg.Machines[0]
			m.OS = tc.os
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
			} else if line := "pool ru-linux: each job starts only while 20480 MB of disk is free beside its machine's floor and what its running jobs need"; tc.need > 0 && !strings.Contains(string(out), line) {
				t.Fatalf("check-config omitted the pool's disk need: %s", out)
			}
			t.Logf("$ runner-up check-config (OS=%s pool diskMB=%d)\n%s", tc.os, tc.need, out)
		})
	}
}

// Intent (README, "Free-disk stop line"; VISION.md: a setup that silently
// does less than it says is refused): check-config says what a stop line
// does, and rejects one that could stop nothing, or that sits where a job
// may start.
func TestStopLineConfigCLI(t *testing.T) {
	for _, tc := range []struct {
		name        string
		provider    string
		floor, line int
		want        string
	}{
		{"negative", config.ProviderKVM, 14336, -1, "stopBelowFreeDiskMB must not be negative"},
		{"no floor", config.ProviderKVM, 0, 5120, "stopBelowFreeDiskMB must be under its minFreeDiskMB"},
		{"at the floor", config.ProviderKVM, 5120, 5120, "stopBelowFreeDiskMB must be under its minFreeDiskMB"},
		{"no virtual machine", config.ProviderDocker, 14336, 5120, "stops only jobs in tart and kvm places"},
		{"kvm", config.ProviderKVM, 14336, 5120, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newE2E(t)
			m := &e.cfg.Machines[0]
			m.MinFreeDiskMB, m.StopBelowFreeDiskMB, m.Places[0].Provider = tc.floor, tc.line, tc.provider
			m.Places[0].Image = "/srv/runner-up/ubuntu-24.04.img"
			if err := config.WriteJSON(e.config, e.cfg); err != nil {
				t.Fatal(err)
			}
			cmd := testrun.Command(t, runnerUp(t), "check-config", "--config", e.config)
			cmd.Env = e.env
			out, err := cmd.CombinedOutput()
			if (err == nil) != (tc.want == "") {
				t.Fatalf("check-config: %v: %s; want rejection %q", err, out, tc.want)
			}
			want := tc.want
			if want == "" {
				want = "under 5120 MB, the job whose virtual machine wrote the most is stopped and its disk deleted"
			}
			if !strings.Contains(string(out), want) {
				t.Fatalf("check-config says %s; want %q", out, want)
			}
			t.Logf("$ runner-up check-config (provider=%s minFreeDiskMB=%d stopBelowFreeDiskMB=%d)\n%s", tc.provider, tc.floor, tc.line, out)
		})
	}
}
