package view

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/jobclient"
)

func TestJobViewAndAPIAgree(t *testing.T) {
	job := contract.Job{ID: 42, Name: "<script>alert(1)</script>", Repository: "example/private",
		Status: "completed", Conclusion: "success", GitHubURL: "https://github.com/example/private/actions/runs/1/job/42",
		Events: []contract.Event{{Kind: "queued", Source: "GitHub", At: time.Now()}, {Kind: "completed", Source: "GitHub", At: time.Now().Add(time.Second)}}}
	srv := New(func(_ context.Context, id int64) (contract.Job, error) {
		if id != job.ID {
			return contract.Job{}, &jobclient.HTTPError{Status: 404}
		}
		return job, nil
	}, func(r *http.Request) (string, error) {
		if r.Header.Get("Authorization") != "Bearer valid" {
			return "", errors.New("identity required")
		}
		return "test@example.com", nil
	}, "project")
	get := func(path string, auth bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if auth {
			req.Header.Set("Authorization", "Bearer valid")
		}
		resp := httptest.NewRecorder()
		srv.ServeHTTP(resp, req)
		return resp
	}
	for _, path := range []string{"/jobs/42", "/v1/jobs/42"} {
		if code := get(path, false).Code; code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s status %d", path, code)
		}
	}
	rendered := get("/jobs/42", true)
	if rendered.Code != 200 || !strings.Contains(rendered.Body.String(), "Succeeded") || strings.Contains(rendered.Body.String(), job.Name) {
		t.Fatalf("unexpected rendered job: %d %s", rendered.Code, rendered.Body.String())
	}
	api := get("/v1/jobs/42", true)
	var decoded contract.Job
	if err := json.Unmarshal(api.Body.Bytes(), &decoded); err != nil || decoded.ID != job.ID || decoded.Name != job.Name || decoded.Conclusion != job.Conclusion {
		t.Fatalf("unexpected API output: %s; %v", api.Body.String(), err)
	}
	if code := get("/jobs/11", true).Code; code != 404 {
		t.Fatalf("missing job status %d", code)
	}
	if code := get("/jobs/not-a-job", true).Code; code != 400 {
		t.Fatalf("invalid job status %d", code)
	}
	if code := get("/health", false).Code; code != 200 {
		t.Fatalf("health status %d", code)
	}
}

func TestJobLoadFailureVisible(t *testing.T) {
	handler := New(func(context.Context, int64) (contract.Job, error) {
		return contract.Job{}, errors.New("internal secret")
	}, func(*http.Request) (string, error) { return "ok", nil }, "")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/jobs/9", nil))
	if rec.Code != 502 || !strings.Contains(rec.Body.String(), "temporarily unavailable") || strings.Contains(rec.Body.String(), "internal secret") {
		t.Fatalf("unexpected error page %s", rec.Body.String())
	}
}

func TestOverviewAndOperations(t *testing.T) {
	auth := func(*http.Request) (string, error) { return "operator@example.com", nil }
	read := func(_ context.Context, path string, _ url.Values) (map[string]any, error) {
		if path != "/v1/fleet" {
			return nil, errors.New("unavailable")
		}
		var fleet map[string]any
		err := json.Unmarshal([]byte(`{"observed_at":"2025-01-01T00:00:00Z","project":"project","installation_id":123,"health":"healthy","running":1,"queued":1,"oldest_waiting":{"id":42,"wait_seconds":7},"recent":[{"id":42,"name":"Build","repository":"acme/repo","status":"queued"}],"attention":[{"job":{"id":42},"message":"Pool at limit"}]}`), &fleet)
		return fleet, err
	}
	handler := NewOperations(nil, read, auth, "project", "https://spotci.example", "https://mcp.spotci.example/mcp")
	for path, expected := range map[string]string{"/": "Pool at limit", "/connect": "https://mcp.spotci.example/mcp", "/v1/whoami": "operator@example.com"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), expected) {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		if path == "/" && !strings.Contains(rec.Body.String(), "Stale observation") {
			t.Fatal("stale observation is missing")
		}
	}
}

func TestRecoveryViewSeparatesAttemptMetadataAndExecution(t *testing.T) {
	job := contract.Job{ID: 42, RunID: 7, Name: "Recoverable", Repository: "example/private", Status: "completed", Conclusion: "failure"}
	for _, fixture := range []struct {
		name     string
		recovery string
		expected []string
	}{
		{"classified", `{"status":"observed","retry_attempt":2,"message":"Retry observed","rerun_job_ids":[101,102,103],"attribution":{"status":"partial","executed_job_ids":[101],"carried_forward_job_ids":[102],"unresolved_job_ids":[103],"attempt_job_ids":[101,102,103]}}`,
			[]string{"Jobs executed again:", "Previous results carried forward:", "Execution unconfirmed:", "<li>101</li>", "<li>102</li>", "<li>103</li>"}},
		{"legacy", `{"status":"observed","retry_attempt":2,"message":"GitHub attempt 2 ran jobs 101","rerun_job_ids":[101]}`,
			[]string{"Historical GitHub retry metadata recorded", "GitHub attempt metadata (execution unconfirmed):", "<li>101</li>"}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			read := func(_ context.Context, path string, _ url.Values) (map[string]any, error) {
				if path != "/v1/jobs/42/explain" {
					return nil, errors.New("unexpected read")
				}
				var result map[string]any
				err := json.Unmarshal([]byte(`{"message":"Completed","next_step":"Review","job":{"id":42,"status":"completed","recovery":`+fixture.recovery+`},"pool":{"id":"spotci-workers","limit":1},"observed_at":"2026-12-17T12:00:00Z"}`), &result)
				return result, err
			}
			handler := NewOperations(func(context.Context, int64) (contract.Job, error) { return job, nil },
				read, func(*http.Request) (string, error) { return "viewer@example.com", nil },
				"project", "https://spotci.example", "")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest("GET", "/jobs/42", nil))
			for _, expected := range fixture.expected {
				if rec.Code != 200 || !strings.Contains(rec.Body.String(), expected) {
					t.Fatalf("missing recovery presentation %q: %s", expected, rec.Body.String())
				}
			}
			if strings.Contains(rec.Body.String(), "GitHub attempt 2 ran jobs") {
				t.Fatal("unclassified historical metadata was presented as executed")
			}
		})
	}
}
