//go:build !windows

package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/agent"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/coordinator"
	"github.com/kunchenguid/runner-up/internal/lock"
	"github.com/kunchenguid/runner-up/internal/plan"
)

func runStatusJSON(t *testing.T, cfg *config.Config) (statusOutput, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := statusJSON(cfg, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("statusJSON exited %d, stderr=%q", code, errOut.String())
	}
	var got statusOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	return got, out.String()
}

func mustLock(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := lock.Busy(path)
	if err != nil || held == nil {
		t.Fatalf("lock %s: %v", path, err)
	}
	t.Cleanup(func() { held.Close() })
}

func mustWriteJSON(t *testing.T, path string, v any) {
	t.Helper()
	if err := config.WriteJSON(path, v); err != nil {
		t.Fatal(err)
	}
}

func dockerPlace(id string, pools ...string) config.Place {
	if len(pools) == 0 {
		pools = []string{"ru-linux"}
	}
	return config.Place{ID: id, Provider: config.ProviderDocker, Pools: pools, Cores: 2, MemoryMB: 4096, Image: "/private/images/secret.img"}
}

func placesByID(places []statusPlace) map[string]statusPlace {
	m := make(map[string]statusPlace, len(places))
	for _, p := range places {
		m[p.ID] = p
	}
	return m
}

