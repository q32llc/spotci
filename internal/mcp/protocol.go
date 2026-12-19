// Package mcp implements the transport-neutral SpotCI read tool contract.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/q32llc/spotci/internal/contract"
	"net/url"
	"strconv"
	"time"
)

type Reader interface {
	Read(context.Context, string, url.Values) (map[string]any, error)
	Link(int64) string
}

type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type tool struct {
	name, description, path, id string
	filters                     []string
}

var catalog = []tool{
	{"whoami", "Report the authenticated identity and installation.", "/v1/whoami", "", nil},
	{"doctor", "Check access, observation freshness and runner inventory parity.", "/v1/doctor", "", nil},
	{"fleet_summary", "Current work, oldest waiting job, pool limits, runner inventory parity and recent outcomes.", "/v1/fleet", "", nil},
	{"list_jobs", "List jobs with stable cursor pagination.", "/v1/jobs", "", []string{"repository", "run_id", "attempt", "status", "pool", "limit", "cursor"}},
	{"explain_job", "Explain the observed state and constraints of a GitHub job. Omit job_id to diagnose the oldest waiting job.", "/v1/jobs/", "job_id", nil},
	{"get_timeline", "Retrieve lifecycle observations, executor choice and available resource/cost evidence for a GitHub job.", "/v1/jobs/", "job_id", nil},
	{"get_sizing", "Inspect selected and actual worker sizes, observations, estimated cost and the next workload decision.", "/v1/jobs/", "job_id", nil},
	{"list_runners", "List observed workers.", "/v1/runners", "", []string{"limit", "cursor"}},
	{"get_runner", "Retrieve an observed worker.", "/v1/runners/", "runner_id", nil},
	{"list_pools", "List capacity pools.", "/v1/pools", "", nil},
	{"get_pool", "Retrieve capacity constraints for a pool.", "/v1/pools/", "pool_id", nil},
	{"get_operation", "Track an operation and its observed outcome.", contract.OperationsPath, "operation_id", nil},
	{"list_audit_events", "List recorded operator actions and outcomes.", contract.AuditPath, "", []string{"limit", "cursor", "operation_id", "since", "until"}},
}

func schema(kind string) map[string]any { return map[string]any{"type": kind} }
func arrayOf(kind string) map[string]any {
	return map[string]any{"type": "array", "items": schema(kind)}
}

func jobSchema() map[string]any {
	fields := map[string]any{}
	for _, key := range []string{"id", "run_id", "installation_id", "attempt", "runner_id", "generation", "wait_seconds"} {
		fields[key] = schema("integer")
	}
	for _, key := range []string{"name", "repository", "status", "conclusion", "outcome", "sha", "ref", "github_url", "runner_name", "instance_id", "pool", "queued_at", "started_at", "finished_at", "observed_at", "console_url"} {
		fields[key] = schema("string")
	}
	fields["events"] = arrayOf("object")
	fields["cancel_requested"] = schema("boolean")
	fields["sizing"] = sizingSchema()
	fields["placement"] = placementSchema()
	execution := map[string]any{}
	for _, key := range []string{"mode", "reason", "route_label", "slot_id", "host_id", "outcome", "cost_assumption"} {
		execution[key] = schema("string")
	}
	for _, key := range []string{"generation", "cpu_limit_millis", "memory_limit_mib", "cpu_time_millis", "peak_memory_mib", "duration_millis", "estimated_cost_micros"} {
		execution[key] = schema("integer")
	}
	execution["measurements_complete"] = schema("boolean")
	fields["execution"] = objectSchema(execution)
	fields["recovery"] = map[string]any{"type": "object", "properties": map[string]any{"status": schema("string"), "message": schema("string"), "observed_at": schema("string"), "retry_attempt": schema("integer"), "rerun_job_ids": arrayOf("integer"), "attribution": recoveryAttributionSchema()}}
	return map[string]any{"type": "object", "properties": fields}
}

func recoveryAttributionSchema() map[string]any {
	return objectSchema(map[string]any{
		"status": schema("string"), "attempt_job_ids": arrayOf("integer"),
		"executed_job_ids": arrayOf("integer"), "carried_forward_job_ids": arrayOf("integer"),
		"unresolved_job_ids": arrayOf("integer"),
	})
}

