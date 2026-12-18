package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/q32llc/spotci/internal/contract"
)

type operationReader struct {
	testReader
	path  string
	body  map[string]any
	calls int
}

func (r *operationReader) Write(_ context.Context, path string, body any) (map[string]any, error) {
	r.path = path
	r.body = body.(map[string]any)
	r.calls++
	return map[string]any{"id": "intent", "status": "previewed"}, nil
}

func TestOperationToolCatalogAndConfirmation(t *testing.T) {
	api := &operationReader{}
	for _, kind := range contract.OperationKinds {
		if _, ok := findOperation(kind); !ok {
			t.Fatalf("missing operation tool: %s", kind)
		}
	}
	call := func(params string) Response {
		req := Request{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call", Params: json.RawMessage(params)}
		if !RequiresWriteScope(req) {
			t.Fatal("write scope not required")
		}
		return Dispatch(context.Background(), req, api)
	}
	res := call(`{"name":"scale_pool","arguments":{"target":"default","limit":2,"duration_seconds":60}}`)
	if res.Error != nil || api.path != contract.OperationPreviewPath || api.body["kind"] != contract.ScalePool || api.body["limit"] != int64(2) {
		t.Fatalf("preview failed: %+v %+v", res, api)
	}
	if res = call(`{"name":"commit_operation","arguments":{"intent_id":"intent","idempotency_key":"retry-key","confirm":false}}`); res.Error == nil || api.calls != 1 {
		t.Fatal("unconfirmed commit reached API")
	}
	if res = call(`{"name":"commit_operation","arguments":{"intent_id":"intent","idempotency_key":"retry-key","confirm":true}}`); res.Error != nil || api.path != contract.OperationCommitPath || api.body["idempotency_key"] != "retry-key" {
		t.Fatalf("confirmed commit failed: %+v", res)
	}
	if RequiresWriteScope(Request{Method: "tools/call", Params: json.RawMessage(`{"name":"get_operation"}`)}) {
		t.Fatal("operation lookup requires write")
	}
}
