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

// These integration tests run the real GithubAPI HTTP client against a local
// GitHub protocol emulator. The oracle is the documented REST/GraphQL wire
// contract and README's cooldown policy, not the API's internal refusal state.
type runHTTPReply struct {
	code int
	head http.Header
	body any
}

type runHTTPServer struct {
	mu            sync.Mutex
	rest, graph   runHTTPReply
	restN, graphN int
	noChecks      bool
	fileRepo      string
	paths         map[int64]string
	statuses      map[int64]string
	wrongRun      bool
}

func newRunHTTP(t *testing.T, now func() time.Time) (*GithubAPI, *runHTTPServer) {
	t.Helper()
	g := &runHTTPServer{
		paths:    map[int64]string{proofRun: ".github/workflows/proof.yml"},
		statuses: map[int64]string{proofRun: "completed"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer synthetic-local-token" {
			t.Error("request missing synthetic token")
		}
		var reply runHTTPReply
		var repo string
		var id int64
		var query string
		graph := r.URL.Path == "/graphql"
		if graph {
			g.graphN++
			reply = g.graph
			if r.Method != http.MethodPost {
				t.Errorf("GraphQL method %s, want POST", r.Method)
			}
			var request struct {
				Query     string
				Variables map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			query = request.Query
			page := strings.TrimPrefix(request.Variables["url"], "https://github.com/")
			repo, page, _ = strings.Cut(page, "/actions/runs/")
			id, _ = strconv.ParseInt(page, 10, 64)
		} else {
			g.restN++
			reply = g.rest
			if r.Method != http.MethodGet {
				t.Errorf("REST method %s, want GET", r.Method)
			}
			var run string
			repo, run, _ = strings.Cut(strings.TrimPrefix(r.URL.Path, "/repos/"), "/actions/runs/")
			id, _ = strconv.ParseInt(run, 10, 64)
		}
		code, body := reply.code, reply.body
		if code == 0 {
			code = 200
			if graph {
				var resource any
				if path, ok := g.paths[id]; ok {
					fileRepo := repo
					if g.fileRepo != "" {
						fileRepo = g.fileRepo
					}
					pageID := id
					if g.wrongRun {
						pageID++
					}
					found := map[string]any{"resourcePath": fmt.Sprintf("/%s/actions/runs/%d", repo, pageID)}
					// Selection-sensitive permission behavior: CheckSuite! denial
					// propagates null to the whole WorkflowRun resource.
					if strings.Contains(query, "file {") {
						found["file"] = map[string]string{"path": path, "repositoryName": fileRepo}
					}
					if strings.Contains(query, "checkSuite {") {
						found["checkSuite"] = map[string]string{"status": strings.ToUpper(g.statuses[id])}
					}
					resource = found
				}
				body = map[string]any{"data": map[string]any{"resource": resource}}
				if g.noChecks && strings.Contains(query, "checkSuite {") {
					body = map[string]any{"data": map[string]any{"resource": nil}, "errors": []any{map[string]string{"type": "FORBIDDEN", "message": "Resource not accessible by integration"}}}
				}
			} else {
				answerID := id
				if g.wrongRun {
					answerID++
				}
				body = map[string]any{"id": answerID, "path": g.paths[id], "status": g.statuses[id], "repository": map[string]string{"full_name": repo}}
			}
		}
		for k, vs := range reply.head {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
		t.Logf("localhost GitHub: %s %s run=%d HTTP=%d query=%q response=%v", r.Method, r.URL.Path, id, code, query, body)
	}))
	t.Cleanup(srv.Close)
	api := NewGitHubAPI(func(context.Context) (string, error) { return "synthetic-local-token", nil })
	api.base, api.now = srv.URL, now
	api.client.Timeout = 5 * time.Second
	return api, g
}

func (g *runHTTPServer) change(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f()
}

func (g *runHTTPServer) counts(t *testing.T, rest, graph int) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.restN != rest || g.graphN != graph {
		t.Fatalf("wire requests: REST=%d GraphQL=%d, want %d/%d", g.restN, g.graphN, rest, graph)
	}
	t.Logf("observed wire totals: REST=%d GraphQL=%d", g.restN, g.graphN)
}