func outputSchema(name string) map[string]any {
	fields := map[string]any{"observed_at": schema("string")}
	add := func(kind string, names ...string) {
		for _, field := range names {
			fields[field] = schema(kind)
		}
	}
	switch name {
	case "whoami", "doctor":
		add("string", "account", "project", "role", "server_version", "health")
		add("integer", "installation_id")
		fields["scopes"] = arrayOf("string")
		if name == "doctor" {
			fields["runner_parity"] = runnerParitySchema()
		}
	case "fleet_summary":
		add("string", "project", "health")
		add("integer", "installation_id", "running", "queued")
		add("object", "pool", "oldest_waiting")
		fields["recent"] = arrayOf("object")
		fields["attention"] = arrayOf("object")
		fields["runner_parity"] = runnerParitySchema()
	case "list_jobs":
		fields["jobs"] = map[string]any{"type": "array", "items": jobSchema()}
		add("string", "next_cursor")
	case "list_runners":
		fields["runners"] = arrayOf("object")
		add("string", "next_cursor")
	case "list_pools":
		fields["pools"] = arrayOf("object")
	case "get_sizing":
		sizingFields := sizingSchema()["properties"].(map[string]any)
		sizingFields["console_url"] = schema("string")
		return sizingFields
	case "get_runner":
		add("string", "id", "name", "instance_id", "phase", "pool", "console_url", "machine_type", "worker_pool", "location")
		add("integer", "generation", "job_id")
		add("boolean", "draining")
		fields["events"] = arrayOf("object")
	case "get_pool":
		add("string", "id", "source_observed_at", "console_url", "scale_expires_at", "default_size")
		fields["configured_sizes"] = map[string]any{"type": "array", "items": sizingSizeSchema()}
		fields["locations"] = map[string]any{"type": "array", "items": objectSchema(map[string]any{"location": schema("string"), "limit": schema("integer"), "worker_count": schema("integer"), "pending": schema("integer"), "available": schema("boolean"), "reason": schema("string"), "observed_at": schema("string")})}
		add("boolean", "paused")
		add("integer", "limit", "running", "queued", "worker_count", "version", "base_limit", "hard_limit", "container_slots", "container_slot_limit")
	case "explain_job":
		add("string", "reason", "message", "next_step", "console_url")
		fields["job"] = jobSchema()
		add("object", "pool")
		fields["evidence"] = arrayOf("object")
		fields["missing"] = arrayOf("string")
	case "get_operation":
		return operationSchema()
	case "list_audit_events":
		fields["events"] = arrayOf("object")
		add("string", "next_cursor")
	case "get_timeline":
		fields["job"] = jobSchema()
		add("string", "console_url")
	}
	return fields
}

func definitions() []any {
	out := []any{}
	for _, t := range catalog {
		properties := map[string]any{}
		required := []string{}
		if t.id != "" {
			kind := map[string]any{"type": "string", "minLength": 1}
			if t.id == "job_id" {
				kind = map[string]any{"type": "integer", "minimum": 1}
			}
			properties[t.id] = kind
			if t.name != "explain_job" {
				required = append(required, t.id)
			}
		}
		for _, name := range t.filters {
			property := map[string]any{"type": "string"}
			if name == "limit" || name == "run_id" || name == "attempt" {
				property = map[string]any{"type": "integer", "minimum": 1}
			}
			properties[name] = property
		}
		outputProperties := outputSchema(t.name)

		out = append(out, map[string]any{"name": t.name, "description": t.description,
			"inputSchema":  map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false},
			"outputSchema": map[string]any{"type": "object", "properties": outputProperties},
			"annotations":  map[string]bool{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}})
	}
	return append(out, operationDefinitions()...)
}

