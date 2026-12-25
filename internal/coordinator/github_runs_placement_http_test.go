//go:build !windows

package coordinator

import (
	"context"
	"testing"
	"time"
)

// Through the service's real placement pass and HTTP reader, a reusable
// verify job belongs to its release run and takes the only free place ahead
// of older jobs. Synthetic scale-set messages and a fake runner launcher
// isolate this from actual runner creation; GitHub is a localhost emulator.
func TestRunHTTPPlacementUsesTopLevelWorkflow(t *testing.T) {
	var gh *runHTTPServer
	got := takeOrder(t, onePlace(t.TempDir(), "workflow:release", "shortest"), func(h *harness) {
		api, g := newRunHTTP(t, func() time.Time { return h.now })
		gh = g
		g.change(func() {
			g.rest = httpRunLimit(loadFixture(t, "waiting-jobs.json").Now.Add(25 * time.Minute))
			g.noChecks = true
			g.paths = map[int64]string{
				39361345555: ".github/workflows/release.yml",
				39372831799: ".github/workflows/journeys.yml",
				39381269010: ".github/workflows/journeys.yml",
				39370000001: ".github/workflows/suite.yml",
				39370000002: ".github/workflows/release.yml",
			}
		})
		h.svc.WorkflowReader = api.RunWorkflow
	})
	if len(got) == 0 || got[0] != oVerify {
		t.Fatalf("placement order %v, want %s first", got, oVerify)
	}
	gh.mu.Lock()
	rest, graph := gh.restN, gh.graphN
	gh.mu.Unlock()
	if rest != 1 || graph == 0 {
		t.Fatalf("REST=%d GraphQL=%d; want one refused REST and GraphQL reads", rest, graph)
	}
	t.Logf("placed order=%v; REST=%d GraphQL=%d; workflow-only fallback worked with check suites denied", got, rest, graph)
}

// A quiet waiting job of a completed run disappears from persisted service
// state; queued/in-progress or unread status stays. This exercises Place,
// NewService reload, and real HTTP, without launching any actual runners.
func TestRunHTTPPlacementDropsOnlyConfirmedClosedRuns(t *testing.T) {
	for _, tc := range []struct {
		status  string
		denied  bool
		waiting int
	}{
		{"completed", false, 0},
		{"queued", false, 1},
		{"in_progress", false, 1},
		{"completed", true, 1},
	} {
		name := tc.status
		if tc.denied {
			name += "-checks-denied"
		}
		t.Run(name, func(t *testing.T) {
			h, last, _ := quietJob(t, 5, &runAnswers{})
			h.now = last.Add(quietAssigned)
			api, gh := newRunHTTP(t, func() time.Time { return h.now })
			gh.change(func() {
				gh.rest = httpRunLimit(h.now.Add(25 * time.Minute))
				gh.statuses[proofRun] = tc.status
				gh.noChecks = tc.denied
			})
			h.svc.RunReader = api.RunClosed
			h.svc.Place(context.Background())
			if len(h.svc.waiting) != tc.waiting {
				t.Fatalf("waiting=%d, want %d", len(h.svc.waiting), tc.waiting)
			}
			restarted, err := NewService(h.cfg, h.svc.Log, h.launcher)
			if err != nil {
				t.Fatal(err)
			}
			if len(restarted.waiting) != tc.waiting {
				t.Fatalf("persisted waiting=%d, want %d", len(restarted.waiting), tc.waiting)
			}
			gh.counts(t, 1, 1)
			t.Logf("status=%s denied=%v waiting after placement=%d and after reload=%d", tc.status, tc.denied, len(h.svc.waiting), len(restarted.waiting))
		})
	}
}