func httpRunLimit(reset time.Time) runHTTPReply {
	return runHTTPReply{403, http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {strconv.FormatInt(reset.Unix(), 10)}}, map[string]string{"message": "API rate limit exceeded"}}
}

// A real HTTP read must preserve both facts through fallback, suppress REST
// until its named reset, and prefer REST again at that exact time.
func TestRunHTTPRestFallbackAndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	api, g := newRunHTTP(t, func() time.Time { return now })
	g.change(func() { g.rest = httpRunLimit(now.Add(25 * time.Minute)) })
	ctx := context.Background()
	workflow, err := api.RunWorkflow(ctx, "octo-org/app", proofRun)
	if err != nil || workflow != ".github/workflows/proof.yml" {
		t.Fatalf("workflow=%q err=%v", workflow, err)
	}
	closed, err := api.RunClosed(ctx, "octo-org/app", proofRun)
	if !closed || err != nil {
		t.Fatalf("closed=%v err=%v", closed, err)
	}
	t.Logf("fallback facts: workflow=%s closed=%v", workflow, closed)
	g.counts(t, 1, 2)
	now = now.Add(25*time.Minute - time.Second)
	if _, err := api.RunClosed(ctx, "octo-org/app", proofRun); err != nil {
		t.Fatal(err)
	}
	g.counts(t, 1, 3)
	g.change(func() {
		g.rest = runHTTPReply{}
		g.noChecks = true
	})
	now = now.Add(time.Second)
	if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); !closed || err != nil {
		t.Fatalf("REST recovery with checks denied: closed=%v err=%v", closed, err)
	}
	g.counts(t, 2, 3)
}

// README requires independent cooldowns bounded to one minute through one
// hour. These are boundary probes, with actual HTTP requests and a disposable
// coordinator clock; no wall-clock sleep or inspection of refusal state.
func TestRunHTTPIndependentCooldownBounds(t *testing.T) {
	for _, tc := range []struct {
		name string
		rest runHTTPReply
		wait time.Duration
	}{
		{"retry-after-short", runHTTPReply{429, http.Header{"Retry-After": {"2"}}, map[string]string{"message": "Too many requests"}}, time.Minute},
		{"retry-after-long", runHTTPReply{429, http.Header{"Retry-After": {"7200"}}, map[string]string{"message": "Too many requests"}}, time.Hour},
		{"secondary-no-time", runHTTPReply{403, nil, map[string]string{"message": "You have exceeded a secondary rate limit."}}, time.Minute},
		{"primary-reset", httpRunLimit(time.Date(2026, 12, 25, 12, 7, 0, 0, time.UTC)), 7 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
			start := now
			api, g := newRunHTTP(t, func() time.Time { return now })
			g.change(func() { g.rest = tc.rest })
			ctx := context.Background()
			if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); !closed || err != nil {
				t.Fatalf("initial fallback: %v %v", closed, err)
			}
			now = start.Add(tc.wait - time.Second)
			if _, err := api.RunClosed(ctx, "octo-org/app", proofRun); err != nil {
				t.Fatal(err)
			}
			g.counts(t, 1, 2)
			g.change(func() { g.rest = runHTTPReply{} })
			now = start.Add(tc.wait)
			if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); !closed || err != nil {
				t.Fatalf("recovery: %v %v", closed, err)
			}
			g.counts(t, 2, 2)
		})
	}
	for _, tc := range []struct {
		name  string
		reply runHTTPReply
		wait  time.Duration
	}{
		{"GraphQL-200-rate-error", runHTTPReply{200, http.Header{"X-Ratelimit-Reset": {"1798200180"}, "X-Ratelimit-Remaining": {"0"}}, map[string]any{"errors": []any{map[string]string{"type": "RATE_LIMITED", "message": "API rate limit exceeded"}}}}, 3 * time.Minute},
		{"GraphQL-HTTP-secondary", runHTTPReply{403, http.Header{"Retry-After": {"120"}}, map[string]string{"message": "You have exceeded a secondary rate limit."}}, 2 * time.Minute},
		{"GraphQL-short", runHTTPReply{429, http.Header{"Retry-After": {"1"}}, map[string]string{"message": "Too many requests"}}, time.Minute},
		{"GraphQL-long", runHTTPReply{429, http.Header{"Retry-After": {"7200"}}, map[string]string{"message": "Too many requests"}}, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
			start := now
			api, g := newRunHTTP(t, func() time.Time { return now })
			g.change(func() {
				g.rest = httpRunLimit(start.Add(time.Hour))
				g.graph = tc.reply
			})
			ctx := context.Background()
			if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); closed || err == nil {
				t.Fatalf("both limited must be unread: %v %v", closed, err)
			}
			g.counts(t, 1, 1)
			now = start.Add(tc.wait - time.Second)
			if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); closed || err == nil {
				t.Fatalf("during cooldown must be unread: %v %v", closed, err)
			}
			g.counts(t, 1, 1)
			g.change(func() { g.graph = runHTTPReply{} })
			now = start.Add(tc.wait)
			if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); !closed || err != nil {
				t.Fatalf("GraphQL recovery: %v %v", closed, err)
			}
			if tc.wait == time.Hour {
				g.counts(t, 2, 2)
			} else {
				g.counts(t, 1, 2)
			}
		})
	}
}

