package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/q32llc/spotci/internal/contract"
)

type Writer interface {
	Write(context.Context, string, any) (map[string]any, error)
}

type operationTool struct {
	name, description string
	fields            map[string]string
}

var operationTools = []operationTool{
	{contract.ScalePool, "Preview a temporary pool capacity limit increase and affected jobs.", map[string]string{"target": "string", "limit": "integer", "duration_seconds": "integer"}},
	{contract.PausePool, "Preview pausing new work in a pool.", map[string]string{"target": "string"}},
	{contract.ResumePool, "Preview resuming new work in a pool.", map[string]string{"target": "string"}},
	{contract.DrainRunner, "Preview draining a worker generation after its current assignment finishes.", map[string]string{"target": "string", "generation": "integer"}},
	{contract.StopSlot, "Preview stopping a single container slot generation without stopping sibling slots.", map[string]string{"target": "string", "generation": "integer"}},
	{contract.CancelRun, "Preview canceling the entire GitHub workflow run, including sibling jobs.", map[string]string{"target": "string"}},
	{contract.PinSize, "Preview pinning a future workload size using an observed job ID. Running jobs keep their existing worker.", map[string]string{"target": "string", "size": "string"}},
	{contract.UndoSize, "Preview undoing the most recent workload sizing change using an observed job ID.", map[string]string{"target": "string"}},
	{contract.AutoSize, "Preview restoring automatic sizing for the workload identified by an observed job ID.", map[string]string{"target": "string"}},
	{"commit_operation", "Commit a reviewed intent only after explicit user confirmation; reuse the same idempotency key for retries.", map[string]string{"intent_id": "string", "idempotency_key": "string", "confirm": "boolean"}},
}

func RequiresWriteScope(req Request) bool {
	if req.Method != "tools/call" {
		return false
	}
	var params struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(req.Params, &params) != nil {
		return false
	}
	_, ok := findOperation(params.Name)
	return ok
}

func findOperation(name string) (operationTool, bool) {
	for _, t := range operationTools {
		if t.name == name {
			return t, true
		}
	}
	return operationTool{}, false
}
func operationDefinitions() []any {
	result := []any{}
	for _, tool := range operationTools {
		properties := map[string]any{}
		required := []string{}
		for _, field := range []string{"target", "size", "limit", "duration_seconds", "generation", "intent_id", "idempotency_key", "confirm"} {
			kind, ok := tool.fields[field]
			if !ok {
				continue
			}
			property := schema(kind)
			switch kind {
			case "integer":
				property["minimum"] = 1
			case "string":
				property["minLength"] = 1
			case "boolean":
				property["const"] = true
			}
			properties[field] = property
			required = append(required, field)
		}
		result = append(result, map[string]any{
			"name": tool.name, "description": tool.description,
			"inputSchema":  map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false},
			"outputSchema": map[string]any{"type": "object", "properties": operationSchema()},
			"annotations":  map[string]bool{"readOnlyHint": false, "destructiveHint": tool.name == "commit_operation", "idempotentHint": tool.name == "commit_operation", "openWorldHint": false},
		})
	}
	return result
}

func operationSchema() map[string]any {
	fields := map[string]any{}
	for _, name := range []string{"id", "kind", "target", "actor", "status", "created_at", "expires_at", "updated_at", "message", "project", "scale_expires_at"} {
		fields[name] = schema("string")
	}
	for _, name := range []string{"limit", "duration_seconds", "generation", "installation_id", "version"} {
		fields[name] = schema("integer")
	}
	fields["affected_jobs"] = arrayOf("integer")
	fields["recovery_attribution"] = recoveryAttributionSchema()
	fields["size"] = schema("string")
	fields["sizing_decision"] = sizingDecisionSchema()
	return fields
}

func callOperation(ctx context.Context, api Reader, tool operationTool, args map[string]json.RawMessage) (map[string]any, bool, error) {
	body := map[string]any{}
	for name, raw := range args {
		kind, ok := tool.fields[name]
		if !ok {
			return nil, true, fmt.Errorf("unknown argument %s", name)
		}
		switch kind {
		case "string":
			var v string
			if json.Unmarshal(raw, &v) != nil || v == "" || len(v) > 256 {
				return nil, true, fmt.Errorf("%s must be a nonempty string", name)
			}
			body[name] = v
		case "integer":
			var v int64
			if json.Unmarshal(raw, &v) != nil || v < 1 {
				return nil, true, fmt.Errorf("%s must be a positive integer", name)
			}
			body[name] = v
		case "boolean":
			var v bool
			if json.Unmarshal(raw, &v) != nil || !v {
				return nil, true, errors.New("explicit confirmation is required")
			}
			body[name] = v
		}
	}
	for name := range tool.fields {
		if _, ok := body[name]; !ok {
			return nil, true, fmt.Errorf("%s is required", name)
		}
	}
	writer, ok := api.(Writer)
	if !ok {
		return nil, false, errors.New("write access is unavailable")
	}
	path := contract.OperationPreviewPath
	if tool.name == "commit_operation" {
		path = contract.OperationCommitPath
	} else {
		body["kind"] = tool.name
	}
	value, err := writer.Write(ctx, path, body)
	return value, false, err
}
