package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/q32llc/spotci/internal/contract"
)

func TestCLISizingReadAndPin(t *testing.T) {
	t.Setenv("SPOTCI_ID_TOKEN", "test")
	t.Setenv("SPOTCI_URL", "https://spotci.example")
	prior := http.DefaultTransport
	defer func() { http.DefaultTransport = prior }()
	var path string
	var body map[string]any
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		if r.Method == "POST" {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"requested_size":"e2-small","actual_size":"e2-small","estimated_cost_micros":2345,"measurement_complete":false,"missing":["CPU observation"]}`))}, nil
	})
	var out bytes.Buffer
	if err := run([]string{"jobs", "sizing", "42"}, &out, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if path != "/v1/jobs/42/sizing" || !strings.Contains(out.String(), "$0.002345") || !strings.Contains(out.String(), "CPU observation") {
		t.Fatalf("unexpected sizing output %s %s", path, out.String())
	}
	if err := run([]string{"operations", "preview", "pin_size", "42", "--size", "e2-medium"}, &out, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if path != contract.OperationPreviewPath || body["kind"] != contract.PinSize || body["size"] != "e2-medium" {
		t.Fatalf("unexpected pin %s %v", path, body)
	}
}
