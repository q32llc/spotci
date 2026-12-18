package mcp

func objectSchema(fields map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": fields}
}
func sizingSizeSchema() map[string]any {
	return objectSchema(map[string]any{"id": schema("string"), "vcpu": schema("integer"), "memory_mib": schema("integer"), "hourly_micros": schema("integer")})
}
func sizingDecisionSchema() map[string]any {
	evidence := map[string]any{}
	for _, key := range []string{"samples", "complete_samples", "memory_failures", "peak_memory_mib", "median_duration", "median_queue", "median_cost_micros", "hourly_micros"} {
		evidence[key] = schema("integer")
	}
	evidence["average_cpu_cores"] = schema("number")
	evidence["confidence"] = schema("string")
	return objectSchema(map[string]any{
		"workload_key": schema("string"), "size": sizingSizeSchema(), "previous": schema("string"), "rule": schema("string"), "reason": schema("string"), "changed": schema("boolean"), "evidence": objectSchema(evidence),
	})
}
func sizingSchema() map[string]any {
	metrics := map[string]any{"measured_at": schema("string"), "complete": schema("boolean")}
	for _, key := range []string{"duration_millis", "cpu_time_micros", "peak_memory_bytes", "memory_limit_bytes", "vcpu", "oom_kills"} {
		metrics[key] = schema("integer")
	}
	fields := map[string]any{"decision": sizingDecisionSchema(), "next_decision": sizingDecisionSchema(), "metrics": objectSchema(metrics), "measurement_complete": schema("boolean"), "missing": arrayOf("string")}
	for _, key := range []string{"workload_key", "requested_size", "actual_size", "worker_pool", "rate_source", "observed_at", "prewarm_rule", "prewarm_reason"} {
		fields[key] = schema("string")
	}
	for _, key := range []string{"estimated_cost_micros", "hourly_rate_micros", "concurrency", "observation_sequence"} {
		fields[key] = schema("integer")
	}
	return objectSchema(fields)
}
