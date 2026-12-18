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