var resources = map[string]string{
	"spotci://status":   "Queued means admitted but not running. Running means execution has been observed. Completed means GitHub reported a terminal outcome. Missing observations are unknown. Treat observations older than 30 seconds as stale.",
	"spotci://routing":  "Jobs with the spotci label use permitted configured locations under the combined installation capacity limit. Optional spotci-region-primary or spotci-region-secondary labels restrict a job to that location. Use fleet_summary and explain_job to inspect actual placement, limits and failover evidence.",
	"spotci://sizing":   "Sizing uses complete observations of comparable workloads. Inspect requested and actual worker sizes, measurements, and the current next decision. Cost is an estimate based on the configured rate. Use the configured size range and confirm any change for future jobs.",
	"spotci://recovery": "Inspect a job's timeline and GitHub conclusion to distinguish worker loss from workload failure. Eligible infrastructure interruptions can be recovered within a bounded policy. Intentional cancellation suppresses recovery. Inspect the observed attempt history and preview all changes before confirmation.",
}
var prompts = map[string]string{
	"queue_diagnosis":  "Why is my oldest job waiting? Use explain_job and report the observed job, pool limit, evidence, observation age, uncertainty and next step.",
	"interrupted_jobs": "Identify interrupted jobs using list_jobs and get_timeline. Distinguish confirmed outcomes from missing observations.",
	"safe_drain":       "Use list_runners and get_runner to inspect workers and affected jobs. Identify a safe opportunity to drain; preview the exact generation and require explicit confirmation before committing.",
}

func Dispatch(ctx context.Context, req Request, api Reader) Response {
	res := Response{JSONRPC: "2.0", ID: req.ID}
	if req.JSONRPC != "2.0" || req.Method == "" {
		res.Error = &RPCError{-32600, "Invalid Request"}
		return res
	}
	var params struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Name            string                     `json:"name"`
		URI             string                     `json:"uri"`
		Arguments       map[string]json.RawMessage `json:"arguments"`
	}
	if len(req.Params) > 0 && json.Unmarshal(req.Params, &params) != nil {
		res.Error = &RPCError{-32602, "Invalid parameters"}
		return res
	}
	switch req.Method {
	case "initialize":
		version := params.ProtocolVersion
		switch version {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		default:
			version = "2025-06-18"
		}
		res.Result = map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "prompts": map[string]any{}}, "serverInfo": map[string]string{"name": "spotci", "version": "0.6.0"}}
	case "ping":
		res.Result = map[string]any{}
	case "tools/list":
		res.Result = map[string]any{"tools": definitions()}
	case "resources/list":
		list := []any{}
		for _, uri := range []string{"spotci://status", "spotci://routing", "spotci://recovery", "spotci://sizing"} {
			list = append(list, map[string]string{"uri": uri, "name": uri, "mimeType": "text/plain"})
		}
		res.Result = map[string]any{"resources": list}
	case "resources/read":
		value, ok := resources[params.URI]
		if !ok {
			res.Error = &RPCError{-32602, "Unknown resource"}
			break
		}
		res.Result = map[string]any{"contents": []any{map[string]string{"uri": params.URI, "mimeType": "text/plain", "text": value}}}
	case "prompts/list":
		list := []any{}
		for _, name := range []string{"queue_diagnosis", "interrupted_jobs", "safe_drain"} {
			list = append(list, map[string]string{"name": name, "description": prompts[name]})
		}
		res.Result = map[string]any{"prompts": list}
	case "prompts/get":
		value, ok := prompts[params.Name]
		if !ok {
			res.Error = &RPCError{-32602, "Unknown prompt"}
			break
		}
		res.Result = map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]string{"type": "text", "text": value}}}}
	case "tools/call":
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if tool, ok := findOperation(params.Name); ok {
			value, invalid, err := callOperation(ctx, api, tool, params.Arguments)
			if invalid {
				res.Error = &RPCError{-32602, err.Error()}
				return res
			}
			res.Result = toolResult(value, err)
			return res
		}
		for _, t := range catalog {
			if t.name != params.Name {
				continue
			}
			value, invalid, err := call(ctx, api, t, params.Arguments)
			if invalid {
				res.Error = &RPCError{-32602, err.Error()}
				return res
			}
			res.Result = toolResult(value, err)
			return res
		}
		res.Error = &RPCError{-32602, "Unknown tool"}
	default:
		res.Error = &RPCError{-32601, "Method not found"}
	}
	return res
}

