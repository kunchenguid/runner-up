//go:build !windows

package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Intent: exercise the real GitHub HTTP client against a disposable network
// endpoint, not a replacement RoundTripper. The oracle is the user-facing
// run-read contract in README and GitHub's REST rate-limit headers / GraphQL
// WorkflowRun fields. In particular, checkSuite is non-null: denying it nulls
// resource. Workflow-only queries must not need permission to read checks.
// The synthetic clock makes minute/hour boundaries deterministic; all reads
// still travel through net/http to the local server.
type runHTTPReply struct {
	method, path, fact string
	code               int
	headers            map[string]string
	body               string
}

func runHTTPEndpoint(t *testing.T, replies ...runHTTPReply) *GithubAPI {
	t.Helper()
	var mu sync.Mutex
	next := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if next >= len(replies) {
			t.Errorf("unexpected network request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", 500)
			return
		}
		want := replies[next]
		next++
		if r.Method != want.method || r.URL.Path != want.path || r.Header.Get("Authorization") != "Bearer local-only" {
			t.Errorf("request %d: %s %s, want %s %s with synthetic authorization", next, r.Method, r.URL.Path, want.method, want.path)
		}
		if want.fact != "" {
			var asked struct {
				Query string
				Variables struct{ URL string }
			}
			if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
				t.Errorf("invalid GraphQL request: %v", err)
			}
			// The emitted query is an owned wire contract, not source text.
			file, checks := strings.Contains(asked.Query, "file {"), strings.Contains(asked.Query, "checkSuite {")
			if file != (want.fact == "file") || checks != (want.fact == "status") || asked.Variables.URL != "https://github.com/octo-org/app/actions/runs/39463703013" {
				t.Errorf("unexpected GraphQL selection or run URL: %+v", asked)
			}
			t.Logf("HTTP request %d: %s %s fact=%s url=%s", next, r.Method, r.URL.Path, want.fact, asked.Variables.URL)
		} else {
			t.Logf("HTTP request %d: %s %s", next, r.Method, r.URL.Path)
		}
		for k, v := range want.headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(want.code)
		fmt.Fprint(w, want.body)
		t.Logf("HTTP response %d: status=%d headers=%v body=%s", next, want.code, want.headers, want.body)
	}))
	t.Cleanup(func() {
		server.Close()
		mu.Lock()
		defer mu.Unlock()
		if next != len(replies) {
			t.Errorf("received %d requests, expected %d", next, len(replies))
		}
	})
	api := NewGitHubAPI(func(context.Context) (string, error) { return "local-only", nil })
	api.base = server.URL
	api.client.Timeout = 5 * time.Second
	return api
}

const runHTTPPath = "/repos/octo-org/app/actions/runs/39463703013"
const runHTTPRest = `{"id":39463703013,"path":".github/workflows/proof.yml","status":"completed","repository":{"full_name":"octo-org/app"}}`
const runHTTPFile = `{"data":{"resource":{"resourcePath":"/octo-org/app/actions/runs/39463703013","file":{"path":".github/workflows/proof.yml","repositoryName":"octo-org/app"}}}}`
const runHTTPClosed = `{"data":{"resource":{"resourcePath":"/octo-org/app/actions/runs/39463703013","checkSuite":{"status":"COMPLETED"}}}}`
const runHTTPDenied = `{"data":{"resource":null},"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}]}`

func runHTTPGet(code int, headers map[string]string, body string) runHTTPReply {
	return runHTTPReply{method: "GET", path: runHTTPPath, code: code, headers: headers, body: body}
}

func runHTTPGraph(fact string, code int, headers map[string]string, body string) runHTTPReply {
	return runHTTPReply{method: "POST", path: "/graphql", fact: fact, code: code, headers: headers, body: body}
}

