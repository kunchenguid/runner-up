//go:build !windows

package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Intent (README, "When GitHub refuses a run read", and the fixed bug: GitHub
// refused 973 run reads in two days once their hourly allowance was used up,
// so waiting jobs were ordered without their run's workflow and jobs of
// cancelled runs kept waiting): while GitHub refuses REST run reads for its
// rate limit, the coordinator reads the same facts through GraphQL, and sends
// neither kind of read again before the time GitHub named for it.

// How githubRuns answers one kind of read.
type answerKind int

const (
	answers       answerKind = iota
	allowanceUsed            // refused until the reset time
	tooFast                  // refused, naming no time, only in the message
	retryAfter               // refused, naming how long to wait
	notPermitted             // refused for a missing permission
)

// githubRuns stands in for GitHub's two ways of reading a workflow run, with
// the headers and bodies GitHub documents for its refusals and the fields it
// answered for real runs on 2026-12-25.
type githubRuns struct {
	t             *testing.T
	now           func() time.Time
	rest, graph   answerKind
	reset         time.Time
	wait          time.Duration // Retry-After
	path          map[int64]string
	status        map[int64]string // as REST spells it
	noChecks      bool             // the sign-in may not read check suites
	fileRepo      string           // another repository the workflow file is in
	restN, graphN int
}

func (g *githubRuns) api() *GithubAPI {
	api := NewGitHubAPI(func(context.Context) (string, error) { return "local-only", nil })
	api.client.Transport, api.now = g, g.now
	return api
}

func (g *githubRuns) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") != "Bearer local-only" {
		g.t.Errorf("%s %s sent without the sign-in's token", r.Method, r.URL.Path)
	}
	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "2422")
	h.Set("X-RateLimit-Reset", strconv.FormatInt(g.reset.Unix(), 10))
	answer := func(status int, body any) (*http.Response, error) {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	}
	if r.URL.Path == "/graphql" {
		g.graphN++
		refuse := func(kind, message string) (*http.Response, error) {
			return answer(200, map[string]any{"errors": []any{map[string]any{"type": kind, "message": message}}})
		}
		switch g.graph {
		case allowanceUsed:
			h.Set("X-RateLimit-Remaining", "0")
			return refuse("RATE_LIMITED", "API rate limit exceeded for user ID 1000001.")
		case tooFast:
			return answer(403, map[string]any{"message": "You have exceeded a secondary rate limit. Please wait a few minutes before you try again."})
		case retryAfter:
			h.Set("Retry-After", strconv.Itoa(int(g.wait/time.Second)))
			return answer(403, map[string]any{"message": "You have exceeded a secondary rate limit."})
		case notPermitted:
			return refuse("FORBIDDEN", "Resource not accessible by integration")
		}
		var asked struct {
			Query     string
			Variables struct{ URL string }
		}
		if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
			return nil, err
		}
		page := strings.TrimPrefix(asked.Variables.URL, "https://github.com")
		repo, run, _ := strings.Cut(strings.TrimPrefix(page, "/"), "/actions/runs/")
		id, _ := strconv.ParseInt(run, 10, 64)
		if g.path[id] == "" {
			return answer(200, map[string]any{"data": map[string]any{"resource": nil}})
		}
		fileRepo := repo
		if g.fileRepo != "" {
			fileRepo = g.fileRepo
		}
		found := map[string]any{"resourcePath": page}
		if strings.Contains(asked.Query, "file {") {
			found["file"] = map[string]string{"path": g.path[id], "repositoryName": fileRepo}
		}
		if strings.Contains(asked.Query, "checkSuite {") {
			// GitHub's schema declares WorkflowRun.checkSuite CheckSuite!, so
			// one the sign-in may not read makes the whole resource null.
			if g.noChecks {
				return answer(200, map[string]any{"data": map[string]any{"resource": nil},
					"errors": []any{map[string]any{"type": "FORBIDDEN", "message": "Resource not accessible by integration"}}})
			}
			found["checkSuite"] = map[string]string{"status": strings.ToUpper(g.status[id])}
		}
		return answer(200, map[string]any{"data": map[string]any{"resource": found}})
	}
	g.restN++
	switch g.rest {
	case allowanceUsed:
		h.Set("X-RateLimit-Remaining", "0")
		return answer(403, map[string]any{"message": "API rate limit exceeded for user ID 1000001."})
	case tooFast:
		return answer(403, map[string]any{"message": "You have exceeded a secondary rate limit. Please wait a few minutes before you try again."})
	case retryAfter:
		h.Set("Retry-After", strconv.Itoa(int(g.wait/time.Second)))
		return answer(429, map[string]any{"message": "Too many requests"})
	case notPermitted:
		h.Set("X-Accepted-GitHub-Permissions", "actions=read")
		return answer(403, map[string]any{"message": "Resource not accessible by integration"})
	}
	repo, run, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/repos/"), "/actions/runs/")
	id, _ := strconv.ParseInt(run, 10, 64)
	if g.path[id] == "" {
		return answer(404, map[string]any{"message": "Not Found"})
	}
	return answer(200, map[string]any{"id": id, "path": g.path[id], "status": g.status[id],
		"repository": map[string]string{"full_name": repo}})
}

