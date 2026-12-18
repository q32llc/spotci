package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"testing"
)

type testReader struct{ paths []string }

func (r *testReader) Link(int64) string { return "https://spotci.example/jobs/42" }
func (r *testReader) Read(_ context.Context, path string, q url.Values) (map[string]any, error) {
	r.paths = append(r.paths, path)
	switch path {
	case "/v1/fleet":
		return map[string]any{"oldest_waiting": map[string]any{"id": json.Number("42")}}, nil
	case "/v1/jobs/42/explain":
		return map[string]any{"job": map[string]any{"id": 42}, "reason": "pool_limit"}, nil
	case "/v1/jobs":
		if q.Get("cursor") != "page2" || q.Get("repository") != "acme/repo" {
			return nil, errors.New("wrong query")
		}
		return map[string]any{"jobs": []any{}}, nil
	}
	return nil, errors.New("unexpected read")
}
func TestReadTools(t *testing.T) {
	api := &testReader{}
	call := func(params string) Response {
		return Dispatch(context.Background(), Request{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call", Params: json.RawMessage(params)}, api)
	}
	res := call(`{"name":"explain_job"}`)
	if res.Error != nil || len(api.paths) != 2 || api.paths[1] != "/v1/jobs/42/explain" {
		t.Fatalf("%+v %v", res, api.paths)
	}
	res = call(`{"name":"list_jobs","arguments":{"repository":"acme/repo","cursor":"page2"}}`)
	if res.Error != nil || res.Result.(map[string]any)["isError"] == true {
		t.Fatalf("%+v", res)
	}
	for _, params := range []string{`{"name":"get_timeline","arguments":{"job_id":-1}}`, `{"name":"list_jobs","arguments":{"token":"secret"}}`, `{"name":"scale_pool","arguments":{"pool_id":"default"}}`} {
		if res = call(params); res.Error == nil {
			t.Fatalf("invalid tool call accepted: %s", params)
		}
	}
}
