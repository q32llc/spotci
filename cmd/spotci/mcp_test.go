package main

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestJSONAndMCPJobLookup(t *testing.T) {
	prior := http.DefaultTransport
	defer func() { http.DefaultTransport = prior }()
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if (r.URL.Path != "/v1/jobs/12" && r.URL.Path != "/v1/jobs/12/explain") || r.Header.Get("Authorization") != "Bearer test" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":12,"name":"smoke","status":"completed","conclusion":"success"}`))}, nil
	})

	t.Setenv("SPOTCI_ID_TOKEN", "test")
	t.Setenv("SPOTCI_URL", "https://spotci.example")
	var out bytes.Buffer
	if err := run([]string{"jobs", "get", "12", "--json"}, &out, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"id":12`) {
		t.Fatal(out.String())
	}
	out.Reset()
	input := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\"}}\n" +
		"{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n" +
		"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}\n" +
		"{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"tools/call\",\"params\":{\"name\":\"explain_job\",\"arguments\":{\"job_id\":12}}}\n")
	if err := run([]string{"mcp", "serve", "--stdio"}, &out, input); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(out.String(), "\n"); lines != 3 {
		t.Fatalf("expected 3 replies; got %d", lines)
	}
	for _, s := range []string{`"readOnlyHint":true`, `"structuredContent"`, `"id":12`, `"conclusion":"success"`} {
		if !strings.Contains(out.String(), s) {
			t.Fatalf("missing %s: %s", s, out.String())
		}
	}
}
