package main

import (
	"fmt"
	"io"
	"strconv"
	"time"
)

func number(value any) (float64, bool) {
	n, err := strconv.ParseFloat(fmt.Sprint(value), 64)
	return n, err == nil
}
func valueOrUnknown(value any) string {
	if value == nil || value == "" {
		return "Not observed"
	}
	return fmt.Sprint(value)
}
func money(value any) string {
	if n, ok := number(value); ok {
		return fmt.Sprintf("$%.6f", n/1e6)
	}
	return "Not estimated"
}
func unit(value any, factor float64, suffix string) string {
	if n, ok := number(value); ok {
		return fmt.Sprintf("%.2f %s", n/factor, suffix)
	}
	return "Not observed"
}
func printDecision(out io.Writer, heading string, record any) {
	decision, ok := record.(map[string]any)
	if !ok {
		return
	}
	size, _ := decision["size"].(map[string]any)
	evidence, _ := decision["evidence"].(map[string]any)
	fmt.Fprintf(out, "%s: %s (%s)\n", heading, valueOrUnknown(size["id"]), valueOrUnknown(decision["rule"]))
	fmt.Fprintf(out, "  %s\n", valueOrUnknown(decision["reason"]))
	if previous := decision["previous"]; previous != nil && previous != "" {
		fmt.Fprintf(out, "  Previous size: %s\n", previous)
	}
	fmt.Fprintf(out, "  Samples: %s complete of %s; memory failures: %s; confidence: %s\n", valueOrUnknown(evidence["complete_samples"]), valueOrUnknown(evidence["samples"]), valueOrUnknown(evidence["memory_failures"]), valueOrUnknown(evidence["confidence"]))
	if count, ok := number(evidence["complete_samples"]); ok && count > 0 {
		fmt.Fprintf(out, "  Observed peak memory: %s; average CPU: %s\n", unit(evidence["peak_memory_mib"], 1, "MiB"), unit(evidence["average_cpu_cores"], 1, "cores"))
		fmt.Fprintf(out, "  Median duration: %s; median queue: %s; median estimated cost: %s\n", unit(evidence["median_duration"], float64(time.Second), "s"), unit(evidence["median_queue"], float64(time.Second), "s"), money(evidence["median_cost_micros"]))
	}
}
func printSizing(out io.Writer, sizing map[string]any) error {
	fmt.Fprintf(out, "Requested size: %s\nActual size: %s\nWorker pool: %s\n", valueOrUnknown(sizing["requested_size"]), valueOrUnknown(sizing["actual_size"]), valueOrUnknown(sizing["worker_pool"]))
	printDecision(out, "Job decision", sizing["decision"])
	printDecision(out, "Next workload decision", sizing["next_decision"])
	if metrics, ok := sizing["metrics"].(map[string]any); ok {
		fmt.Fprintf(out, "Measured CPU time: %s\nPeak memory: %s / %s\nDuration: %s\nOOM kills: %s\n", unit(metrics["cpu_time_micros"], 1e6, "core-s"), unit(metrics["peak_memory_bytes"], 1<<20, "MiB"), unit(metrics["memory_limit_bytes"], 1<<20, "MiB"), unit(metrics["duration_millis"], 1e3, "s"), valueOrUnknown(metrics["oom_kills"]))
	}
	if sizing["prewarm_reason"] != nil {
		fmt.Fprintf(out, "Prewarming: %s (%s)\n", sizing["prewarm_reason"], sizing["prewarm_rule"])
	}
	fmt.Fprintf(out, "Complete measurements: %s\nEstimated cost: %s\nEstimated hourly rate: %s\nRate source: %s\nObserved: %s\n", valueOrUnknown(sizing["measurement_complete"]), money(sizing["estimated_cost_micros"]), rate(sizing["hourly_rate_micros"]), valueOrUnknown(sizing["rate_source"]), valueOrUnknown(sizing["observed_at"]))
	if missing, ok := sizing["missing"].([]any); ok {
		for _, item := range missing {
			fmt.Fprintf(out, "Missing: %s\n", item)
		}
	}
	return nil
}

func rate(value any) string {
	if n, ok := number(value); ok && n > 0 {
		return money(value)
	}
	return "Not estimated"
}
