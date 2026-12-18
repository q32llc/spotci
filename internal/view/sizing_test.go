package view

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/sizing"
)

func TestSizingEvidenceAndOperatorControls(t *testing.T) {
	cost := int64(2345)
	now := time.Now()
	sizingData := &contract.JobSizing{
		WorkloadKey: "workload", RequestedSize: "e2-small", ActualSize: "e2-small", MeasurementComplete: true, EstimatedCostMicros: &cost, ObservedAt: now, RateSource: "configured estimate",
		Decision:     &contract.SizingDecision{Rule: "cold_start", Reason: "Using the default size.", Size: contract.SizingSize{ID: "e2-small", VCPU: 2, MemoryMiB: 2048}},
		NextDecision: &contract.SizingDecision{Rule: "memory_growth", Reason: "Moved up after two memory failures.", Size: contract.SizingSize{ID: "e2-medium", VCPU: 2, MemoryMiB: 4096}, Evidence: sizing.Evidence{Samples: 6, CompleteSamples: 5, MemoryFailures: 2, Confidence: "high", MedianDuration: time.Minute}},
		Metrics:      &contract.WorkerMetrics{DurationMillis: 1000, CPUTimeMicros: 500000, PeakMemoryBytes: 1 << 20, MemoryLimitBytes: 2 << 20, VCPU: 2, Complete: true},
		Missing:      []string{"hourly rate"},
	}
	load := func(context.Context, int64) (contract.Job, error) {
		return contract.Job{ID: 42, Name: "Build", Status: "completed", Sizing: sizingData}, nil
	}
	read := func(_ context.Context, path string, _ url.Values) (map[string]any, error) {
		switch path {
		case "/v1/jobs/42/explain":
			return map[string]any{"observed_at": now.Format(time.RFC3339Nano), "message": "Completed", "job": map[string]any{"sizing": sizingMap(sizingData)}}, nil
		case "/v1/jobs/42/sizing":
			return sizingMap(sizingData), nil
		default:
			return nil, nil
		}
	}
	auth := func(r *http.Request) (string, error) { return r.Header.Get("Test-Account"), nil }
	access := OperatorAccess{Role: func(account string) string {
		if account == "operator" {
			return "operator"
		}
		return "viewer"
	}, Read: func(ctx context.Context, _ string, path string, q url.Values) (map[string]any, error) {
		return read(ctx, path, q)
	}, Write: func(context.Context, string, string, any) (map[string]any, error) {
		t.Fatal("viewer write reached controller")
		return nil, nil
	}}
	handler := NewOperatorOperations(load, read, auth, "project", "https://spotci.example", "", access)
	get := func(path, account string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Test-Account", account)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	for _, account := range []string{"operator", "viewer"} {
		w := get("/jobs/42", account)
		for _, expected := range []string{"Worker sizing", "Moved up after two memory failures.", "$0.002345", "Complete observations", "0.50 cores", "hourly rate", "Timeline"} {
			if w.Code != 200 || !strings.Contains(w.Body.String(), expected) {
				t.Fatalf("%s sizing page missing %s: %s", account, expected, w.Body.String())
			}
		}
		visible := strings.Contains(w.Body.String(), "Pin a size")
		if visible != (account == "operator") {
			t.Fatalf("unexpected sizing controls for %s", account)
		}
	}
	w := get("/v1/jobs/42/sizing", "viewer")
	var data contract.JobSizing
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil || data.NextDecision.Size.ID != "e2-medium" {
		t.Fatalf("sizing API mismatch: %d %s", w.Code, w.Body.String())
	}
	request := httptest.NewRequest("POST", contract.OperationPreviewPath, strings.NewReader(`{"kind":"pin_size","target":"42","size":"e2-medium"}`))
	request.Header.Set("Test-Account", "viewer")
	request.Header.Set("Origin", "https://spotci.example")
	request.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	if w.Code != 403 {
		t.Fatalf("viewer mutation status %d", w.Code)
	}
}