// Intent (issue #69; VISION.md): `runner-up status --json` emits one valid,
// add-only JSON object with the same facts as `runner-up status` (places,
// reservations, rests, drains, outage hold, waiting, diskStopped, starting),
// RFC 3339 UTC timestamps, non-null empty arrays, and no leaked paths or SSH details.
func TestStatusJSONMatchesTextFacts(t *testing.T) {
	cfg := initialSetup(t)
	cfg.HoldWhileGitHubDown = true
	cfg.Machines = []config.Machine{
		{Name: "box", SSH: []string{"ci@private-box.internal", "-i", "/home/ci/.ssh/id_ed25519"}, Places: []config.Place{
			dockerPlace("box-1"), dockerPlace("box-2"), dockerPlace("box-3"), dockerPlace("box-4"), dockerPlace("box-5"), dockerPlace("box-6"),
		}},
		{Name: "far", SSH: []string{"ci@private-far.internal"}, Places: []config.Place{dockerPlace("far-1")}},
	}
	cfg.Defaults()

	at := time.Date(2026, 11, 3, 10, 5, 0, 0, time.FixedZone("CET", 3600))
	until := time.Now().UTC().Add(15 * time.Minute).Truncate(time.Second)

	hold := func(id string, run coordinator.PlaceRun) {
		mustLock(t, filepath.Join(cfg.PlaceDir(id), "busy.lock"))
		mustWriteJSON(t, filepath.Join(cfg.PlaceDir(id), "place.json"), run)
	}
	hold("box-2", coordinator.PlaceRun{Repo: "octo-org/app", JobName: "verify / linux", Reservation: config.Share{Cores: 4, MemoryMB: 8192}})
	hold("box-3", coordinator.PlaceRun{Repo: "octo-org/app", JobName: "affected-journeys", Started: true, Reservation: config.Share{Cores: 2, MemoryMB: 4096}})
	hold("box-4", coordinator.PlaceRun{BorrowID: "request-check", JobName: "native check", LaunchedAt: at, Reservation: config.Share{Cores: 2, MemoryMB: 4096}})

	mustWriteJSON(t, filepath.Join(cfg.StateDir, "state.json"), map[string]any{
		"waiting": []plan.Job{
			{Repo: "octo-org/app", Pool: "ru-linux", Name: "suite", QueueTime: at},
			{BorrowID: "request-two", Pool: "ru-linux", Name: "second check", QueueTime: at},
		},
		"acquired":     []map[string]any{{"job": plan.Job{Repo: "octo-org/app", Pool: "ru-linux", Name: "build"}, "place": "box-1", "at": at}},
		"unreachable":  map[string]time.Time{"far": at},
		"failedStarts": map[string]coordinator.PlaceRest{"box-5": {Failures: 5, Until: until}, "box-6": {Failures: 1, Until: at}},
		"diskStopped": []coordinator.DiskStopped{{
			DiskStop: coordinator.DiskStop{At: at, FreeMB: 122, LineMB: 10240, WrittenMB: 20480},
			Place:    "box-1", Machine: "box", Repo: "octo-org/app", Job: "disk-hog", WorkflowRunID: 98765,
		}},
		"outage": coordinator.OutageReading{At: at, Down: true, Since: at, Components: []string{"Actions major_outage"}},
	})

	got, raw := runStatusJSON(t, cfg)
	if strings.Contains(raw, "+01:00") || !strings.Contains(raw, `"at": "2026-11-03T09:05:00Z"`) {
		t.Errorf("times are not UTC:\n%s", raw)
	}
	if strings.Contains(raw, "0001-01-01") {
		t.Errorf("a missing time is written as year 1:\n%s", raw)
	}
	for _, secret := range []string{cfg.StateDir, "private-box.internal", "id_ed25519", "/private/images/secret.img", "request-check", "request-two"} {
		if strings.Contains(raw, secret) {
			t.Errorf("status --json leaked %q:\n%s", secret, raw)
		}
	}
	if !got.StateAvailable || len(got.Places) != 7 || !strings.Contains(raw, `"drains": []`) {
		t.Fatalf("stateAvailable=%v places=%d raw:\n%s", got.StateAvailable, len(got.Places), raw)
	}
	byID := placesByID(got.Places)
	if p := byID["box-1"]; p.State != "free" || p.Cores != 2 || p.MemoryMB != 4096 || p.Job != nil {
		t.Errorf("box-1 = %+v", p)
	}
	if p := byID["box-2"]; p.State != "busy" || p.Reason != "job" || p.Cores != 4 || p.MemoryMB != 8192 || p.Job == nil || p.Job.Kind != "job" || p.Job.Repo != "octo-org/app" || p.Job.Name != "verify / linux" || p.Job.Started == nil || *p.Job.Started {
		t.Errorf("box-2 = %+v (job=%+v)", p, p.Job)
	}
	if p := byID["box-3"]; p.State != "busy" || p.Reason != "job" || p.Job == nil || p.Job.Started == nil || !*p.Job.Started {
		t.Errorf("box-3 = %+v (job=%+v)", p, p.Job)
	}
	if p := byID["box-4"]; p.State != "busy" || p.Reason != "borrow" || p.Job == nil || p.Job.Kind != "borrow" || p.Job.Name != "native check" || !p.Job.Since.Equal(at) {
		t.Errorf("box-4 = %+v (job=%+v)", p, p.Job)
	}
	if p := byID["box-5"]; p.State != "resting" || p.FailedStarts != 5 || !p.Until.Equal(until) {
		t.Errorf("box-5 = %+v", p)
	}
	if p := byID["box-6"]; p.State != "free" {
		t.Errorf("box-6 = %+v, want free", p)
	}
	if p := byID["far-1"]; p.State != "resting" || p.Reason != "agent unreachable" || !p.Since.Equal(at) {
		t.Errorf("far-1 = %+v", p)
	}
	if got.Hold == nil || !got.Hold.Active || len(got.Hold.Components) != 1 || got.Hold.Components[0] != "Actions major_outage" || !got.Hold.Since.Equal(at) {
		t.Errorf("hold = %+v", got.Hold)
	}
	if len(got.Waiting) != 2 || got.Waiting[0].Kind != "job" || got.Waiting[0].Repo != "octo-org/app" || got.Waiting[1].Kind != "borrow" || got.Waiting[1].Repo != "" {
		t.Errorf("waiting = %+v", got.Waiting)
	}
	if len(got.DiskStopped) != 1 || got.DiskStopped[0].Job != "disk-hog" || got.DiskStopped[0].WorkflowRunID != 98765 || got.DiskStopped[0].WrittenMB != 20480 {
		t.Errorf("diskStopped = %+v", got.DiskStopped)
	}
	if len(got.Starting) != 1 || got.Starting[0].Name != "build" || got.Starting[0].Place != "box-1" {
		t.Errorf("starting = %+v", got.Starting)
	}
}

