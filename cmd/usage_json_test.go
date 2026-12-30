package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/coordinator"
)

func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Intent (issue #69; VISION.md): `runner-up usage --json` emits one add-only
// JSON object per pool with reservations and sampled usage, using null for
// unavailable or withheld tart guest readings above the guest's size.
func TestUsageJSONWithholdsGuestReadingsAboveTheGuestsSize(t *testing.T) {
	cfg := initialSetup(t)
	files, err := filepath.Glob(filepath.Join("testdata", "usage", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("records: %v %v", files, err)
	}
	usageDir := filepath.Join(cfg.StateDir, "usage")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(usageDir, filepath.Base(f)), b)
	}
	records, err := coordinator.ReadUsage(cfg)
	if err != nil || len(records) != len(files) {
		t.Fatalf("records: %d %v", len(records), err)
	}
	if err := config.WriteJSON(filepath.Join(usageDir, "unavail.json"), coordinator.UsageRecord{
		Pool: records[0].Pool, Machine: "box", Provider: config.ProviderDocker, Place: "box-1",
		StartedAt:   time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC),
		FinishedAt:  time.Date(2026, 11, 4, 10, 1, 0, 0, time.UTC),
		Reservation: config.Share{Cores: 2, MemoryMB: 4096},
	}); err != nil {
		t.Fatal(err)
	}

	cfg.Pools = nil
	seen := map[string]bool{}
	for _, r := range records {
		if !seen[r.Pool] {
			seen[r.Pool] = true
			cfg.Pools = append(cfg.Pools, config.Pool{Label: r.Pool, Cores: r.Reservation.Cores, MemoryMB: r.Reservation.MemoryMB})
		}
	}
	cfg.Pools = append(cfg.Pools, config.Pool{Label: "ru-empty"})

	var out, errOut bytes.Buffer
	if code := usageReportJSON(cfg, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("usageReportJSON exited %d, stderr=%q", code, errOut.String())
	}
	if strings.Contains(out.String(), cfg.StateDir) {
		t.Errorf("state directory in output:\n%s", out.String())
	}
	for _, field := range []string{`"records": []`, `"configuredSize": null`, `"usage": null`, `"peakCores": null`, `"peakMemoryMB": null`, `"startedAt": "2026-11-04T10:00:00Z"`} {
		if !strings.Contains(out.String(), field) {
			t.Errorf("missing %s in:\n%s", field, out.String())
		}
	}
	if strings.Contains(out.String(), "-08:00") {
		t.Errorf("times are not UTC:\n%s", out.String())
	}
	var got usageOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got.Pools) != len(cfg.Pools) {
		t.Fatalf("unmarshal err=%v pools=%d\n%s", err, len(got.Pools), out.String())
	}
	if empty := got.Pools[len(got.Pools)-1]; empty.Pool != "ru-empty" || empty.ConfiguredSize != nil || len(empty.Records) != 0 {
		t.Errorf("empty pool = %+v", empty)
	}

	withheld, sawUnavail := 0, false
	for _, p := range got.Pools {
		for _, rec := range p.Records {
			if rec.Usage == nil {
				sawUnavail = true
				continue
			}
			if rec.Usage.Scope == "guest" {
				if rec.Usage.PeakCores != nil && *rec.Usage.PeakCores > float64(rec.Reservation.Cores) {
					t.Errorf("guest peakCores %.2f exceeded reservation %d", *rec.Usage.PeakCores, rec.Reservation.Cores)
				}
				if rec.Usage.PeakMemoryMB != nil && *rec.Usage.PeakMemoryMB > float64(rec.Reservation.MemoryMB) {
					t.Errorf("guest peakMemoryMB %.1f exceeded reservation %d", *rec.Usage.PeakMemoryMB, rec.Reservation.MemoryMB)
				}
				if rec.Usage.PeakCores == nil || rec.Usage.PeakMemoryMB == nil {
					if !rec.Usage.ReadAboveGuestSize {
						t.Errorf("withheld guest reading missing readAboveGuestSize: %+v", rec.Usage)
					}
					withheld++
				}
			}
		}
	}
	if !sawUnavail || withheld == 0 {
		t.Errorf("sawUnavail=%v withheld=%d", sawUnavail, withheld)
	}
}

// Intent (issue #69): a read error in `usage --json` writes nothing to stdout,
// writes the error to stderr, and exits 1; default text output stays unchanged.
func TestUsageJSONErrorAndTextFallback(t *testing.T) {
	cfg := initialSetup(t)
	var textOut bytes.Buffer
	if code := usageReport(cfg, &textOut, io.Discard); code != 0 || !strings.Contains(textOut.String(), "no finished-job readings yet") {
		t.Fatalf("usageReport exited %d: %q", code, textOut.String())
	}
	mustWrite(t, filepath.Join(cfg.StateDir, "usage", "broken.json"), []byte(`{not json`))
	var out, errOut bytes.Buffer
	if code := usageReportJSON(cfg, &out, &errOut); code != 1 || out.Len() != 0 || !strings.Contains(errOut.String(), "could not read resource readings") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
}

