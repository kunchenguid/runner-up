//go:build !windows

package coordinator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// A session can be quiet for the whole time a job waits (#84). Even without
// a message, a repository job GitHub assigned to the set gets one runner.
// The assignment itself reaching us later must not start another.
func TestMissingAssignment(t *testing.T) {
	m := loadFixture(t, "assigned-started.json").Messages[1]
	h, set, _ := lostAssignment(t)
	h.svc.Place(context.Background())
	h.want(nil) // allow the message a minute to arrive
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(nil) // this pass checks runs in progress
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
	h.handle(m.Repo, m.Label, &m.Message)
	for _, a := range h.svc.acquired {
		if want := m.Message.JobAssignedMessages[0].JobWorkflowRef; a.Job.Workflow != want {
			t.Fatalf("workflow %q after the assignment arrived, want %q", a.Job.Workflow, want)
		}
	}
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
	if len(set.acquired) != 0 || set.nextID != 1 {
		t.Fatalf("acquired %v, started %d runners for one assigned job", set.acquired, set.nextID)
	}
}

// Two jobs in the same run can share a display name. The second still
// needs its offer acquired while the first runner is starting.
func TestOfferAlongsideMissingAssignment(t *testing.T) {
	h, set, _ := lostAssignment(t)
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
	m := loadFixture(t, "assigned-started.json").Messages[1]
	offer := m.Message.JobAssignedMessages[0].JobMessageBase
	offer.RunnerRequestID, offer.JobID = 23, "second-job"
	h.handle(m.Repo, m.Label, &scaleset.RunnerScaleSetMessage{JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: offer}}})
	if len(set.acquired) != 1 || set.acquired[0] != offer.RunnerRequestID {
		t.Fatalf("acquired %v, want just request %d", set.acquired, offer.RunnerRequestID)
	}
	h.want(map[string]string{"box-1": proofJob, "box-2": proofJob})
}

type quietSet struct {
	*fakeSet
	stats  scaleset.RunnerScaleSetStatistic
	err    error
	during func()
	reads  int
}

func (s *quietSet) Statistics(context.Context) (*scaleset.RunnerScaleSetStatistic, error) {
	s.reads++
	if s.during != nil {
		s.during()
	}
	return &s.stats, s.err
}

type queuedRun struct {
	otherRuns           bool
	api                 *GithubAPI
	log                 strings.Builder
	t                   *testing.T
	repo                string
	id                  int64
	name                string
	more                []string // jobs listed after it
	at                  time.Time
	status, job, label  string
	runner, code, reads int
}

// The REST job and the scale set's counts for the recorded assignment,
// with the assignment message itself left out.
func lostAssignment(t *testing.T) (*harness, *quietSet, *queuedRun) {
	m := loadFixture(t, "assigned-started.json").Messages[1]
	job := m.Message.JobAssignedMessages[0]
	cfg := proofBox(t.TempDir(), "box-1", "box-2")
	cfg.GitHub.Repos = []string{m.Repo}
	h := newHarness(t, cfg, newFakeLauncher(), map[string]*fakeSet{})
	h.now = m.At
	set := &quietSet{fakeSet: h.sets[setKey(m.Repo, m.Label)], stats: *m.Message.Statistics}
	h.svc.AddSet(m.Repo, m.Label, set)
	q := &queuedRun{t: t, repo: m.Repo, id: job.WorkflowRunID, name: job.JobDisplayName, at: m.At,
		status: "queued", job: "queued", label: m.Label, code: 200}
	api := NewGitHubAPI(func(context.Context) (string, error) { return "local-only", nil })
	api.client.Transport, api.now = q, h.svc.now
	api.log = slog.New(slog.NewTextHandler(&q.log, nil))
	h.svc.Log = api.log
	h.svc.QueueReader, q.api = api.QueuedJob, api
	return h, set, q
}