// Intent (issue #69): missing or corrupt state.json or place.json keeps status --json
// exiting 0 with valid JSON, stateAvailable: false, non-null empty arrays, and live locks.
func TestStatusJSONMissingAndCorruptStateFiles(t *testing.T) {
	cfg := initialSetup(t)
	cfg.Machines = []config.Machine{{Name: "box", Places: []config.Place{dockerPlace("box-1")}}}
	cfg.Defaults()

	got, raw := runStatusJSON(t, cfg)
	if got.StateAvailable {
		t.Errorf("stateAvailable = true on missing state.json")
	}
	for _, field := range []string{`"drains": []`, `"waiting": []`, `"diskStopped": []`, `"starting": []`} {
		if !strings.Contains(raw, field) {
			t.Errorf("missing %s in:\n%s", field, raw)
		}
	}

	mustWrite(t, filepath.Join(cfg.StateDir, "state.json"), []byte(`{"waiting": [{"repo": "x/y"`))
	mustLock(t, filepath.Join(cfg.PlaceDir("box-1"), "busy.lock"))
	mustWrite(t, filepath.Join(cfg.PlaceDir("box-1"), "place.json"), []byte(`{"repo": "broken`))

	got, _ = runStatusJSON(t, cfg)
	if got.StateAvailable || len(got.Waiting) != 0 {
		t.Errorf("corrupt state.json: stateAvailable=%v waiting=%+v", got.StateAvailable, got.Waiting)
	}
	if len(got.Places) != 1 || got.Places[0].State != "busy" || got.Places[0].Reason != "job" || got.Places[0].Job != nil {
		t.Errorf("box-1 with corrupt place.json = %+v", got.Places)
	}
}

// A state.json that decodes only in part, or holds null, counts as missing:
// nothing read from it may reach the output.
func TestStatusJSONIgnoresHalfDecodedState(t *testing.T) {
	cfg := initialSetup(t)
	cfg.Machines = []config.Machine{{Name: "far", Places: []config.Place{dockerPlace("far-1")}}}
	cfg.Defaults()
	for _, state := range []string{`{"unreachable": {"far": "2026-11-03T10:05:00Z"}, "waiting": 1}`, `null`} {
		mustWrite(t, filepath.Join(cfg.StateDir, "state.json"), []byte(state))
		got, raw := runStatusJSON(t, cfg)
		if got.StateAvailable || len(got.Places) != 1 || got.Places[0].State != "free" {
			t.Errorf("state.json %s:\n%s", state, raw)
		}
	}
}

// What a machine's check says is the text's alone: it may be an ssh error or
// name a path.
func TestStatusJSONLeavesOutWhatChecksSay(t *testing.T) {
	const said = "ssh: connect to host private-box.internal: /private/key"
	for _, tc := range []struct {
		name, state, reason, text string
		check                     agent.Check
	}{
		{"failed", "resting", "check failed", "check failed: " + said, agent.Check{Reason: said}},
		{"no pool", "resting", "check takes no pool", "check takes no pool: " + said, agent.Check{Pass: true, Pools: []string{}, Reason: said}},
		{"other pool", "resting", "check takes none of this place's pools", "check takes only /private/pool: " + said, agent.Check{Pass: true, Pools: []string{"/private/pool"}, Reason: said}},
		{"narrowed", "free", "check", "free, takes only ru-light (check: " + said + ")", agent.Check{Pass: true, Pools: []string{"ru-light", "/private/pool"}, Reason: said}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := initialSetup(t)
			cfg.Pools = []config.Pool{{Label: "ru-light"}, {Label: "ru-heavy"}}
			cfg.Machines = []config.Machine{{Name: "box", CheckMaxAgeSeconds: 300, Places: []config.Place{dockerPlace("box-1", "ru-light", "ru-heavy")}}}
			cfg.Defaults()
			tc.check.Recorded = true
			mustWriteJSON(t, filepath.Join(cfg.StateDir, "state.json"), map[string]any{
				"checks": map[string]coordinator.CheckReading{"box": {At: time.Now(), Check: tc.check}},
			})
			got, raw := runStatusJSON(t, cfg)
			if p := got.Places[0]; p.State != tc.state || p.Reason != tc.reason || strings.Contains(raw, "private") {
				t.Errorf("status --json:\n%s", raw)
			}
			var text bytes.Buffer
			if status(cfg, &text); !strings.Contains(text.String(), tc.text) {
				t.Errorf("text lacks %q:\n%s", tc.text, text.String())
			}
		})
	}
}

