package platform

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
	"github.com/q32llc/spotci/internal/jobclient"
	"github.com/q32llc/spotci/internal/mcp"
	"github.com/q32llc/spotci/internal/view"
)

type sizingReadTransport struct{ handler http.Handler }

func (tr sizingReadTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	tr.handler.ServeHTTP(recorder, request)
	return recorder.Result(), nil
}

func TestC4ClientSizingAPIIntegration(t *testing.T) {
	server, _, _, _, now := operationFixture()
	*now = time.Now().UTC()
	server.cfg.DefaultSize = "e2-standard-2"
	server.cfg.Region = "us-central1"
	server.cfg.SizePools = map[string]string{"e2-standard-2": "default", "e2-highcpu-2": "pool-small"}
	job := contract.Job{ID: 42, InstallationID: server.cfg.InstallationID, Repository: server.cfg.Repository, WorkflowID: 7, RunID: 8, Attempt: 1, SHA: "revision", Name: "build", Status: "completed", Conclusion: "success"}
	if err := server.store.Update(context.Background(), func(st *state, j jobs) error {
		st.ObservedAt = *now
		if _, err := server.chooseSizing(j, &job, *now); err != nil {
			return err
		}
		return j.Put(job)
	}); err != nil {
		t.Fatal(err)
	}
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	http.DefaultTransport = sizingReadTransport{server.Handler()}
	api, err := jobclient.NewController("https://controller.example", func(context.Context) (string, error) { return server.cfg.APISA, nil })
	if err != nil {
		t.Fatal(err)
	}
	operator := server.cfg.OperatorEmail
	operatorAPI := api.ForActor(operator, "spotci.read spotci.write")
	viewerAPI := api.ForActor("viewer@example", "spotci.read")
	role := func(account string) string {
		if account == operator {
			return "operator"
		}
		return "viewer"
	}
	principalAPI := func(account string) *jobclient.Client {
		if account == operator {
			return operatorAPI
		}
		return viewerAPI
	}
	console := view.NewOperatorOperations(api.Get, api.Read, func(r *http.Request) (string, error) { return r.Header.Get("Test-Account"), nil }, server.cfg.Project, "https://console.example", "", view.OperatorAccess{
		Role: role,
		Read: func(ctx context.Context, account, path string, q url.Values) (map[string]any, error) {
			return principalAPI(account).Read(ctx, path, q)
		},
		Write: func(ctx context.Context, account, path string, body any) (map[string]any, error) {
			return principalAPI(account).Write(ctx, path, body)
		},
	})
	consoleRequest := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Test-Account", operator)
		r.Header.Set("Origin", "https://console.example")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		console.ServeHTTP(w, r)
		return w
	}
	tool := func(client mcp.Reader, params string) mcp.Response {
		return mcp.Dispatch(context.Background(), mcp.Request{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call", Params: json.RawMessage(params)}, client)
	}
	structured := func(res mcp.Response) map[string]any {
		t.Helper()
		if res.Error != nil {
			t.Fatalf("MCP request failed %+v", res.Error)
		}
		result := res.Result.(map[string]any)
		if result["isError"] == true {
			t.Fatalf("MCP operation failed %+v", result)
		}
		return result["structuredContent"].(map[string]any)
	}
	before, err := operatorAPI.Read(context.Background(), "/v1/jobs/42/sizing", nil)
	if err != nil {
		t.Fatal(err)
	}
	if before["requested_size"] != "e2-standard-2" {
		t.Fatalf("unexpected default %+v", before)
	}
	pin := `{"name":"pin_size","arguments":{"target":"42","size":"e2-highcpu-2"}}`
	denied := tool(viewerAPI, pin)
	if denied.Error == nil && denied.Result.(map[string]any)["isError"] != true {
		t.Fatal("viewer sizing mutation accepted")
	}
	intent := structured(tool(operatorAPI, pin))
	body, _ := json.Marshal(contract.OperationCommit{IntentID: intent["id"].(string), Confirm: true, IdempotencyKey: "sizing-integration"})
	committed := consoleRequest("POST", contract.OperationCommitPath, string(body))
	if committed.Code != 200 {
		t.Fatalf("console commit: %d %s", committed.Code, committed.Body.String())
	}
	remote := structured(tool(operatorAPI, `{"name":"get_sizing","arguments":{"job_id":42}}`))
	response := consoleRequest("GET", "/v1/jobs/42/sizing", "")
	var browser contract.JobSizing
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &browser) != nil || browser.NextDecision == nil || browser.NextDecision.Size.ID != "e2-highcpu-2" || browser.RequestedSize != "e2-standard-2" {
		t.Fatalf("sizing API mismatch %d %s", response.Code, response.Body.String())
	}
	if remote["next_decision"].(map[string]any)["size"].(map[string]any)["id"] != browser.NextDecision.Size.ID {
		t.Fatal("MCP and console next decision differ")
	}
	page := consoleRequest("GET", "/jobs/42", "")
	if page.Code != 200 || !strings.Contains(page.Body.String(), "e2-highcpu-2") || !strings.Contains(page.Body.String(), "Worker sizing") {
		t.Fatalf("sizing page mismatch %d %s", page.Code, page.Body.String())
	}
}