// The one-minute minimum and one-hour maximum are policy from README, not
// derived from githubWait. This rejects early retries, permanent fallback,
// ignored Retry-After, and treating a normal permission denial as a limit.
func TestRunHTTPRESTCooldownAndRecovery(t *testing.T) {
	start := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		code int
		headers map[string]string
		body string
		wait time.Duration
	}{
		{"hourly reset", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(start.Add(25*time.Minute).Unix(), 10)}, `{"message":"API rate limit exceeded"}`, 25*time.Minute},
		{"retry after", 429, map[string]string{"Retry-After": "420"}, `{"message":"Too many requests"}`, 7*time.Minute},
		{"secondary message", 403, nil, `{"message":"You have exceeded a secondary rate limit."}`, time.Minute},
		{"minimum", 429, map[string]string{"Retry-After": "10"}, `{}`, time.Minute},
		{"maximum", 429, map[string]string{"Retry-After": "7200"}, `{}`, time.Hour},
		{"past reset", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(start.Add(-time.Minute).Unix(), 10)}, `{}`, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := runHTTPEndpoint(t, runHTTPGet(tc.code, tc.headers, tc.body),
				runHTTPGraph("file", 200, nil, runHTTPFile), runHTTPGraph("status", 200, nil, runHTTPClosed),
				runHTTPGet(200, nil, runHTTPRest))
			now := start
			api.now = func() time.Time { return now }
			p, err := api.RunWorkflow(context.Background(), "octo-org/app", proofRun)
			if err != nil || p != ".github/workflows/proof.yml" { t.Fatalf("fallback workflow=%q err=%v", p, err) }
			now = start.Add(tc.wait-time.Nanosecond)
			closed, err := api.RunClosed(context.Background(), "octo-org/app", proofRun)
			if !closed || err != nil { t.Fatalf("before reset closed=%v err=%v", closed, err) }
			now = start.Add(tc.wait)
			closed, err = api.RunClosed(context.Background(), "octo-org/app", proofRun)
			if !closed || err != nil { t.Fatalf("at reset closed=%v err=%v", closed, err) }
			t.Logf("workflow=%s; completed=true via GraphQL at %s; REST recovered exactly at %s", p, tc.wait-time.Nanosecond, tc.wait)
		})
	}
}

