package platform

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type registrationRequest struct {
	Name       string   `json:"name"`
	Group      int64    `json:"runner_group_id"`
	Labels     []string `json:"labels"`
	WorkFolder string   `json:"work_folder"`
}

func assertRegistrationRequest(t *testing.T, req *http.Request, expected registrationRequest) {
	t.Helper()
	if req.Method != http.MethodPost || req.URL.Path != "/orgs/team/actions/runners/generate-jitconfig" || req.Header.Get("Authorization") != "Bearer fixture" {
		t.Fatalf("unexpected registration request: %s %s", req.Method, req.URL)
	}
	var body registrationRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(body, expected) {
		t.Fatalf("registration payload = %+v; want %+v", body, expected)
	}
}

func jitResponse(id int64, name, jit string) map[string]any {
	return map[string]any{"runner": map[string]any{"id": id, "name": name}, "encoded_jit_config": jit}
}

func TestGitHubAppVMRegistrationPayloads(t *testing.T) {
	ctx := context.Background()
	base := []string{"self-hosted", "Linux", "X64", "spotci"}
	for _, test := range []struct {
		name, location, label string
		labels                []string
	}{
		{name: "default", labels: base},
		{name: "primary", location: "us-central1", labels: append(append([]string{}, base...), "spotci-region-us-central1", "spotci-region-primary")},
		{name: "secondary", location: "us-east1", labels: append(append([]string{}, base...), "spotci-region-us-east1", "spotci-region-secondary")},
		{name: "other", location: "us-west1", labels: append(append([]string{}, base...), "spotci-region-us-west1")},
		{name: "route", location: "us-east1", label: "spotci-container-review-101-2", labels: append(append([]string{}, base...), "spotci-region-us-east1", "spotci-region-secondary", "spotci-container-review-101-2")},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := cleanupApp(t, func(req *http.Request) (int, any) {
				assertRegistrationRequest(t, req, registrationRequest{Name: "expected", Group: 7, Labels: test.labels, WorkFolder: "_work"})
				return http.StatusCreated, jitResponse(123, "expected", "fixture-jit")
			})
			app.cfg.RunnerGroupID, app.cfg.Region, app.cfg.SecondaryRegion = 7, "us-central1", "us-east1"
			var got Registration
			var err error
			if test.label != "" {
				got, err = app.RegisterVMRoute(ctx, "expected", test.label, test.location)
			} else if test.location != "" {
				got, err = app.RegisterInLocation(ctx, "expected", test.location)
			} else {
				got, err = app.Register(ctx, "expected")
			}
			if err != nil || got != (Registration{ID: 123, Name: "expected", JIT: "fixture-jit"}) {
				t.Fatalf("invalid registration %+v: %v", got, err)
			}
		})
	}
	app := cleanupApp(t, func(req *http.Request) (int, any) {
		t.Fatal("invalid route sent registration HTTP request")
		return 0, nil
	})
	if got, err := app.RegisterVMRoute(ctx, "expected", "outside", ""); err == nil || got != (Registration{}) {
		t.Fatalf("invalid route registration accepted: %+v %v", got, err)
	}
}

func TestGitHubAppRejectsInvalidJITRegistrationResponse(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   any
	}{
		{"zero ID", 201, jitResponse(0, "expected", "fixture")},
		{"negative ID", 201, jitResponse(-1, "expected", "fixture")},
		{"wrong name", 201, jitResponse(7, "other", "fixture")},
		{"missing JIT", 201, jitResponse(7, "expected", "")},
		{"forbidden", 403, nil},
		{"transient", 502, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := cleanupApp(t, func(*http.Request) (int, any) { return test.status, test.body })
			got, err := app.Register(context.Background(), "expected")
			if err == nil || got != (Registration{}) {
				t.Fatalf("invalid JIT response accepted: %+v %v", got, err)
			}
			if test.status >= 400 {
				var remote *httpError
				if !errors.As(err, &remote) || remote.Status != test.status {
					t.Fatalf("API failure lost status: %v", err)
				}
			}
		})
	}
}

