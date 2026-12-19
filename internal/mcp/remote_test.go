package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/jobclient"
	"github.com/q32llc/spotci/internal/remoteauth"
)

type remoteTestTransport func(*http.Request) (*http.Response, error)

func (f remoteTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestRemoteDoctorPreservesIdentityAndRunnerParity(t *testing.T) {
	const base = "https://controller.example"
	const origin = "https://spotci.example"
	identity := remoteauth.Identity{Email: "reader@example.com", Role: "viewer", Scope: remoteauth.Scope}
	for _, provider := range []string{"gcp", "aws"} {
		t.Run(provider, func(t *testing.T) {
			const fleetJSON = `{"installation_id":123,"observed_at":"2026-12-19T01:00:00Z","health":"degraded","runner_parity":{"status":"unknown","attempted_at":"2026-12-19T01:00:00Z","current":{"vm_inventory":"unavailable","groups":[{"id":4,"inventory":"unavailable","durable_registrations":1}],"issues":[]},"last_complete":{"observed_at":"2026-12-19T00:58:00Z","physical_workers":3,"groups":[{"id":4,"github_registrations":3,"exact_matches":2}],"issue_count":1,"issues":[{"kind":"missing_registration","worker_id":"worker"}]},"last_complete_age_seconds":120}}`
			var fleet map[string]any
			if err := json.Unmarshal([]byte(fleetJSON), &fleet); err != nil {
				t.Fatal(err)
			}
			oldTransport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = oldTransport })
			http.DefaultTransport = remoteTestTransport(func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodGet || request.URL.String() != base+contract.FleetPath {
					t.Fatalf("unexpected controller request: %s %s", request.Method, request.URL)
				}
				if request.Header.Get(contract.ActorHeader) != identity.Email || request.Header.Get(contract.ScopeHeader) != identity.Scope {
					t.Fatal("remote identity not forwarded to controller")
				}
				if provider == "gcp" && request.Header.Get("X-SpotCI-Identity") != "gateway-token" {
					t.Fatal("missing GCP gateway identity")
				}
				if provider == "aws" && request.Header.Get("Authorization") != "signed-request" {
					t.Fatal("missing signed AWS gateway request")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(fleetJSON))}, nil
			})

			var api *jobclient.Client
			var err error
			if provider == "gcp" {
				api, err = jobclient.NewController(base, func(context.Context) (string, error) { return "gateway-token", nil })
			} else {
				api, err = jobclient.NewSigned(base, func(_ context.Context, r *http.Request) error {
					r.Header.Set("Authorization", "signed-request")
					return nil
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			handler := RemoteHandler(api, "installation-project", origin, origin)
			call := func(tool string) map[string]any {
				t.Helper()
				request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":{}}}`))
				rec := httptest.NewRecorder()
				handler(rec, request, identity)
				var result struct {
					Error  *RPCError `json:"error"`
					Result struct {
						IsError           bool           `json:"isError"`
						StructuredContent map[string]any `json:"structuredContent"`
					} `json:"result"`
				}
				if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Error != nil || result.Result.IsError {
					t.Fatalf("%s: %d %s", tool, rec.Code, rec.Body.String())
				}
				return result.Result.StructuredContent
			}
			doctor := call("doctor")
			whoami := call("whoami")
			if !reflect.DeepEqual(doctor["runner_parity"], fleet["runner_parity"]) {
				t.Fatalf("doctor modified or omitted runner parity: %#v", doctor["runner_parity"])
			}
			delete(doctor, "runner_parity")
			if _, present := whoami["runner_parity"]; present || !reflect.DeepEqual(doctor, whoami) {
				t.Fatalf("doctor identity differs from whoami: %#v, %#v", doctor, whoami)
			}
			if whoami["account"] != identity.Email || whoami["role"] != identity.Role ||
				whoami["project"] != "installation-project" || whoami["installation_id"] != float64(123) ||
				whoami["health"] != "degraded" || !reflect.DeepEqual(whoami["scopes"], []any{remoteauth.Scope}) {
				t.Fatalf("incorrect authenticated identity: %#v", whoami)
			}
			if !reflect.DeepEqual(call("fleet_summary")["runner_parity"], fleet["runner_parity"]) {
				t.Fatal("fleet_summary omitted runner parity")
			}
		})
	}
}

func TestParityToolSchemas(t *testing.T) {
	res := Dispatch(context.Background(), Request{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/list"}, nil)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	checked := 0
	for _, entry := range res.Result.(map[string]any)["tools"].([]any) {
		tool := entry.(map[string]any)
		name := tool["name"]
		if name != "doctor" && name != "fleet_summary" && name != "whoami" {
			continue
		}
		fields := tool["outputSchema"].(map[string]any)["properties"].(map[string]any)
		parity, present := fields["runner_parity"]
		if name == "whoami" {
			if present {
				t.Fatal("whoami advertises runner parity")
			}
		} else {
			if !present || !reflect.DeepEqual(parity, runnerParitySchema()) {
				t.Fatalf("%s has incorrect parity schema", name)
			}
		}
		checked++
	}
	if checked != 3 {
		t.Fatalf("missing tools, checked %d", checked)
	}
}
