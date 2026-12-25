package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/kunchenguid/runner-up/internal/plan"
)

// GitHub counts REST reads of workflow runs in an hourly window of their own,
// shared by everything that uses the sign-in and not shown by gh api
// rate_limit. Once it is used up, GitHub refuses every REST run read until the
// window resets, while GraphQL, which has its own allowance, still answers. So
// from a refusal until the time GitHub names, runs are read through GraphQL,
// and if GitHub refuses that for a rate limit too, not at all until one of the
// two times passes. REST comes first otherwise: GraphQL reads a run's status
// from its check suite, which a sign-in allowed to read runs may not be
// allowed to read.

// runRefusals holds until when GitHub refuses each way of reading a run. Only
// placement passes read runs, one at a time (reads.go), so it needs no lock.
type runRefusals struct {
	restRefused, graphRefused time.Time
}

// runRecord is what GitHub says of one workflow run, checked to be the run
// asked for. A field is empty when GitHub does not say or, through GraphQL, was
// not asked.
type runRecord struct {
	path   string // the top-level workflow file, with a ref or without
	status string // as REST spells it, such as in_progress
}

// RunWorkflow reads a workflow run's top-level workflow file, such as
// .github/workflows/release.yml.
func (a *GithubAPI) RunWorkflow(ctx context.Context, repo string, id int64) (string, error) {
	run, err := a.readRun(ctx, repo, id, graphFile)
	if err != nil {
		return "", err
	}
	p := plan.WorkflowPath(run.path)
	file := strings.TrimPrefix(p, ".github/workflows/")
	if file == p || file == "" || strings.Contains(file, "/") ||
		!(strings.HasSuffix(file, ".yml") || strings.HasSuffix(file, ".yaml")) {
		return "", fmt.Errorf("run %d of %s has no matching workflow file", id, repo)
	}
	return p, nil
}

// RunClosed reads whether GitHub has closed a workflow run: a run cancelled or
// finished is completed, and so is every job of it, until the run is run
// again.
func (a *GithubAPI) RunClosed(ctx context.Context, repo string, id int64) (bool, error) {
	run, err := a.readRun(ctx, repo, id, graphStatus)
	if err != nil {
		return false, err
	}
	if run.status == "" {
		return false, fmt.Errorf("run %d of %s has no status", id, repo)
	}
	return run.status == "completed", nil
}

// readRun reads a run through REST, or through GraphQL while GitHub refuses
// REST run reads for a rate limit. GraphQL is asked only for fact.
func (a *GithubAPI) readRun(ctx context.Context, repo string, id int64, fact graphFact) (runRecord, error) {
	if !a.now().Before(a.runs.restRefused) {
		run, err := a.restRun(ctx, repo, id)
		wait, refused := githubWait(err)
		if !refused {
			return run, err
		}
		a.runs.restRefused = a.now().Add(wait)
		a.log.Warn("GitHub refuses run reads for its rate limit; reading runs through GraphQL",
			"until", a.runs.restRefused.Format(time.RFC3339), "err", err)
	}
	if a.now().Before(a.runs.graphRefused) {
		return runRecord{}, fmt.Errorf("GitHub refuses run reads for its rate limits: REST until %s, GraphQL until %s",
			a.runs.restRefused.Format(time.RFC3339), a.runs.graphRefused.Format(time.RFC3339))
	}
	run, err := a.graphRun(ctx, repo, id, fact)
	if wait, refused := githubWait(err); refused {
		a.runs.graphRefused = a.now().Add(wait)
	}
	return run, err
}

func (a *GithubAPI) restRun(ctx context.Context, repo string, id int64) (runRecord, error) {
	var run struct {
		ID         int64  `json:"id"`
		Path       string `json:"path"`
		Status     string `json:"status"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if _, err := a.get(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d", repo, id), &run); err != nil {
		return runRecord{}, err
	}
	if run.ID != id || run.Repository.FullName != repo {
		return runRecord{}, fmt.Errorf("GitHub answered with another run than %d of %s", id, repo)
	}
	return runRecord{path: run.Path, status: run.Status}, nil
}

// graphFact is the part of a workflow run one GraphQL read selects.
type graphFact string

const (
	graphFile   graphFact = "file { path repositoryName }"
	graphStatus graphFact = "checkSuite { status }"
)

func (a *GithubAPI) graphRun(ctx context.Context, repo string, id int64, fact graphFact) (runRecord, error) {
	page := fmt.Sprintf("/%s/actions/runs/%d", repo, id)
	query := fmt.Sprintf("query($url: URI!) { resource(url: $url) { ... on WorkflowRun { resourcePath %s } } }", fact)
	body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]string{"url": "https://github.com" + page}})
	if err != nil {
		return runRecord{}, err
	}
	var answer struct {
		Data struct {
			Resource struct {
				ResourcePath string `json:"resourcePath"`
				File         struct {
					Path           string `json:"path"`
					RepositoryName string `json:"repositoryName"`
				} `json:"file"`
				CheckSuite struct {
					Status string `json:"status"`
				} `json:"checkSuite"`
			} `json:"resource"`
		} `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	h, err := a.send(ctx, http.MethodPost, "/graphql", bytes.NewReader(body), &answer)
	if err != nil {
		return runRecord{}, err
	}
	kind := ""
	for _, e := range answer.Errors {
		// GraphQL answers HTTP 200 to a request it refuses for a rate limit.
		if e.Type == "RATE_LIMITED" || namesRateLimit(h, e.Message) {
			return runRecord{}, fmt.Errorf("POST /graphql: %w", a.rateLimit(http.StatusOK, h))
		}
		if graphErrorType.MatchString(e.Type) {
			kind = " (" + e.Type + ")"
		}
	}
	found := answer.Data.Resource
	if found.ResourcePath != page {
		return runRecord{}, fmt.Errorf("GraphQL found no run %d of %s%s", id, repo, kind)
	}
	run := runRecord{status: strings.ToLower(found.CheckSuite.Status)}
	// A required workflow's file lives in another repository, where the same
	// path names another workflow.
	if found.File.RepositoryName == repo {
		run.path = found.File.Path
	}
	return run, nil
}

// graphErrorType keeps a GraphQL answer from writing arbitrary text into the
// log.
var graphErrorType = regexp.MustCompile(`^[A-Z_]{1,40}$`)
