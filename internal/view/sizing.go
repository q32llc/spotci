package view

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/q32llc/spotci/internal/contract"
	"strconv"
)

func sizingNumber(value any, divisor float64, suffix string) string {
	number, err := strconv.ParseFloat(fmt.Sprint(value), 64)
	if err != nil {
		return "Not observed"
	}
	return fmt.Sprintf("%.2f %s", number/divisor, suffix)
}
func sizingCost(value any) string {
	number, err := strconv.ParseFloat(fmt.Sprint(value), 64)
	if err != nil || number < 0 {
		return "Not estimated"
	}
	return fmt.Sprintf("$%.6f", number/1e6)
}
func sizingCPU(metrics map[string]any) string {
	used, err := strconv.ParseFloat(fmt.Sprint(metrics["cpu_time_micros"]), 64)
	if err != nil {
		return "Not observed"
	}
	duration, err := strconv.ParseFloat(fmt.Sprint(metrics["duration_millis"]), 64)
	if err != nil || duration <= 0 {
		return "Not observed"
	}
	return fmt.Sprintf("%.2f cores", used/(duration*1000))
}

func sizingMap(value *contract.JobSizing) map[string]any {
	if value == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var result map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&result) != nil {
		return nil
	}
	return result
}

func sizingRate(value any) string {
	number, err := strconv.ParseFloat(fmt.Sprint(value), 64)
	if err != nil || number <= 0 {
		return "Not estimated"
	}
	return sizingCost(value)
}
