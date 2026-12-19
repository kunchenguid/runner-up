//go:build !windows

package coordinator

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Intent (issue #91; README, "Holding starts while GitHub is down"): with
// holdWhileGitHubDown on, while GitHub's status page reports a partial or
// major outage of Actions or Git Operations, no job is acquired and no runner
// registered; running jobs carry on; the hold ends when the page reads
// healthy, and the waiting jobs start. A status read that fails holds
// nothing, and is logged.

// githubStatus stands in for the status page: what each reading says, and how
// many readings were asked for.
type githubStatus struct {
	mu    sync.Mutex
	down  []string
	err   error
	reads int
}

func (g *githubStatus) set(down []string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down, g.err = down, err
}

func (g *githubStatus) read(context.Context) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reads++
	return g.down, g.err
}

func (g *githubStatus) times() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reads
}

func holdingHarness(t *testing.T, hold bool) (*harness, *githubStatus, *bytes.Buffer, fixture) {
	t.Helper()
	f := loadFixture(t, "waiting-jobs.json")
	cfg := oneBox(t.TempDir())
	cfg.HoldWhileGitHubDown = hold
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	var buf bytes.Buffer
	h.svc.Log = slog.New(slog.NewTextHandler(&buf, nil))
	g := &githubStatus{}
	h.svc.StatusReader = g.read
	h.now = f.Now
	return h, g, &buf, f
}

// later places again once a minute has passed.
func (h *harness) minuteLater() {
	h.now = h.now.Add(outageReadEvery)
	h.svc.Place(context.Background())
}

func TestOutageHoldsEveryStartUntilGitHubReadsHealthy(t *testing.T) {
	h, g, buf, f := holdingHarness(t, true)
	g.set([]string{"Actions partial_outage"}, nil)

	h.feed(f)
	h.minuteLater()
	h.minuteLater()
	h.want(map[string]string{})
	if n, r := h.acquiredJobs(), h.registrations(); n != 0 || r != 0 {
		t.Fatalf("acquired %d jobs and registered %d runners during an outage, want none", n, r)
	}
	if !h.svc.Outage.Down || !h.svc.Outage.Since.Equal(f.Now) {
		t.Fatalf("the hold reads %+v, want down since the first reading at %s", h.svc.Outage, f.Now)
	}
	if n := strings.Count(buf.String(), "GitHub reports an outage"); n != 1 {
		t.Fatalf("logged the start of the hold %d times, want once:\n%s", n, buf.String())
	}

	g.set(nil, nil)
	h.minuteLater()
	h.want(map[string]string{"box-1": verify, "box-2": pr184, "box-large": publish})
	if !strings.Contains(buf.String(), "the hold for GitHub's outage ends") || h.svc.Outage.Down {
		t.Fatalf("the end of the hold was not logged or still held:\n%s", buf.String())
	}
}

func TestOutageLeavesRunningJobsAndBorrowsAlone(t *testing.T) {
	h, g, _, f := holdingHarness(t, true)
	h.feed(f)
	h.want(map[string]string{"box-1": verify, "box-2": pr184, "box-large": publish})

	g.set([]string{"Git Operations major_outage"}, nil)
	h.minuteLater()
	h.want(map[string]string{"box-1": verify, "box-2": pr184, "box-large": publish})
	if len(h.launcher.stopped) != 0 {
		t.Fatalf("an outage stopped runners %v, want running jobs to carry on", h.launcher.stopped)
	}
}

func TestOutageIsReadOnceAMinute(t *testing.T) {
	h, g, _, f := holdingHarness(t, true)
	h.feed(f)
	for range 5 {
		h.now = h.now.Add(10 * time.Second)
		h.svc.Place(context.Background())
	}
	if n := g.times(); n != 1 {
		t.Fatalf("read GitHub's status %d times in 50 seconds, want once", n)
	}
	h.minuteLater()
	if n := g.times(); n != 2 {
		t.Fatalf("read GitHub's status %d times after a minute, want twice", n)
	}
}

