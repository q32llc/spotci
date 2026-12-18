package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/q32llc/spotci/internal/jobclient"
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func serveMCP(in io.Reader, out io.Writer, api *jobclient.Client) error {
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 4096), 1<<20)
	enc := json.NewEncoder(out)
	for scan.Scan() {
		var req request
		if err := json.Unmarshal(scan.Bytes(), &req); err != nil {
			if err = enc.Encode(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "Parse error"}}); err != nil {
				return err
			}
			continue
		}
		if len(req.ID) == 0 {
			continue
		} // Protocol notifications are not answered.
		res := dispatch(req, api)
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
	return scan.Err()
}

func dispatch(req request, api *jobclient.Client) response {
	res := response{JSONRPC: "2.0", ID: req.ID}
	if req.JSONRPC != "2.0" || req.Method == "" {
		res.Error = &rpcError{-32600, "Invalid Request"}
		return res
	}
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &params)
		version := params.ProtocolVersion
		switch version {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		default:
			version = "2025-06-18"
		}
		res.Result = map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "spotci", "version": "0.1.0"}}
	case "ping":
		res.Result = map[string]any{}
	case "tools/list":
		res.Result = map[string]any{"tools": []any{map[string]any{
			"name": "explain_job", "description": "Look up an observed GitHub Actions job in the selected SpotCI installation.",
			"inputSchema":  map[string]any{"type": "object", "properties": map[string]any{"job_id": map[string]any{"type": "integer", "minimum": 1}}, "required": []string{"job_id"}, "additionalProperties": false},
			"outputSchema": map[string]any{"type": "object", "properties": map[string]any{"job": map[string]any{"type": "object"}, "console_url": map[string]any{"type": "string"}}, "required": []string{"job", "console_url"}},
			"annotations":  map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false},
		}}}
	case "tools/call":
		var params struct {
			Name      string `json:"name"`
			Arguments struct {
				ID int64 `json:"job_id"`
			} `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &params) != nil || params.Name != "explain_job" || params.Arguments.ID < 1 {
			res.Error = &rpcError{-32602, "Invalid job lookup arguments"}
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		job, err := api.Get(ctx, params.Arguments.ID)
		cancel()
		if err != nil {
			res.Result = map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": err.Error()}}}
			break
		}
		structured := map[string]any{"job": job, "console_url": api.Link(job.ID)}
		text, _ := json.Marshal(structured)
		res.Result = map[string]any{"structuredContent": structured, "content": []any{map[string]string{"type": "text", "text": fmt.Sprintf("%s", text)}}}
	default:
		res.Error = &rpcError{-32601, "Method not found"}
	}
	return res
}