// Intent (issue #69): status --json reports machine check verdicts, active drains,
// and outage-read errors, and omits hold when holdWhileGitHubDown is false.
func TestStatusJSONHoldChecksAndDrains(t *testing.T) {
	cfg := initialSetup(t)
	cfg.HoldWhileGitHubDown = true
	cfg.Pools = []config.Pool{{Label: "ru-light"}, {Label: "ru-heavy"}}
	cfg.Machines = []config.Machine{
		{Name: "narrow", CheckMaxAgeSeconds: 300, Places: []config.Place{dockerPlace("narrow-1", "ru-light", "ru-heavy")}},
		{Name: "badcheck", CheckMaxAgeSeconds: 300, Places: []config.Place{dockerPlace("bad-1", "ru-light")}},
		{Name: "drainbox", Places: []config.Place{dockerPlace("drain-1", "ru-light")}},
	}
	cfg.Defaults()

	now := time.Now().UTC().Truncate(time.Second)
	mustWriteJSON(t, filepath.Join(cfg.StateDir, "state.json"), map[string]any{
		"checks": map[string]coordinator.CheckReading{
			"narrow":   {At: now, Check: agent.Check{Recorded: true, AgeSeconds: 10, Pass: true, Pools: []string{"ru-light"}, Reason: "on battery"}},
			"badcheck": {At: now, Check: agent.Check{Recorded: true, AgeSeconds: 10, Pass: false, Reason: "disk hot"}},
		},
		"outage": coordinator.OutageReading{At: now, Err: "status page 503"},
	})
	drainDir := filepath.Join(cfg.StateDir, "drains", "d1")
	mustLock(t, filepath.Join(drainDir, "live.lock"))
	mustWriteJSON(t, filepath.Join(drainDir, "request.json"), map[string]any{
		"id": "d1", "label": "upgrade", "places": []string{"drain-1"}, "jobs": []string{"release"},
		"repo": "octo-org/app", "minutes": 10, "queued": now,
	})
	mustWriteJSON(t, filepath.Join(drainDir, "state.json"), map[string]any{"phase": "draining", "detail": "waiting for drain-1"})

	got, _ := runStatusJSON(t, cfg)
	byID := placesByID(got.Places)
	if p := byID["narrow-1"]; p.State != "free" || len(p.AllowedPools) != 1 || p.AllowedPools[0] != "ru-light" || p.Reason != "check" {
		t.Errorf("narrow-1 = %+v", p)
	}
	if p := byID["bad-1"]; p.State != "resting" || p.Reason != "check failed" {
		t.Errorf("bad-1 = %+v", p)
	}
	if p := byID["drain-1"]; p.State != "drained" || p.DrainedFor != "upgrade" {
		t.Errorf("drain-1 = %+v", p)
	}
	if got.Hold == nil || got.Hold.Active || got.Hold.Error != "status page unread" {
		t.Errorf("hold = %+v", got.Hold)
	}
	if len(got.Drains) != 1 || got.Drains[0].Label != "upgrade" || got.Drains[0].Phase != "draining" || got.Drains[0].Repo != "octo-org/app" || got.Drains[0].Detail != "waiting for drain-1" {
		t.Errorf("drains = %+v", got.Drains)
	}

	if err := os.Remove(filepath.Join(drainDir, "state.json")); err != nil {
		t.Fatal(err)
	}
	cfg.HoldWhileGitHubDown = false
	if got, _ = runStatusJSON(t, cfg); got.Hold != nil {
		t.Errorf("expected nil hold when disabled, got %+v", got.Hold)
	}
	if len(got.Drains) != 1 || got.Drains[0].Phase != "waiting" {
		t.Errorf("drain the coordinator has not read = %+v", got.Drains)
	}
}