// Permission failures are not cooldowns. CheckSuite! denial nulls its parent
// but must not prevent a workflow-only query, and foreign/missing run facts
// must remain unread rather than guessed.
func TestRunHTTPPermissionAndIdentityGuards(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	api, g := newRunHTTP(t, func() time.Time { return now })
	g.change(func() {
		g.rest = runHTTPReply{403, http.Header{"X-Accepted-Github-Permissions": {"actions=read"}}, map[string]string{"message": "Resource not accessible by integration"}}
	})
	for i := 0; i < 2; i++ {
		if _, err := api.RunWorkflow(ctx, "octo-org/app", proofRun); err == nil {
			t.Fatal("permission refusal must fail")
		} else {
			t.Logf("REST permission refusal: %v", err)
		}
	}
	g.counts(t, 2, 0)
	g.change(func() {
		g.rest = runHTTPReply{}
		g.noChecks = true
	})
	if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); !closed || err != nil {
		t.Fatalf("REST must work without checks permission: %v %v", closed, err)
	}
	g.counts(t, 3, 0)
	g.change(func() { g.rest = httpRunLimit(now.Add(25 * time.Minute)) })
	if p, err := api.RunWorkflow(ctx, "octo-org/app", proofRun); p != ".github/workflows/proof.yml" || err != nil {
		t.Fatalf("workflow without checks permission: %q %v", p, err)
	}
	for i := 0; i < 2; i++ {
		if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); closed || err == nil {
			t.Fatalf("denied status must remain unread: %v %v", closed, err)
		} else {
			t.Logf("GraphQL permission refusal: %v", err)
		}
	}
	g.counts(t, 4, 3)
	g.change(func() {
		g.noChecks = false
		g.fileRepo = "octo-org/policies"
	})
	if p, err := api.RunWorkflow(ctx, "octo-org/app", proofRun); err == nil {
		t.Fatalf("foreign workflow accepted: %s", p)
	}
	g.change(func() {
		g.fileRepo = ""
		g.wrongRun = true
	})
	if closed, err := api.RunClosed(ctx, "octo-org/app", proofRun); closed || err == nil {
		t.Fatalf("wrong run accepted: %v %v", closed, err)
	}
	g.change(func() { g.wrongRun = false })
	if closed, err := api.RunClosed(ctx, "octo-org/app", 999); closed || err == nil {
		t.Fatalf("missing run accepted: %v %v", closed, err)
	}
	t.Log("foreign workflow, mismatched run identity, and null resource all remained unread")
}
