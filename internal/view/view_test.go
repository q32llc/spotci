package view

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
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

func TestDoctorPreservesIdentityAndRunnerParity(t *testing.T) {
	const fleetJSON = `{"installation_id":123,"project":"controller-project","observed_at":"2026-12-19T01:00:00Z","health":"degraded","runner_parity":{"status":"unknown","attempted_at":"2026-12-19T01:00:00Z","current":{"observed_at":"2026-12-19T01:00:00Z","worker_provider":"gcp","vm_inventory":"unavailable","durable_workers":2,"groups":[{"id":7,"inventory":"unavailable","durable_registrations":2}],"issues":[]},"last_complete":{"observed_at":"2026-12-19T00:58:00Z","physical_workers":3,"physical_target":3,"issue_count":1,"issues":[{"kind":"orphan_registration","runner_id":8}]},"last_complete_age_seconds":120}}`
	var fleet map[string]any
	if err := json.Unmarshal([]byte(fleetJSON), &fleet); err != nil {
		t.Fatal(err)
	}
	reads := 0
	read := func(_ context.Context, path string, _ url.Values) (map[string]any, error) {
		reads++
		if path != "/v1/fleet" {
			t.Fatalf("unexpected controller request: %s", path)
		}
		return fleet, nil
	}
	auth := func(r *http.Request) (string, error) {
		if r.Header.Get("Authorization") != "Bearer operator" {
			return "", errors.New("identity required")
		}
		return "operator@example.com", nil
	}
	handler := NewOperatorOperations(nil, read, auth, "installation-project", "https://spotci.example", "", OperatorAccess{
		Role: func(string) string { return "operator" },
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/doctor", nil)
	anonymous := httptest.NewRecorder()
	handler.ServeHTTP(anonymous, req)
	if anonymous.Code != http.StatusUnauthorized || reads != 0 {
		t.Fatalf("anonymous doctor accessed fleet: %d, reads=%d", anonymous.Code, reads)
	}
	get := func(path string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer operator")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var result map[string]any
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		return result
	}
	doctor := get("/v1/doctor")
	whoami := get("/v1/whoami")
	if !reflect.DeepEqual(doctor["runner_parity"], fleet["runner_parity"]) {
		t.Fatalf("doctor modified or omitted runner parity: %#v", doctor["runner_parity"])
	}
	delete(doctor, "runner_parity")
	if _, present := whoami["runner_parity"]; present || !reflect.DeepEqual(doctor, whoami) {
		t.Fatalf("doctor identity differs from whoami: %#v, %#v", doctor, whoami)
	}
	if whoami["account"] != "operator@example.com" || whoami["project"] != "installation-project" ||
		whoami["role"] != "operator" || whoami["installation_id"] != float64(123) ||
		whoami["health"] != "degraded" || !reflect.DeepEqual(whoami["scopes"], []any{"spotci.read", "spotci.write"}) {
		t.Fatalf("incorrect authenticated identity: %#v", whoami)
	}
}
