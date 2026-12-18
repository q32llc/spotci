package mcp

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/q32llc/spotci/internal/contract"
)

type sizingReader struct{ operationReader }

func (r *sizingReader) Read(_ context.Context, path string, _ url.Values) (map[string]any, error) {
	r.path = path
	return map[string]any{"requested_size": "e2-small", "next_decision": map[string]any{"size": map[string]any{"id": "e2-medium"}}}, nil
}
func TestSizingMCPReadAndWrite(t *testing.T) {
	api := &sizingReader{}
	call := func(params string) (Response, bool) {
		req := Request{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call", Params: json.RawMessage(params)}
		return Dispatch(context.Background(), req, api), RequiresWriteScope(req)
	}
	if res, write := call(`{"name":"get_sizing","arguments":{"job_id":42}}`); res.Error != nil || write || api.path != "/v1/jobs/42/sizing" {
		t.Fatalf("read: %+v %s", res, api.path)
	}
	if res, write := call(`{"name":"pin_size","arguments":{"target":"42","size":"e2-medium"}}`); res.Error != nil || !write || api.path != contract.OperationPreviewPath || api.body["size"] != "e2-medium" {
		t.Fatalf("pin: %+v", res)
	}
	if res, _ := call(`{"name":"pin_size","arguments":{"target":"42"}}`); res.Error == nil {
		t.Fatal("missing size accepted")
	}
	for _, kind := range []string{contract.UndoSize, contract.AutoSize} {
		raw, _ := json.Marshal(map[string]any{"name": kind, "arguments": map[string]string{"target": "42"}})
		if res, write := call(string(raw)); res.Error != nil || !write || api.body["kind"] != kind {
			t.Fatalf("preview %s: %+v", kind, res)
		}
	}
}