// The recorded waiting jobs, with REST run reads refused for the whole test:
// verify belongs to a release run, which only the run's workflow tells, and
// the place takes it with the release jobs, before older jobs.
func TestJobsAreOrderedByWorkflowWhileGitHubRefusesRunReads(t *testing.T) {
	var gh *githubRuns
	got := takeOrder(t, onePlace(t.TempDir(), "workflow:release", "shortest"), func(h *harness) {
		now := func() time.Time { return h.now }
		gh = &githubRuns{t: t, now: now, rest: allowanceUsed, reset: loadFixture(t, "waiting-jobs.json").Now.Add(25 * time.Minute),
			path: map[int64]string{39361345555: ".github/workflows/release.yml", 39372831799: ".github/workflows/journeys.yml",
				39381269010: ".github/workflows/journeys.yml", 39370000001: ".github/workflows/suite.yml",
				39370000002: ".github/workflows/release.yml"}}
		h.svc.WorkflowReader = gh.api().RunWorkflow
	})
	if len(got) == 0 || got[0] != oVerify {
		t.Errorf("the place took %q, want %s first", got, oVerify)
	}
	if gh.restN != 1 {
		t.Errorf("%d REST run reads sent, want the one GitHub refused", gh.restN)
	}
}

// A cancelled run's quiet job is forgotten while GitHub refuses REST run
// reads, and an open run's stays.
func TestClosedRunIsForgottenWhileGitHubRefusesRunReads(t *testing.T) {
	for status, waiting := range map[string]int{"completed": 0, "queued": 1, "in_progress": 1} {
		h, last, _ := quietJob(t, 5, &runAnswers{})
		h.now = last.Add(quietAssigned)
		gh := &githubRuns{t: t, now: func() time.Time { return h.now }, rest: allowanceUsed, reset: h.now.Add(25 * time.Minute),
			path: map[int64]string{proofRun: ".github/workflows/proof.yml"}, status: map[int64]string{proofRun: status}}
		h.svc.RunReader = gh.api().RunClosed
		h.svc.Place(context.Background())
		if len(h.svc.waiting) != waiting {
			t.Errorf("a %s run: %d jobs waiting, want %d", status, len(h.svc.waiting), waiting)
		}
	}
}

// GraphQL answers less than REST where the sign-in may not read check suites
// or the workflow file is another repository's: what it did not answer is an
// unread fact, never a guess, and a sign-in that may not read check suites
// still reads the workflow.
func TestRunFactsGraphQLDoesNotAnswerAreUnread(t *testing.T) {
	now := time.Date(2026, 12, 25, 18, 47, 0, 0, time.UTC)
	refusing := func() *githubRuns {
		return &githubRuns{t: t, now: func() time.Time { return now }, rest: allowanceUsed, reset: now.Add(25 * time.Minute),
			path:   map[int64]string{proofRun: ".github/workflows/proof.yml"},
			status: map[int64]string{proofRun: "completed"}}
	}
	ctx := context.Background()

	gh := refusing()
	gh.noChecks = true
	api := gh.api()
	if p, err := api.RunWorkflow(ctx, "octo-org/app", proofRun); p != ".github/workflows/proof.yml" || err != nil {
		t.Errorf("with check suites not permitted the workflow read %q, %v; want the run's file", p, err)
	}
	if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); closed || err == nil {
		t.Errorf("with check suites not permitted the run read closed %v, %v; want an error", closed, err)
	}

	gh = refusing()
	gh.fileRepo = "octo-org/policies"
	if p, err := gh.api().RunWorkflow(ctx, "octo-org/app", proofRun); err == nil {
		t.Errorf("another repository's workflow file read as %q", p)
	}
	if closed, err := refusing().api().RunClosed(ctx, "octo-org/app", 1); closed || err == nil {
		t.Errorf("a run GitHub has no record of read closed %v, %v; want an error", closed, err)
	}
}