func (q *queuedRun) RoundTrip(r *http.Request) (*http.Response, error) {
	q.reads++
	h := http.Header{}
	var body string
	switch {
	case q.code != 200:
		h.Set("Retry-After", "300")
	case r.URL.Path == "/repos/octo-org/app/actions/runs":
		status, page := r.URL.Query().Get("status"), r.URL.Query().Get("page")
		switch {
		case q.otherRuns && status == "queued" && page == "1":
			body = `{"workflow_runs":[{"id":1,"status":"completed"},{"id":2,"status":"completed"},{"id":3,"status":"completed"}]}`
		case status == "in_progress" && page != "1":
			q.t.Errorf("unexpected page %s for runs in progress", page)
		case status == q.status || q.status == "completed":
			body = fmt.Sprintf(`{"workflow_runs":[{"id":%d,"status":%q,"repository":{"full_name":%q}}]}`, q.id, q.status, q.repo)
		default:
			body = `{"workflow_runs":[]}`
		}
	case r.URL.Path == fmt.Sprintf("/repos/octo-org/app/actions/runs/%d/jobs", q.id):
		var jobs []string
		for _, name := range append([]string{q.name}, q.more...) {
			jobs = append(jobs, fmt.Sprintf(`{"id":123,"run_id":%d,"name":%q,"labels":[%q],"status":%q,"runner_id":%d,"created_at":%q}`,
				q.id, name, q.label, q.job, q.runner, q.at.Format(time.RFC3339Nano)))
		}
		body = `{"jobs":[` + strings.Join(jobs, ",") + `]}`
	default:
		q.t.Errorf("unexpected read %s", r.URL)
	}
	return &http.Response{StatusCode: q.code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// GitHub can spell the repository and label differently from the setup.
func TestMissingAssignmentIgnoresCase(t *testing.T) {
	h, _, q := lostAssignment(t)
	q.repo, q.label = "Octo-Org/App", "RU-Proof"
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
}

// A label alone is never a reason to start a runner. Both the live set
// and the repository must still say there is work for it.
func TestMissingAssignmentNeedsBothAnswers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*quietSet, *queuedRun)
	}{
		{"only offered", func(s *quietSet, q *queuedRun) { s.stats = scaleset.RunnerScaleSetStatistic{TotalAvailableJobs: 1} }},
		{"taken", func(s *quietSet, q *queuedRun) { s.stats.TotalRunningJobs = 1 }},
		{"runner registered", func(s *quietSet, q *queuedRun) { s.stats.TotalRegisteredRunners = 1 }},
		{"runner named", func(s *quietSet, q *queuedRun) { q.runner = 22 }},
		{"run closed", func(s *quietSet, q *queuedRun) { q.status = "completed" }},
		{"job cancelled", func(s *quietSet, q *queuedRun) { q.job = "completed" }},
		{"other repository", func(s *quietSet, q *queuedRun) { q.repo = "octo-user/tool" }},
		{"other pool", func(s *quietSet, q *queuedRun) { q.label = "ru-large" }},
		{"set unavailable", func(s *quietSet, q *queuedRun) { s.err = context.DeadlineExceeded }},
		{"runs unavailable", func(s *quietSet, q *queuedRun) { q.code = 503 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, set, q := lostAssignment(t)
			tc.change(set, q)
			h.now = h.now.Add(2 * time.Minute)
			h.svc.Place(context.Background())
			h.want(nil)
			if set.reads != 1 || len(h.svc.waiting)+len(h.svc.acquired) != 0 {
				t.Fatalf("set reads %d, waiting %v, acquired %v", set.reads, h.svc.waiting, h.svc.acquired)
			}
		})
	}
}

// The pass lets go of the lock to read. A cancellation that arrives
// meanwhile wins even if both reads still report the job.
func TestCancellationDuringMissingAssignmentRead(t *testing.T) {
	h, set, q := lostAssignment(t)
	m := loadFixture(t, "assigned-started.json").Messages[1]
	set.during = func() {
		h.svc.Handle(m.Repo, m.Label, &scaleset.RunnerScaleSetMessage{JobCompletedMessages: []*scaleset.JobCompleted{{
			JobMessageBase: m.Message.JobAssignedMessages[0].JobMessageBase, Result: "canceled",
		}}})
	}
	h.now = h.now.Add(time.Minute)
	within(t, 5*time.Second, "placement", func() { h.svc.Place(context.Background()) })
	if set.reads != 1 || q.reads != 2 {
		t.Fatalf("set reads %d, REST reads %d, want one set, one run list and one job list", set.reads, q.reads)
	}
	h.want(nil)
}

// A refusal delays further checks until GitHub's Retry-After. A start
// hold also keeps the coordinator from checking for missing work.
func TestMissingAssignmentWaitsOutRefusals(t *testing.T) {
	h, set, q := lostAssignment(t)
	h.now = h.now.Add(time.Minute)
	h.svc.startsRefused = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	if set.reads != 0 {
		t.Fatal("asked while starts were held")
	}
	h.now = h.svc.startsRefused
	q.code = 429
	h.svc.Place(context.Background())
	q.code, q.status = 200, "in_progress"
	h.now = h.now.Add(5*time.Minute - time.Second)
	h.svc.Place(context.Background())
	h.want(nil)
	if q.reads != 1 {
		t.Fatalf("made %d reads before retry, want one", q.reads)
	}
	if strings.Count(q.log.String(), "level=WARN") != 1 || !strings.Contains(q.log.String(), "GitHub refuses run reads for its rate limit") {
		t.Fatalf("want one REST refusal warning, got %q", q.log.String())
	}
	h.now = h.now.Add(time.Second)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
}

