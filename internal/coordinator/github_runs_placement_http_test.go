//go:build !windows

package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Intent: the coordinator's placement engine uses facts obtained by its real
// HTTP client, not a replacement workflow reader. Recorded scale-set inputs
// and a disposable place provide an independent ordering oracle: verify is a
// reusable workflow belonging to a release run and must precede older jobs.
// Machine launches remain isolated in the existing harness; this validates
// local coordinator placement and HTTP behavior, not a real GitHub tenant.
func TestRunHTTPWorkflowFactsReachPlacement(t *testing.T) {
	var mu sync.Mutex
	rest, graph := 0, 0
	files := map[string]string{
		"/octo-org/app/actions/runs/39361345555": ".github/workflows/release.yml",
		"/octo-org/app/actions/runs/39372831799": ".github/workflows/journeys.yml",
		"/octo-org/app/actions/runs/39381269010": ".github/workflows/journeys.yml",
		"/octo-user/tool/actions/runs/39370000001": ".github/workflows/suite.yml",
		"/octo-user/wallet/actions/runs/39370000002": ".github/workflows/release.yml",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" {
			rest++
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"message":"Too many requests"}`)
			t.Logf("%s %s -> 429 Retry-After=3600", r.Method, r.URL.Path)
			return
		}
		graph++
		var asked struct {
			Query string
			Variables struct{ URL string }
		}
		if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
			t.Errorf("invalid request: %v", err)
		}
		page := strings.TrimPrefix(asked.Variables.URL, "https://github.com")
		file, ok := files[page]
		if !ok || r.Method != "POST" || r.URL.Path != "/graphql" || strings.Contains(asked.Query, "checkSuite") {
			t.Errorf("unexpected workflow request: %s %s %+v", r.Method, r.URL.Path, asked)
			http.Error(w, "unexpected", 500)
			return
		}
		repo, _, _ := strings.Cut(strings.TrimPrefix(page, "/"), "/actions/runs/")
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"resource": map[string]any{
			"resourcePath": page, "file": map[string]string{"path": file, "repositoryName": repo}}}})
		t.Logf("POST /graphql %s -> top-level workflow %s (no check-suite access)", page, file)
	}))
	defer server.Close()
	got := takeOrder(t, onePlace(t.TempDir(), "workflow:release", "shortest"), func(h *harness) {
		api := NewGitHubAPI(func(context.Context) (string, error) { return "local-only", nil })
		api.base = server.URL
		api.now = func() time.Time { return h.now }
		h.svc.WorkflowReader = api.RunWorkflow
	})
	if len(got) == 0 || got[0] != oVerify {
		t.Fatalf("placement order %v, want %s first", got, oVerify)
	}
	mu.Lock()
	defer mu.Unlock()
	if rest != 1 || graph != len(files) { t.Errorf("network reads: REST=%d GraphQL=%d, want 1 and %d", rest, graph, len(files)) }
	t.Logf("Actual place order: %v; reusable verify received release priority; REST=%d GraphQL=%d", got, rest, graph)
}

// Intent: closed runs are forgotten despite a REST limit; open runs and
// unread facts are retained. The existing quiet-job fixture describes a job
// whose cancellation message was lost. Only the GitHub boundary is emulated;
// the real HTTP client and placement cleanup run and persist their results.
func TestRunHTTPStatusFactsReachQuietJobCleanup(t *testing.T) {
	for _, tc := range []struct { status string; code int; body string; waiting int }{
		{"completed", 200, runHTTPClosed, 0},
		{"queued", 200, `{"data":{"resource":{"resourcePath":"/octo-org/app/actions/runs/39463703013","checkSuite":{"status":"QUEUED"}}}}`, 1},
		{"in progress", 200, `{"data":{"resource":{"resourcePath":"/octo-org/app/actions/runs/39463703013","checkSuite":{"status":"IN_PROGRESS"}}}}`, 1},
		{"permission denied", 200, runHTTPDenied, 1},
		{"both APIs limited", 200, `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`, 1},
	} {
		t.Run(tc.status, func(t *testing.T) {
			h, last, _ := quietJob(t, 5, &runAnswers{})
			h.now = last.Add(quietAssigned)
			api := runHTTPEndpoint(t, runHTTPGet(429, map[string]string{"Retry-After":"420"}, `{}`), runHTTPGraph("status", tc.code, nil, tc.body))
			api.now = func() time.Time { return h.now }
			h.svc.RunReader = api.RunClosed
			h.svc.Place(context.Background())
			if len(h.svc.waiting) != tc.waiting { t.Fatalf("waiting jobs=%d, want %d", len(h.svc.waiting), tc.waiting) }
			restarted, err := NewService(h.cfg, h.svc.Log, h.launcher)
			if err != nil { t.Fatal(err) }
			if len(restarted.waiting) != tc.waiting { t.Fatalf("persisted waiting jobs=%d, want %d", len(restarted.waiting), tc.waiting) }
			t.Logf("run %s: waiting jobs=%d, after reopening persisted state=%d", tc.status, len(h.svc.waiting), len(restarted.waiting))
		})
	}
}
