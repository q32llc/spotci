package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func cleanupApp(t *testing.T, handle func(*http.Request) (int, any)) *GitHubApp {
	t.Helper()
	return &GitHubApp{
		cfg: Config{Org: "team"}, token: "fixture", expires: time.Now().Add(time.Hour),
		http: &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
			status, body := handle(req)
			var text string
			if body != nil {
				encoded, err := json.Marshal(body)
				if err != nil {
					return nil, err
				}
				text = string(encoded)
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(text)), Header: http.Header{}}, nil
		})},
	}
}

func TestRunnerCleanupUsesRecordedIDAndRetriesBusy(t *testing.T) {
	statuses := []int{http.StatusUnprocessableEntity, http.StatusNoContent, http.StatusNotFound}
	var paths []string
	app := cleanupApp(t, func(req *http.Request) (int, any) {
		paths = append(paths, req.Method+" "+req.URL.Path)
		if req.Method != http.MethodDelete || req.URL.Path != "/orgs/team/actions/runners/7" {
			t.Fatal("recorded ID cleanup attempted a name lookup or another runner")
		}
		status := statuses[0]
		statuses = statuses[1:]
		return status, nil
	})
	ref := RunnerReference{ID: 7, Name: "same-name-as-unrelated-runner", GroupID: 42}
	var remote *httpError
	if err := app.Remove(context.Background(), ref); !errors.As(err, &remote) || remote.Status != http.StatusUnprocessableEntity {
		t.Fatalf("busy runner cleanup must remain retryable: %v", err)
	}
	if err := app.Remove(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if err := app.Remove(context.Background(), ref); err != nil {
		t.Fatalf("missing runner should already be cleaned: %v", err)
	}
	if len(paths) != 3 || len(statuses) != 0 {
		t.Fatalf("unexpected cleanup calls: %v", paths)
	}
}

func TestAmbiguousRunnerCleanupUsesCompleteIntendedGroup(t *testing.T) {
	groupPath := "/orgs/team/actions/runner-groups/42/runners"
	var calls []string
	app := cleanupApp(t, func(req *http.Request) (int, any) {
		calls = append(calls, req.Method+" "+req.URL.Path+"?"+req.URL.RawQuery)
		if req.Method == http.MethodDelete {
			if req.URL.Path != "/orgs/team/actions/runners/200" || len(calls) != 3 {
				t.Fatal("deleted the wrong runner or before completing pagination")
			}
			return http.StatusNoContent, nil
		}
		if req.URL.Path != groupPath || req.URL.Query().Get("per_page") != "100" {
			t.Fatal("registration lookup escaped intended group")
		}
		if req.URL.Query().Get("page") == "1" {
			var runners []map[string]any
			for i := 1; i <= 100; i++ {
				runners = append(runners, map[string]any{"id": i, "name": fmt.Sprintf("other-%d", i)})
			}
			return http.StatusOK, map[string]any{"total_count": 101, "runners": runners}
		}
		if req.URL.Query().Get("page") != "2" {
			t.Fatal("unexpected runner-group page")
		}
		return http.StatusOK, map[string]any{"total_count": 101, "runners": []map[string]any{{"id": 200, "name": "expected"}}}
	})
	if err := app.Remove(context.Background(), RunnerReference{Name: "expected", GroupID: 42}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 {
		t.Fatalf("unexpected calls %v", calls)
	}
}

func TestAmbiguousRunnerCleanupFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		body any
	}{
		{"duplicate exact names", map[string]any{"total_count": 2, "runners": []map[string]any{{"id": 7, "name": "expected"}, {"id": 8, "name": "expected"}}}},
		{"incomplete listing", map[string]any{"total_count": 2, "runners": []map[string]any{{"id": 7, "name": "expected"}}}},
		{"missing count", map[string]any{"runners": []map[string]any{{"id": 7, "name": "expected"}}}},
		{"duplicate identity", map[string]any{"total_count": 2, "runners": []map[string]any{{"id": 7, "name": "expected"}, {"id": 7, "name": "other"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := cleanupApp(t, func(req *http.Request) (int, any) {
				if req.Method != http.MethodGet {
					t.Fatal("ambiguous registration caused deletion")
				}
				return http.StatusOK, tc.body
			})
			if err := app.Remove(context.Background(), RunnerReference{Name: "expected", GroupID: 42}); err == nil {
				t.Fatal("incomplete or ambiguous listing was accepted")
			}
		})
	}
	app := cleanupApp(t, func(*http.Request) (int, any) {
		t.Fatal("missing group should not query or delete any runners")
		return 0, nil
	})
	if err := app.Remove(context.Background(), RunnerReference{Name: "expected"}); err == nil {
		t.Fatal("ambiguous reference without group accepted")
	}
}

func TestAmbiguousRunnerCleanupConfirmsAbsence(t *testing.T) {
	app := cleanupApp(t, func(req *http.Request) (int, any) {
		if req.Method != http.MethodGet {
			t.Fatal("unrelated runner deleted")
		}
		return http.StatusOK, map[string]any{"total_count": 1, "runners": []map[string]any{{"id": 7, "name": "expected-other"}}}
	})
	if err := app.Remove(context.Background(), RunnerReference{Name: "expected", GroupID: 42}); err != nil {
		t.Fatal(err)
	}
}