// A runner can go away without taking its job. Never retry the recovered
// start from an old reading if GitHub has since closed the run.
func TestMissingAssignmentIsCheckedAgainAfterRunnerLoss(t *testing.T) {
	h, set, q := lostAssignment(t)
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
	h.launcher.giveUp(t, "box-1")
	q.status = "completed"
	h.now = h.now.Add(time.Minute)
	h.svc.Tidy(context.Background())
	h.svc.Place(context.Background())
	h.want(nil)
	if log := q.log.String(); strings.Contains(log, "waits again") || !strings.Contains(log, "will check GitHub again for the job") {
		t.Errorf("the log says a job no longer held waits: %s", log)
	}
	if set.reads != 2 {
		t.Fatalf("asked about the set %d times, want again after the runner was lost", set.reads)
	}
}

// Once a sibling starts, the run is in progress. A full page of queued
// runs must not make the next check skip the first page of that list.
func TestMissingAssignmentInRunInProgress(t *testing.T) {
	h, set, q := lostAssignment(t)
	q.status, q.otherRuns = "in_progress", true
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(nil)
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
	if set.reads != 2 || q.reads != 3 {
		t.Fatalf("set reads %d, REST reads %d, want two sets of counts, two run lists and one job list", set.reads, q.reads)
	}
}

// Several other runs ahead of the missing job must not hide it forever.
// Even if a message wakes every pass, only one page a minute is checked.
func TestMissingAssignmentOnALaterPage(t *testing.T) {
	h, set, q := lostAssignment(t)
	q.otherRuns = true
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.now = h.now.Add(time.Minute - time.Second)
	h.svc.Place(context.Background())
	h.want(nil)
	if set.reads != 1 || q.reads != 1 {
		t.Fatalf("asked %d times about the set, %d about its runs", set.reads, q.reads)
	}
	h.now = h.now.Add(time.Second)
	h.svc.Place(context.Background())
	h.want(nil)
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
}

// With no free place, an old reading must not turn into a waiting job
// that a later pass starts without asking GitHub.
func TestMissingAssignmentWithNoPlace(t *testing.T) {
	h, _, q := lostAssignment(t)
	one := occupy(t, h.cfg, "box-1")
	occupy(t, h.cfg, "box-2")
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	if q.reads != 2 || len(h.svc.waiting) != 0 {
		t.Fatalf("reads %d, waiting %v; want both reads and no saved job", q.reads, h.svc.waiting)
	}
	one.Close()
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-2": suite})
}

// Another reader's rate refusal answers nothing about this list, so the
// check carries on from the page it had reached.
func TestMissingAssignmentKeepsItsPageWhileRefused(t *testing.T) {
	h, _, q := lostAssignment(t)
	q.otherRuns = true
	for range 2 {
		h.now = h.now.Add(time.Minute)
		h.svc.Place(context.Background())
	}
	h.now = h.now.Add(time.Minute)
	q.api.runs.restRefused = h.now.Add(5 * time.Minute)
	h.svc.Place(context.Background())
	h.want(nil)
	h.now = q.api.runs.restRefused
	h.svc.Place(context.Background())
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
}

// GitHub can take a waiting job's assignment back and assign it again in a
// message that never arrives. The job must not wait for that message.
func TestReassignmentLostAfterTakeBack(t *testing.T) {
	m := loadFixture(t, "assigned-started.json").Messages[1]
	h, set, _ := lostAssignment(t)
	one := occupy(t, h.cfg, "box-1")
	occupy(t, h.cfg, "box-2")
	h.handle(m.Repo, m.Label, &m.Message)
	h.handle(m.Repo, m.Label, &scaleset.RunnerScaleSetMessage{JobCompletedMessages: []*scaleset.JobCompleted{{
		JobMessageBase: m.Message.JobAssignedMessages[0].JobMessageBase, Result: "canceled",
	}}})
	if len(h.svc.waiting) != 1 {
		t.Fatalf("waiting %v, want the job taken back", h.svc.waiting)
	}
	one.Close()
	for range 2 {
		h.now = h.now.Add(time.Minute)
		h.svc.Place(context.Background())
	}
	h.want(map[string]string{"box-1": proofJob, "box-2": suite})
	if len(h.svc.waiting) != 0 || len(h.svc.acquired) != 1 || set.nextID != 1 {
		t.Fatalf("waiting %v, acquired %v, started %d runners for one job", h.svc.waiting, h.svc.acquired, set.nextID)
	}
}