// Intent (issue #69): `--json` is accepted only on `status` and `usage`,
// shown on their `-h`, and CLI errors with `--json` keep stdout empty with exit 2.
func TestJSONFlagCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the coordinator's commands run only on Linux and macOS")
	}
	for _, name := range []string{"status", "usage"} {
		if _, stderr, code := cliRun(t, name, "-h"); code != 0 || !strings.Contains(stderr, "-json") {
			t.Errorf("runner-up %s -h exited %d: %q", name, code, stderr)
		}
	}
	for _, name := range []string{"serve", "update", "check-config"} {
		if _, stderr, code := cliRun(t, name, "-h"); code != 0 || strings.Contains(stderr, "-json") {
			t.Errorf("runner-up %s -h exited %d: %q", name, code, stderr)
		}
	}
	setup := cliSetup(t)
	for _, name := range []string{"status", "usage"} {
		stdout, stderr, code := cliRun(t, name, "--json", "--config", setup)
		var obj map[string]any
		if code != 0 || stderr != "" || json.Unmarshal([]byte(stdout), &obj) != nil {
			t.Fatalf("runner-up %s --json exited %d, stderr=%q, stdout=%q", name, code, stderr, stdout)
		}
	}
	missing := filepath.Join(t.TempDir(), "missing.json")
	for _, args := range [][]string{
		{"status", "--json", "--config", missing},
		{"usage", "--json", "--config", missing},
		{"status", "--json", "--config", setup, "stray"},
		{"usage", "--json", "--config", setup, "stray"},
	} {
		if stdout, stderr, code := cliRun(t, args...); code != 2 || stdout != "" || strings.TrimSpace(stderr) == "" {
			t.Errorf("runner-up %s exited %d, stdout=%q, stderr=%q", strings.Join(args, " "), code, stdout, stderr)
		}
	}
}

// Intent (issue #69): a 1-sample `process-group` usage record never measured
// CPU, so `usage --json` reports `peakCores: null` without setting
// `readAboveGuestSize`, while text `usage` keeps `0.00 cores`; a 1-sample
// `guest` reading did measure CPU and keeps its numeric `peakCores`.
func TestUsageJSONSingleSampleProcessGroupHasNullPeakCores(t *testing.T) {
	cfg := initialSetup(t)
	cfg.Pools = []config.Pool{{Label: "ru-host", Cores: 2, MemoryMB: 4096}, {Label: "ru-mac", Cores: 4, MemoryMB: 8192}}
	usageDir := filepath.Join(cfg.StateDir, "usage")
	if err := os.MkdirAll(usageDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := config.WriteJSON(filepath.Join(usageDir, "host-short.json"), coordinator.UsageRecord{
		Pool: "ru-host", Machine: "box", Provider: config.ProviderHost, Place: "box-1",
		StartedAt:   time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC),
		FinishedAt:  time.Date(2026, 11, 5, 10, 0, 1, 0, time.UTC),
		Reservation: config.Share{Cores: 2, MemoryMB: 4096},
		Usage: &agent.Usage{
			Scope:        "process-group",
			Samples:      1,
			PeakCores:    0,
			PeakMemoryMB: 128.5,
			Seconds:      0.4,
			Incomplete:   true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteJSON(filepath.Join(usageDir, "guest-short.json"), coordinator.UsageRecord{
		Pool: "ru-mac", Machine: "mac", Provider: config.ProviderTart, Place: "mac-1",
		StartedAt:   time.Date(2026, 11, 5, 10, 1, 0, 0, time.UTC),
		FinishedAt:  time.Date(2026, 11, 5, 10, 1, 2, 0, time.UTC),
		Reservation: config.Share{Cores: 4, MemoryMB: 8192},
		Usage: &agent.Usage{
			Scope:        "guest",
			Samples:      1,
			PeakCores:    0.5,
			PeakMemoryMB: 2048,
			Seconds:      1.2,
			Incomplete:   true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	var jsonOut, errOut bytes.Buffer
	if code := usageReportJSON(cfg, &jsonOut, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("usageReportJSON exited %d, stderr=%q", code, errOut.String())
	}
	var got usageOutput
	if err := json.Unmarshal(jsonOut.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, jsonOut.String())
	}
	if len(got.Pools) != 2 || len(got.Pools[0].Records) != 1 || len(got.Pools[1].Records) != 1 {
		t.Fatalf("unexpected pools: %+v", got.Pools)
	}

	hostUsage := got.Pools[0].Records[0].Usage
	if hostUsage == nil || hostUsage.PeakCores != nil || hostUsage.PeakMemoryMB == nil || *hostUsage.PeakMemoryMB != 128.5 || hostUsage.ReadAboveGuestSize {
		t.Errorf("1-sample process-group usage = %+v, want peakCores=nil peakMemoryMB=128.5 readAboveGuestSize=false", hostUsage)
	}
	if strings.Contains(jsonOut.String(), `"readAboveGuestSize"`) {
		t.Errorf("unexpected readAboveGuestSize in JSON:\n%s", jsonOut.String())
	}

	guestUsage := got.Pools[1].Records[0].Usage
	if guestUsage == nil || guestUsage.PeakCores == nil || *guestUsage.PeakCores != 0.5 {
		t.Errorf("1-sample guest usage = %+v, want peakCores=0.5", guestUsage)
	}

	var textOut bytes.Buffer
	if code := usageReport(cfg, &textOut, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("usageReport exited %d, stderr=%q", code, errOut.String())
	}
	if !strings.Contains(textOut.String(), "peak 0.00 cores, 128.5 MB (process-group, 1 samples, 0.4s, incomplete)") {
		t.Errorf("text usage changed for 1-sample process-group:\n%s", textOut.String())
	}
}
