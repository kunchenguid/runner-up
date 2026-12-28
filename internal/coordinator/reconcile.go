package coordinator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/actions/scaleset"

	"github.com/kunchenguid/runner-up/internal/plan"
)

type runPage struct {
	status string
	number int
}

// A session can go quiet without ever reporting a job GitHub assigned to
// its set. Check one live repository set at a time, least recently checked
// first. An organization's counts cannot tell us which repository to read.
func (s *Service) reconcileLocked(ctx context.Context) {
	now, cfg := s.now(), s.Cfg
	if s.QueueReader == nil || now.Before(s.nextQueueRead) || s.startsHeldLocked(now) {
		return
	}
	var name setName
	var ls *liveSet
	for _, repo := range cfg.GitHub.Repos {
		for _, pool := range cfg.Pools {
			set := s.sets[setKey(repo, pool.Label)]
			if set == nil || !cfg.Serves(repo, pool.Label) || now.Sub(set.checked) < time.Minute {
				continue
			}
			if ls == nil || set.checked.Before(ls.checked) {
				name, ls = setName{repo, pool.Label}, set
			}
		}
	}
	if ls == nil {
		return
	}
	ls.checked = now
	// The counts don't name jobs. Let known work go first so it cannot
	// be mistaken for a missing assignment.
	for _, j := range s.waiting {
		if j.Target == name.target && j.Pool == name.pool && !j.TakenBack {
			return
		}
	}
	held := map[string]bool{}
	for k, a := range s.acquired {
		if a.Job.Target != name.target || a.Job.Pool != name.pool {
			continue
		}
		if run, ok := readPlaceRun(cfg, a.Place); !ok || !a.startedBy(a.Place, run) || !run.Started {
			return
		}
		held[k] = true
	}
	s.nextQueueRead = now.Add(10 * time.Second)
	messages, page := ls.messages, ls.nextRuns
	set, done := s.setLocked(name.target, name.pool)
	s.mu.Unlock()
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	stats, err := set.Statistics(read)
	var job plan.Job
	var asked, more bool
	// TotalAssignedJobs includes running jobs. A registered runner may
	// already be on its way to the waiting job.
	if err == nil && stats != nil {
		covered := max(stats.TotalRunningJobs, stats.TotalRegisteredRunners, stats.TotalBusyRunners+stats.TotalIdleRunners)
		if stats.TotalAssignedJobs > covered {
			asked = true
			job, more, err = s.QueueReader(read, name.target, name.pool, page, held)
		}
	}
	readErr := read.Err()
	cancel()
	done()
	s.mu.Lock()
	if asked {
		ls.nextRuns, ls.otherRuns = ls.otherRuns, page
	}
	if err != nil {
		if wait, ok := githubWait(err); ok {
			s.nextQueueRead = s.now().Add(wait)
			if asked {
				return // QueuedJob already logged the REST refusal.
			}
		}
		s.Log.Warn("could not check for a missing assignment", "repo", name.target, "pool", name.pool, "err", err)
		return
	}
	if !asked || readErr != nil || cfg != s.Cfg || ls != s.sets[setKey(name.target, name.pool)] || ls.messages != messages {
		return
	}
	ls.otherRuns.number = 1
	if more {
		ls.otherRuns.number = page.number + 1
	}
	if job.RunID == 0 {
		return
	}
	if old, ok := s.waiting[job.Key()]; ok {
		job = old // taken back: it keeps its place in line
	}
	// Let the planner account for drains and room reserved for other jobs.
	// Never save the candidate as waiting, even if no place fits.
	waiting := append(s.waitingLocked(), s.forPlanLocked(job))
	v := s.snapshotLocked()
	for _, a := range plan.Plan(waiting, v.views(), v.headroom(), s.Rules, s.now()) {
		if a.Job.Key() == job.Key() {
			s.Log.Info("found a queued job missing from the scale set messages", "repo", job.Repo, "pool", job.Pool, "run", job.RunID, "job", job.Name)
			s.assignLocked(ctx, v, a, true)
			return
		}
	}
}

// QueuedJob names a job still waiting for a runner of this repository's
// pool, passing over the held keys, and says whether to try the next page
// of this list. Only a scale set with unmet demand is asked about. The REST
// job id is not a runner request id and cannot be used to acquire an offer.
func (a *GithubAPI) QueuedJob(ctx context.Context, repo, pool string, page runPage, held map[string]bool) (plan.Job, bool, error) {
	const runsPerPage = 3
	if wait := a.runs.restRefused.Sub(a.now()); wait > 0 {
		return plan.Job{}, false, &scaleset.RateLimitError{RetryAfter: wait}
	}
	get := func(path string, out any) error {
		_, err := a.get(ctx, path, out)
		if wait, ok := githubWait(err); ok {
			a.refuseREST(err, wait)
		}
		return err
	}
	var runs struct {
		Runs []struct {
			ID         int64  `json:"id"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			Repository struct {
				Name string `json:"full_name"`
			} `json:"repository"`
		} `json:"workflow_runs"`
	}
	base := "/repos/" + repo + "/actions/runs"
	if err := get(fmt.Sprintf("%s?status=%s&per_page=%d&page=%d", base, page.status, runsPerPage, page.number), &runs); err != nil {
		return plan.Job{}, false, err
	}
	for _, run := range runs.Runs[:min(len(runs.Runs), runsPerPage)] {
		if run.ID <= 0 || !strings.EqualFold(run.Repository.Name, repo) || run.Conclusion != "" ||
			run.Status != "queued" && run.Status != "in_progress" {
			continue
		}
		var jobs struct {
			Jobs []struct {
				RunID      int64     `json:"run_id"`
				Name       string    `json:"name"`
				Status     string    `json:"status"`
				Conclusion string    `json:"conclusion"`
				Labels     []string  `json:"labels"`
				RunnerID   int64     `json:"runner_id"`
				RunnerName string    `json:"runner_name"`
				Created    time.Time `json:"created_at"`
			} `json:"jobs"`
		}
		if err := get(fmt.Sprintf("%s/%d/jobs?per_page=100", base, run.ID), &jobs); err != nil {
			return plan.Job{}, false, err
		}
		now := a.now()
		for _, j := range jobs.Jobs {
			if j.RunID != run.ID || j.Name == "" || j.Status != "queued" || j.Conclusion != "" || j.RunnerID != 0 || j.RunnerName != "" ||
				len(j.Labels) != 1 || !strings.EqualFold(j.Labels[0], pool) || j.Created.IsZero() || now.Sub(j.Created) < time.Minute {
				continue
			}
			job := plan.Job{Target: repo, Repo: repo, Pool: pool, Name: j.Name, RunID: run.ID, Assigned: true,
				QueueTime: j.Created, SeenAt: now, HeardAt: now}
			if !held[job.Key()] {
				return job, false, nil
			}
		}
	}
	return plan.Job{}, len(runs.Runs) >= runsPerPage, nil
}