func TestGitHubAppContainerRegistrationPayloadAfterVerification(t *testing.T) {
	s, _, _, route := containerFixture(t)
	cfg := s.cfg
	job := contract.Job{ID: 1, RunID: 101, Attempt: 1, Repository: cfg.Repository, SHA: route.Approval.Variant, Name: "unit"}
	job.Labels = []string{routeLabel(route, job)}
	calls := 0
	app := cleanupApp(t, func(req *http.Request) (int, any) {
		calls++
		switch req.URL.Path {
		case "/orgs/team/actions/runner-groups/8":
			return 200, map[string]any{"id": 8, "visibility": "selected", "allows_public_repositories": false, "restricted_to_workflows": true, "selected_workflows": []string{route.WorkflowRef}}
		case "/orgs/team/actions/runner-groups/8/repositories":
			return 200, map[string]any{"total_count": 1, "repositories": []map[string]any{{"full_name": cfg.Repository, "private": true}}}
		case "/repos/team/private/actions/runs/101":
			return 200, map[string]any{"id": 101, "run_attempt": 1, "head_sha": route.Approval.Variant, "path": route.Approval.Workflow + "@main", "event": "push", "head_repository": map[string]any{"full_name": cfg.Repository, "private": true}, "referenced_workflows": []map[string]any{{"path": route.WorkflowRef, "sha": strings.Repeat("c", 40)}}}
		case "/orgs/team/actions/runners/generate-jitconfig":
			if calls != 4 {
				t.Fatal("registration happened without preceding verification")
			}
			assertRegistrationRequest(t, req, registrationRequest{Name: "container", Group: 8, Labels: []string{"self-hosted", "Linux", "X64", routeLabel(route, job), "spotci-region-" + cfg.Region, "spotci-region-primary"}, WorkFolder: "_work"})
			return 201, jitResponse(9, "container", "fixture-jit")
		default:
			t.Fatalf("unexpected route %s", req.URL.Path)
			return 500, nil
		}
	})
	app.cfg = cfg
	got, err := app.RegisterContainer(context.Background(), "container", job, route, cfg.Containers)
	if err != nil || got.ID != 9 || calls != 4 {
		t.Fatalf("container registration %+v calls=%d: %v", got, calls, err)
	}
	job.Attempt = 2
	calls = 0
	if _, err := app.RegisterContainer(context.Background(), "container", job, route, cfg.Containers); err == nil || calls != 3 {
		t.Fatalf("unverified container attempt reached registration, calls=%d error=%v", calls, err)
	}
}

func TestGitHubAppJobReadIdentityAndFailure(t *testing.T) {
	status := http.StatusOK
	app := cleanupApp(t, func(req *http.Request) (int, any) {
		if req.Method != http.MethodGet || req.URL.Path != "/repos/team/private/actions/jobs/101" || req.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatalf("wrong job read %s %s", req.Method, req.URL)
		}
		return status, map[string]any{"id": 101, "run_id": 42, "run_attempt": 3, "head_sha": "abc", "head_branch": "main", "name": "test", "workflow_name": "Your workflow", "status": "completed", "conclusion": "success", "runner_id": 7, "runner_name": "expected", "labels": []string{"self-hosted", "spotci"}, "started_at": "2026-12-17T10:12:30Z", "completed_at": "2026-12-17T10:15:10Z"}
	})
	app.cfg.Repository, app.cfg.InstallationID = "team/private", 123
	got, err := app.Job(context.Background(), 101)
	if err != nil || got.ID != 101 || got.RunID != 42 || got.Attempt != 3 || got.Repository != "team/private" || got.InstallationID != 123 || got.RunnerID != 7 || got.RunnerName != "expected" || got.Status != "completed" || got.Conclusion != "success" || len(got.Events) != 2 || got.Events[0].Kind != "running" || got.Events[1].Kind != "finished" {
		t.Fatalf("incorrect GitHub job: %+v %v", got, err)
	}
	for _, statusCode := range []int{403, 429, 502} {
		status = statusCode
		job, err := app.Job(context.Background(), 101)
		var remote *httpError
		if job.ID != 0 || !errors.As(err, &remote) || remote.Status != statusCode {
			t.Fatalf("failed job read produced identity or lost error: %+v %v", job, err)
		}
	}
}