func TestUnreadableStatusHoldsNothingAndIsLoggedOnce(t *testing.T) {
	h, g, buf, f := holdingHarness(t, true)
	g.set(nil, errors.New("GitHub's status page answered 503 Service Unavailable"))
	h.feed(f)
	h.minuteLater()
	h.want(map[string]string{"box-1": verify, "box-2": pr184, "box-large": publish})
	if n := strings.Count(buf.String(), "could not read GitHub's status"); n != 1 {
		t.Fatalf("logged the failed reading %d times, want once:\n%s", n, buf.String())
	}

	// A hold that is on ends when the next reading fails: a failed read holds
	// nothing.
	g.set([]string{"Actions major_outage"}, nil)
	h.minuteLater()
	if !h.svc.Outage.Down {
		t.Fatal("the outage was not read")
	}
	g.set(nil, errors.New("timeout"))
	h.minuteLater()
	if h.svc.Outage.Down || h.svc.Outage.Err != "timeout" {
		t.Fatalf("the hold reads %+v after a failed reading, want none", h.svc.Outage)
	}
}

func TestOutageHoldIsOffUnlessTheSetupAsks(t *testing.T) {
	h, g, _, f := holdingHarness(t, false)
	g.set([]string{"Actions major_outage"}, nil)
	h.feed(f)
	h.want(map[string]string{"box-1": verify, "box-2": pr184, "box-large": publish})
	if n := g.times(); n != 0 {
		t.Fatalf("read GitHub's status %d times with the hold off, want never", n)
	}
}

func TestTurningTheHoldOffEndsIt(t *testing.T) {
	h, g, _, f := holdingHarness(t, true)
	g.set([]string{"Actions major_outage"}, nil)
	h.feed(f)
	h.want(map[string]string{})

	off := *h.cfg
	off.HoldWhileGitHubDown = false
	if _, err := h.svc.Reload(&off, h.svc.Rules); err != nil {
		t.Fatal(err)
	}
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": verify, "box-2": pr184, "box-large": publish})
}

// Intent (as above): the status page's components.json is read as GitHub
// serves it. The fixtures are its answer trimmed to the components that
// matter, with the status of one or two components changed.
func TestStatusPageOutagesAreReadFromComponents(t *testing.T) {
	for _, c := range []struct {
		file string
		want []string
	}{
		{"operational.json", nil},
		{"actions-partial-outage.json", []string{"Actions partial_outage"}},
		{"git-major-outage.json", []string{"Git Operations major_outage"}},
		{"actions-degraded.json", nil},
	} {
		b, err := os.ReadFile(filepath.Join("testdata", "githubstatus", c.file))
		if err != nil {
			t.Fatal(err)
		}
		got, err := outagesIn(b)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s reads %v (err %v), want %v", c.file, got, err, c.want)
		}
	}
	for name, b := range map[string]string{"no-components.json": "", "not JSON": "<html>", "empty": "{}"} {
		if b == "" {
			raw, err := os.ReadFile(filepath.Join("testdata", "githubstatus", name))
			if err != nil {
				t.Fatal(err)
			}
			b = string(raw)
		}
		if got, err := outagesIn([]byte(b)); err == nil {
			t.Errorf("%s reads %v, want an error: it says nothing of an outage", name, got)
		}
	}
}

func TestStatusIsReadFromTheURLWithNoSignIn(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("testdata", "githubstatus", "actions-partial-outage.json"))
	if err != nil {
		t.Fatal(err)
	}
	var seen http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		if r.URL.Path == "/down" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write(body)
	}))
	defer srv.Close()

	got, err := ReadGitHubStatus(srv.Client(), srv.URL+"/api/v2/components.json")(context.Background())
	if err != nil || !slices.Equal(got, []string{"Actions partial_outage"}) {
		t.Fatalf("read %v (err %v), want Actions partial_outage", got, err)
	}
	if seen.Get("Authorization") != "" {
		t.Fatalf("the status read signed in: %v", seen)
	}
	if _, err := ReadGitHubStatus(srv.Client(), srv.URL+"/down")(context.Background()); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("a 503 answer reads as %v, want an error naming it", err)
	}
}