// Both APIs have independent allowances. No network traffic is allowed while
// both are held; whichever becomes available first must be used at its reset.
func TestRunHTTPBothAllowancesAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name string
		rest, graph time.Duration
		graphCode int
		graphHeaders map[string]string
		graphBody string
	}{
		{"GraphQL HTTP 200 rate error expires first", 7*time.Minute, time.Minute, 200, nil, `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`},
		{"REST expires before GraphQL Retry-After", time.Minute, 7*time.Minute, 429, map[string]string{"Retry-After":"420"}, `{}`},
		{"GraphQL secondary HTTP 403", 7*time.Minute, time.Minute, 403, nil, `{"message":"You have exceeded a secondary rate limit."}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := []runHTTPReply{runHTTPGet(429, map[string]string{"Retry-After":strconv.Itoa(int(tc.rest/time.Second))}, `{}`), runHTTPGraph("status", tc.graphCode, tc.graphHeaders, tc.graphBody)}
			if tc.graph < tc.rest { replies = append(replies, runHTTPGraph("status", 200, nil, runHTTPClosed)) } else { replies = append(replies, runHTTPGet(200, nil, runHTTPRest)) }
			api := runHTTPEndpoint(t, replies...)
			start := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
			now := start
			api.now = func() time.Time { return now }
			read := func() (bool, error) { return api.RunClosed(context.Background(), "octo-org/app", proofRun) }
			if closed, err := read(); closed || err == nil { t.Fatalf("both refused: closed=%v err=%v", closed, err) }
			first := min(tc.rest, tc.graph)
			for _, elapsed := range []time.Duration{0, first/2, first-time.Nanosecond} {
				now = start.Add(elapsed)
				if closed, err := read(); closed || err == nil { t.Fatalf("held at %s: closed=%v err=%v", elapsed, closed, err) }
				t.Logf("at %s both APIs held; no network request", elapsed)
			}
			now = start.Add(first)
			if closed, err := read(); !closed || err != nil { t.Fatalf("recovered at %s: closed=%v err=%v", first, closed, err) }
			t.Logf("completed=true at first API recovery, %s", first)
		})
	}
}

// REST works without check-suite permission. A non-rate 403 never switches
// APIs or delays the next request. With REST limited, workflow-only GraphQL
// still works when a status query has schema-valid non-null propagation.
func TestRunHTTPPermissionIsolation(t *testing.T) {
	t.Run("REST first and ordinary 403 has no cooldown", func(t *testing.T) {
		api := runHTTPEndpoint(t, runHTTPGet(200, nil, runHTTPRest),
			runHTTPGet(403, map[string]string{"X-Accepted-GitHub-Permissions":"actions=read"}, `{"message":"Resource not accessible by integration"}`),
			runHTTPGet(403, nil, `{"message":"Resource not accessible by integration"}`), runHTTPGet(200, nil, runHTTPRest))
		for i, wantErr := range []bool{false, true, true, false} {
			closed, err := api.RunClosed(context.Background(), "octo-org/app", proofRun)
			if (err != nil) != wantErr || closed == wantErr { t.Fatalf("read %d: closed=%v err=%v", i, closed, err) }
			t.Logf("read %d: closed=%v error=%v; REST only", i+1, closed, err)
		}
	})
	t.Run("workflow does not select inaccessible check suite", func(t *testing.T) {
		api := runHTTPEndpoint(t, runHTTPGet(429, map[string]string{"Retry-After":"420"}, `{}`),
			runHTTPGraph("file", 200, nil, runHTTPFile), runHTTPGraph("status", 200, nil, runHTTPDenied),
			runHTTPGraph("status", 200, nil, runHTTPDenied), runHTTPGraph("file", 200, nil, runHTTPFile))
		for _, fact := range []string{"file", "status", "status", "file"} {
			if fact == "file" {
				p, err := api.RunWorkflow(context.Background(), "octo-org/app", proofRun)
				if p != ".github/workflows/proof.yml" || err != nil { t.Fatalf("workflow=%q err=%v", p, err) }
				t.Logf("check suites denied, workflow=%s", p)
			} else {
				closed, err := api.RunClosed(context.Background(), "octo-org/app", proofRun)
				if closed || err == nil { t.Fatalf("denied status: closed=%v err=%v", closed, err) }
				t.Logf("check suites denied, status unread: %v (not guessed closed)", err)
			}
		}
	})
}

// Missing/mismatched facts must stay unread rather than assign another run's
// priority or discard a job. These are schema-shaped external responses.
func TestRunHTTPRejectsUntrustedFacts(t *testing.T) {
	for _, tc := range []struct { name, fact, body string }{
		{"no run", "status", `{"data":{"resource":null}}`},
		{"other run", "status", `{"data":{"resource":{"resourcePath":"/octo-org/app/actions/runs/1","checkSuite":{"status":"COMPLETED"}}}}`},
		{"other workflow repository", "file", `{"data":{"resource":{"resourcePath":"/octo-org/app/actions/runs/39463703013","file":{"path":".github/workflows/proof.yml","repositoryName":"octo-org/policies"}}}}`},
		{"not a workflow file", "file", `{"data":{"resource":{"resourcePath":"/octo-org/app/actions/runs/39463703013","file":{"path":"README.md","repositoryName":"octo-org/app"}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := runHTTPEndpoint(t, runHTTPGet(429, nil, `{}`), runHTTPGraph(tc.fact, 200, nil, tc.body))
			var err error
			if tc.fact == "file" {
				var p string
				p, err = api.RunWorkflow(context.Background(), "octo-org/app", proofRun)
				if p != "" { t.Errorf("untrusted workflow=%q", p) }
			} else {
				var closed bool
				closed, err = api.RunClosed(context.Background(), "octo-org/app", proofRun)
				if closed { t.Error("untrusted run marked closed") }
			}
			if err == nil { t.Fatal("untrusted fact accepted") }
			t.Logf("untrusted fact rejected: %v", err)
		})
	}
}
