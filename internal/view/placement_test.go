package view

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

func TestRegionalPlacementViewShowsActualAndAllowedLocation(t *testing.T) {
	load := func(context.Context, int64) (contract.Job, error) {
		return contract.Job{ID: 42, Name: "build", Status: "completed", Placement: &contract.JobPlacement{RequestedLocation: "region-b", ActualLocation: "region-b", Rule: "regional_failover", Reason: "region-a at capacity", AllowedLocations: []string{"region-a", "region-b"}, Generation: 2, ObservedAt: time.Now()}}, nil
	}
	read := func(_ context.Context, path string, _ url.Values) (map[string]any, error) {
		if path == "/v1/fleet" {
			return map[string]any{"health": "healthy", "observed_at": time.Now().Format(time.RFC3339), "pool": map[string]any{"id": "default", "locations": []any{map[string]any{"location": "region-a", "worker_count": 1, "limit": 1, "available": true}, map[string]any{"location": "region-b", "worker_count": 1, "limit": 1, "available": true}}}}, nil
		}
		return nil, nil
	}
	handler := NewOperations(load, read, func(*http.Request) (string, error) { return "viewer", nil }, "project", "")
	for path, expected := range map[string][]string{"/jobs/42": {"Regional placement", "region-a at capacity", "region-b", "Allocation generation", "Timeline"}, "/": {"Locations", "region-a", "region-b", "Recent jobs"}} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest("GET", path, nil))
		for _, text := range expected {
			if response.Code != 200 || !strings.Contains(response.Body.String(), text) {
				t.Fatalf("%s: missing %s in %d %s", path, text, response.Code, response.Body.String())
			}
		}
	}
}