// Intent (issue #69): `status --json` must never leak SSH/agent error text,
// file paths, or addresses through `places[].reason` or `hold.error`, while
// text `runner-up status` keeps the full detailed wording unchanged.
func TestStatusJSONOmitsPathsAndSSHErrorsWhileTextKeepsThem(t *testing.T) {
	cfg := initialSetup(t)
	cfg.HoldWhileGitHubDown = true
	cfg.Machines = []config.Machine{
		{
			Name: "disklow", MinFreeDiskMB: 40960,
			Places: []config.Place{dockerPlace("disklow-1")},
		},
		{
			Name: "diskerr", MinFreeDiskMB: 40960,
			Places: []config.Place{dockerPlace("diskerr-1")},
		},
		{
			Name: "memerr", MinAvailableMemoryMB: 8192,
			Places: []config.Place{dockerPlace("memerr-1")},
		},
		{
			Name: "checkerr", CheckMaxAgeSeconds: 300,
			Places: []config.Place{dockerPlace("checkerr-1")},
		},
	}
	cfg.Defaults()

	now := time.Now().UTC().Truncate(time.Second)
	diskPath := filepath.Join(cfg.StateDir, "agent")
	sshDiskErr := "exit status 255 ssh: connect to host private-box.internal port 22: Connection refused (" + diskPath + ")"
	sshMemErr := "exit status 255 ssh: connect to host private-box.internal port 22: Permission denied (/home/ci/.ssh/id_ed25519)"
	sshCheckErr := "exit status 255 ssh: connect to host private-box.internal port 22: No route to host (/var/lib/runner-up/check)"
	outageErr := `Get "https://www.githubstatus.com/api/v2/components.json": proxyconnect tcp: dial tcp private-box.internal:3128: connection refused`

	mustWriteJSON(t, filepath.Join(cfg.StateDir, "state.json"), map[string]any{
		"disk": map[string]coordinator.DiskReading{
			"disklow": {At: now, Disk: agent.Disk{FreeMB: 122, Path: diskPath}},
			"diskerr": {At: now, Err: sshDiskErr},
		},
		"memory": map[string]coordinator.MemoryReading{
			"memerr": {At: now, Err: sshMemErr},
		},
		"checks": map[string]coordinator.CheckReading{
			"checkerr": {At: now, Err: sshCheckErr},
		},
		"outage": coordinator.OutageReading{At: now, Err: outageErr},
	})

	got, raw := runStatusJSON(t, cfg)
	for _, secret := range []string{
		cfg.StateDir, diskPath, "private-box.internal", "/home/ci/.ssh/id_ed25519",
		"/var/lib/runner-up/check", "exit status 255", "proxyconnect", "3128",
	} {
		if strings.Contains(raw, secret) {
			t.Errorf("status --json leaked %q:\n%s", secret, raw)
		}
	}

	byID := placesByID(got.Places)
	if p := byID["disklow-1"]; p.State != "busy" || p.Reason != "free disk 122 MB, under the floor 40960 MB" {
		t.Errorf("disklow-1 = %+v", p)
	}
	if p := byID["diskerr-1"]; p.State != "busy" || p.Reason != "free disk unread" {
		t.Errorf("diskerr-1 = %+v", p)
	}
	if p := byID["memerr-1"]; p.State != "busy" || p.Reason != "free memory unread" {
		t.Errorf("memerr-1 = %+v", p)
	}
	if p := byID["checkerr-1"]; p.State != "resting" || p.Reason != "check unread" {
		t.Errorf("checkerr-1 = %+v", p)
	}
	if got.Hold == nil || got.Hold.Active || got.Hold.Error != "status page unread" {
		t.Errorf("hold = %+v", got.Hold)
	}

	var textOut bytes.Buffer
	if code := status(cfg, &textOut); code != 0 {
		t.Fatalf("status exited %d", code)
	}
	text := textOut.String()
	for _, want := range []string{
		"free disk 122 MB at " + diskPath + ", under the floor 40960 MB",
		"free disk unread: " + sshDiskErr,
		"free memory unread: " + sshMemErr,
		"check unread: " + sshCheckErr,
		"hold: GitHub's status could not be read (" + outageErr + "); no start is held",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text status missing %q:\n%s", want, text)
		}
	}
}