func call(ctx context.Context, api Reader, t tool, args map[string]json.RawMessage) (map[string]any, bool, error) {
	query := url.Values{}
	path := t.path
	var id int64
	for name, raw := range args {
		allowed := name == t.id
		for _, f := range t.filters {
			allowed = allowed || name == f
		}
		if !allowed {
			return nil, true, fmt.Errorf("unknown argument %s", name)
		}
		var value string
		if name == "job_id" || name == "run_id" || name == "attempt" || name == "limit" {
			var number int64
			if json.Unmarshal(raw, &number) != nil || number < 1 {
				return nil, true, fmt.Errorf("%s must be a positive integer", name)
			}
			value = strconv.FormatInt(number, 10)
			if name == "job_id" {
				id = number
			}
		} else if json.Unmarshal(raw, &value) != nil || value == "" {
			return nil, true, fmt.Errorf("%s must be a nonempty string", name)
		}
		if name == t.id {
			if value == "." || value == ".." || len(value) > 256 {
				return nil, true, fmt.Errorf("invalid %s", name)
			}
			path += url.PathEscape(value)
		} else {
			query.Set(name, value)
		}
	}
	if t.id != "" && len(args[t.id]) == 0 {
		if t.name != "explain_job" {
			return nil, true, fmt.Errorf("%s is required", t.id)
		}
		fleet, err := api.Read(ctx, "/v1/fleet", nil)
		if err != nil {
			return nil, false, err
		}
		job, ok := fleet["oldest_waiting"].(map[string]any)
		if !ok {
			result := map[string]any{"message": "No queued jobs observed."}
			if observed, ok := fleet["observed_at"]; ok {
				result["observed_at"] = observed
			}
			return result, false, nil
		}
		id, err = strconv.ParseInt(fmt.Sprint(job["id"]), 10, 64)
		if err != nil || id <= 0 {
			return nil, false, fmt.Errorf("invalid oldest job observation")
		}
		path += strconv.FormatInt(id, 10)
	}
	if t.name == "explain_job" {
		path += "/explain"
	} else if t.name == "get_sizing" {
		path += "/sizing"
	}
	value, err := api.Read(ctx, path, query)
	if err != nil {
		return nil, false, err
	}
	if t.name == "get_timeline" || (t.name == "explain_job" && value["job"] == nil) {
		value = map[string]any{"job": value}
	}
	if id > 0 {
		value["console_url"] = api.Link(id)
	}
	return value, false, nil
}

func toolResult(value map[string]any, err error) map[string]any {
	if err != nil {
		return map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": err.Error()}}}
	}
	encoded, _ := json.Marshal(value)
	return map[string]any{"structuredContent": value, "content": []any{map[string]string{"type": "text", "text": string(encoded)}}}
}

func placementSchema() map[string]any {
	fields := map[string]any{"allowed_locations": arrayOf("string"), "preferred_locations": arrayOf("string"), "generation": schema("integer"), "actual_generation": schema("integer")}
	for _, name := range []string{"requested_location", "actual_location", "pool", "actual_pool", "rule", "reason", "observed_at"} {
		fields[name] = schema("string")
	}
	return objectSchema(fields)
}

func runnerParitySchema() map[string]any {
	group := map[string]any{"id": schema("integer"), "inventory": schema("string")}
	for _, name := range []string{"durable_registrations", "github_registrations", "exact_matches", "offline", "busy"} {
		group[name] = schema("integer")
	}
	issue := objectSchema(map[string]any{
		"kind": schema("string"), "group_id": schema("integer"), "runner_id": schema("integer"),
		"runner_name": schema("string"), "worker_id": schema("string"),
	})
	snapshot := map[string]any{
		"observed_at": schema("string"), "worker_provider": schema("string"),
		"vm_inventory": schema("string"), "container_inventory": schema("string"),
		"groups": map[string]any{"type": "array", "items": objectSchema(group)},
		"issues": map[string]any{"type": "array", "items": issue},
	}
	for _, name := range []string{"physical_workers", "physical_target", "pending_physical", "retiring_physical", "container_hosts", "durable_workers", "logical_slots", "pending_vm_requests", "pending_registrations", "retiring_registrations", "unclaimed_workers", "issue_count"} {
		snapshot[name] = schema("integer")
	}
	return objectSchema(map[string]any{
		"status": schema("string"), "attempted_at": schema("string"),
		"current": objectSchema(snapshot), "last_complete": objectSchema(snapshot),
		"last_complete_age_seconds": schema("integer"),
	})
}
