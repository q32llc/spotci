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

func TestCLIOperationPreviewAndConfirmation(t *testing.T) {
	t.Setenv("SPOTCI_ID_TOKEN", "test")
	t.Setenv("SPOTCI_URL", "https://spotci.example")
	prior := http.DefaultTransport
	defer func() { http.DefaultTransport = prior }()
	var path string
	var body map[string]any
	calls := 0
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		path = r.URL.Path
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer test" {
			t.Fatal("unauthenticated write")
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"intent","status":"previewed"}`))}, nil
	})
	var out bytes.Buffer
	if err := run([]string{"operations", "preview", "scale_pool", "default", "--limit", "2", "--duration-seconds", "60", "--json"}, &out, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if path != contract.OperationPreviewPath || body["kind"] != contract.ScalePool || body["limit"] != float64(2) {
		t.Fatal(body)
	}
	if err := run([]string{"operations", "commit", "intent", "--idempotency-key", "key"}, &out, strings.NewReader("")); err == nil || calls != 1 {
		t.Fatal("unconfirmed operation reached API")
	}
	if err := run([]string{"operations", "commit", "intent", "--idempotency-key", "key", "--confirm"}, &out, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if path != contract.OperationCommitPath || body["confirm"] != true || body["idempotency_key"] != "key" {
		t.Fatal(body)
	}
}
