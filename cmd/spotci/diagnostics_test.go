package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/q32llc/spotci/internal/diagnostics"
	"github.com/q32llc/spotci/internal/jobclient"
)

func TestDiagnosticAPIExactInstallationIdentity(t *testing.T) {
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	reads := 0
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/v1/whoami":
			body = `{"installation_id":9007199254740993,"project":"test-project"}`
		case "/v1/jobs/12":
			reads++
			body = `{"id":12}`
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	api, err := jobclient.New("https://spotci.example", func(context.Context) (string, error) { return "test", nil })
	if err != nil {
		t.Fatal(err)
	}
	scope := diagnostics.Scope{Project: "test-project", InstallationID: 9007199254740993, Pool: "spotci-workers", JobID: 12}
	job, err := (diagnosticAPI{api}).ReadJob(context.Background(), scope)
	if err != nil || job.ID != 12 {
		t.Fatalf("job=%+v err=%v", job, err)
	}
	scope.InstallationID--
	if _, err := (diagnosticAPI{api}).ReadJob(context.Background(), scope); err == nil || reads != 1 {
		t.Fatalf("mismatched scope admitted, reads=%d err=%v", reads, err)
	}
}