// Every order of three reads, each with one of GitHub's five answers to either
// kind of read and one of three pauses before the next (none, to a second
// before the next refusal ends, or to its end): no kind of read is sent before the time GitHub last named for
// it, each is sent again at that time, another refusal holds nothing, and a
// read answers what GitHub said of the run or an error, never a guess.
func TestRefusedRunReadsWaitForGitHubsNamedTimeInEveryOrder(t *testing.T) {
	kinds := []answerKind{answers, allowanceUsed, tooFast, retryAfter, notPermitted}
	// The waits GitHub names, and a minute where it names none.
	const reset, retry, unnamed = 25 * time.Minute, 7 * time.Minute, time.Minute
	named := map[answerKind]time.Duration{allowanceUsed: reset, retryAfter: retry, tooFast: unnamed}
	type pause int
	const (
		none pause = iota
		justBefore
		toTheEnd
	)
	type step struct {
		rest, graph answerKind
		pause       pause
	}
	var steps []step
	for _, r := range kinds {
		for _, g := range kinds {
			for _, p := range []pause{none, justBefore, toTheEnd} {
				steps = append(steps, step{r, g, p})
			}
		}
	}
	ctx := context.Background()
	start := time.Date(2026, 12, 25, 18, 47, 0, 0, time.UTC)
	run := func(order ...step) error {
		now := start
		gh := &githubRuns{t: t, now: func() time.Time { return now }, wait: retry,
			path:   map[int64]string{proofRun: ".github/workflows/proof.yml"},
			status: map[int64]string{proofRun: "completed"}}
		api := gh.api()
		var restUntil, graphUntil time.Time
		for i, s := range order {
			gh.rest, gh.graph, gh.reset = s.rest, s.graph, now.Add(reset)
			gh.restN, gh.graphN = 0, 0
			closed, err := api.RunClosed(ctx, "octo-org/app", proofRun)

			wantRest, wantGraph, wantAnswer := 0, 0, false
			if !now.Before(restUntil) {
				wantRest = 1
				if w := named[s.rest]; w > 0 {
					restUntil = now.Add(w)
				}
				wantAnswer = s.rest == answers
			}
			if now.Before(restUntil) && !now.Before(graphUntil) {
				wantGraph = 1
				if w := named[s.graph]; w > 0 {
					graphUntil = now.Add(w)
				}
				wantAnswer = s.graph == answers
			}
			if gh.restN != wantRest || gh.graphN != wantGraph {
				return fmt.Errorf("read %d of %v sent %d REST and %d GraphQL reads, want %d and %d", i+1, order,
					gh.restN, gh.graphN, wantRest, wantGraph)
			}
			if closed != wantAnswer || (err == nil) != wantAnswer {
				return fmt.Errorf("read %d of %v answered closed %v, %v; want an answer: %v", i+1, order, closed, err, wantAnswer)
			}
			var end time.Time // of the refusal that ends next
			for _, until := range []time.Time{restUntil, graphUntil} {
				if until.After(now) && (end.IsZero() || until.Before(end)) {
					end = until
				}
			}
			if s.pause != none && !end.IsZero() {
				now = end
				if s.pause == justBefore {
					now = end.Add(-time.Second)
				}
			}
		}
		return nil
	}
	for _, a := range steps {
		for _, b := range steps {
			for _, c := range steps {
				// The pause after the last read changes nothing.
				if c.pause != none {
					continue
				}
				if err := run(a, b, c); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}