// The message that a runner took its job can be lost too. Its place says
// the job started, so another missing job need not wait for that message,
// and the first job gets no second runner.
func TestMissingAssignmentAfterLostStart(t *testing.T) {
	for _, tc := range []struct {
		name, job string
		more      []string
		want      map[string]string
	}{
		{"another job", "windows", nil, map[string]string{"box-1": proofJob, "box-2": "octo-org/app windows"}},
		{"the same job", "linux", nil, map[string]string{"box-1": proofJob}},
		{"another job behind it", "linux", []string{"windows"}, map[string]string{"box-1": proofJob, "box-2": "octo-org/app windows"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, set, q := lostAssignment(t)
			h.now = h.now.Add(time.Minute)
			h.svc.Place(context.Background())
			h.want(map[string]string{"box-1": proofJob})
			markStarted(t, h.cfg, "box-1")
			set.stats = scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2, TotalRunningJobs: 1, TotalRegisteredRunners: 1, TotalBusyRunners: 1}
			q.name, q.more = tc.job, tc.more
			for range 2 {
				h.now = h.now.Add(time.Minute)
				h.svc.Place(context.Background())
			}
			h.want(tc.want)
			if set.reads != 3 || set.nextID != len(tc.want) {
				t.Fatalf("set reads %d, started %d runners, want 3 and %d", set.reads, set.nextID, len(tc.want))
			}
		})
	}
}

// The runner whose start message was lost can also have ended. Its job
// must not hold up the next missing one until the start timeout.
func TestMissingAssignmentAfterLostStartAndEnd(t *testing.T) {
	h, set, q := lostAssignment(t)
	h.now = h.now.Add(time.Minute)
	h.svc.Place(context.Background())
	h.want(map[string]string{"box-1": proofJob})
	h.launcher.finish(t, "box-1")
	q.name = "windows"
	for range 2 {
		h.now = h.now.Add(time.Minute)
		h.svc.Tidy(context.Background())
		h.svc.Place(context.Background())
	}
	h.want(map[string]string{"box-1": "octo-org/app windows"})
	if set.nextID != 2 {
		t.Fatalf("started %d runners for two jobs", set.nextID)
	}
}

// A job GitHub took back keeps its place in line until it is assigned
// again, even if a runner was started for it meanwhile and never took it.
func TestTakenBackJobKeepsItsPlaceInLineAfterRecovery(t *testing.T) {
	m := loadFixture(t, "assigned-started.json").Messages[1]
	assigned := m.Message.JobAssignedMessages[0].JobMessageBase
	for _, tc := range []struct {
		name   string
		refuse error
		after  func(*harness)
		log    string
	}{
		{"start refused", rateLimited(5 * time.Minute), nil, "will check GitHub again for the job once it takes starts again"},
		{"start failed", errors.New("no such host"), nil, "could not start a runner"},
		{"runner ended", nil, func(h *harness) {
			h.launcher.giveUp(t, "box-1")
			h.svc.Tidy(context.Background())
		}, "the job waits again"},
		{"runner took another job", nil, func(h *harness) {
			run, _ := readPlaceRun(h.cfg, "box-1")
			other := assigned
			other.JobDisplayName, other.JobID = "windows", "other-job"
			h.handle(m.Repo, m.Label, &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{
				RunnerName: run.RunnerName, JobMessageBase: other}}})
		}, "its own job waits again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, set, q := lostAssignment(t)
			one := occupy(t, h.cfg, "box-1")
			occupy(t, h.cfg, "box-2")
			h.handle(m.Repo, m.Label, &m.Message)
			h.handle(m.Repo, m.Label, &scaleset.RunnerScaleSetMessage{JobCompletedMessages: []*scaleset.JobCompleted{{
				JobMessageBase: assigned, Result: "canceled"}}})
			one.Close()
			q.status, q.at = "in_progress", m.At.Add(-time.Hour)
			set.refuse = func() error { return tc.refuse }
			for i := 0; i < 2 && !strings.Contains(q.log.String(), "found a queued job"); i++ {
				h.now = h.now.Add(time.Minute)
				h.svc.Place(context.Background())
			}
			if tc.after != nil {
				h.want(map[string]string{"box-1": proofJob, "box-2": suite})
				tc.after(h)
			}
			if !strings.Contains(q.log.String(), tc.log) {
				t.Errorf("want %q in the log: %s", tc.log, q.log.String())
			}
			if len(h.svc.waiting) != 1 || len(h.svc.acquired) != 0 {
				t.Fatalf("waiting %v, acquired %v, want the job waiting", h.svc.waiting, h.svc.acquired)
			}
			for _, j := range h.svc.waiting {
				if !j.TakenBack {
					t.Error("the job reads as assigned before GitHub assigned it again")
				}
			}
			h.now = h.now.Add(time.Second)
			h.svc.Handle(m.Repo, m.Label, &m.Message)
			for _, j := range h.svc.waiting {
				if j.TakenBack || !j.QueueTime.Equal(m.At) || !j.SeenAt.Equal(m.At) {
					t.Errorf("assigned again as %+v, want it in line from %s", j, m.At)
				}
			}
		})
	}
}