func TestGitHubAppFindRunnerIdentity(t *testing.T) {
	calls := 0
	status := 200
	app := cleanupApp(t, func(req *http.Request) (int, any) {
		calls++
		if req.Method != http.MethodGet || req.URL.Path != "/orgs/team/actions/runner-groups/42/runners" {
			t.Fatalf("runner lookup escaped group: %s %s", req.Method, req.URL)
		}
		return status, map[string]any{"total_count": 2, "runners": []map[string]any{{"id": 7, "name": "expected"}, {"id": 8, "name": "EXPECTED"}}}
	})
	ctx := context.Background()
	if id, err := app.FindRunner(ctx, RunnerReference{ID: 7, Name: "expected", GroupID: 42}); id != 7 || err != nil || calls != 0 {
		t.Fatalf("recorded ID lookup %d %v (%d calls)", id, err, calls)
	}
	if id, err := app.FindRunner(ctx, RunnerReference{Name: "expected", GroupID: 42}); id != 7 || err != nil || calls != 1 {
		t.Fatalf("exact group lookup %d %v (%d calls)", id, err, calls)
	}
	if id, err := app.FindRunner(ctx, RunnerReference{Name: "missing", GroupID: 42}); id != 0 || err != nil || calls != 2 {
		t.Fatalf("missing group runner lookup %d %v", id, err)
	}
	status = 403
	if id, err := app.FindRunner(ctx, RunnerReference{Name: "expected", GroupID: 42}); id != 0 || err == nil || calls != 3 {
		t.Fatalf("permission failure falsely resolved identity %d %v", id, err)
	}
}

func TestGitHubAppAccessTokenScopes(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	app := cleanupApp(t, func(req *http.Request) (int, any) {
		calls++
		if req.Method != http.MethodPost || req.URL.Path != "/app/installations/123/access_tokens" || len(strings.Split(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), ".")) != 3 {
			t.Fatalf("unexpected token request %s", req.URL)
		}
		var body struct {
			Permissions  map[string]string `json:"permissions"`
			Repositories []string          `json:"repositories"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		permissions := map[string]string{"organization_self_hosted_runners": "write", "actions": "read"}
		if calls == 2 {
			permissions = map[string]string{"actions": "write"}
			if !reflect.DeepEqual(body.Repositories, []string{"private"}) {
				t.Fatalf("write token escaped repository scope: %v", body.Repositories)
			}
		} else if len(body.Repositories) != 0 {
			t.Fatalf("unexpected read token repository list: %v", body.Repositories)
		}
		if !reflect.DeepEqual(body.Permissions, permissions) {
			t.Fatalf("incorrect token scopes %v", body.Permissions)
		}
		return 201, map[string]any{"token": fmt.Sprintf("fixture-%d", calls), "expires_at": time.Now().Add(time.Hour)}
	})
	app.cfg.Repository, app.cfg.InstallationID, app.cfg.AppID = "team/private", 123, "456"
	app.key, app.token, app.expires = key, "", time.Time{}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if token, err := app.access(ctx); err != nil || token != "fixture-1" {
			t.Fatalf("read token cache mismatch %v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if token, err := app.actionsWrite(ctx); err != nil || token != "fixture-2" {
			t.Fatalf("write token cache mismatch %v", err)
		}
	}
	if calls != 2 {
		t.Fatalf("read and write token requests weren't separately cached: %d", calls)
	}
}
