package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/q32llc/spotci/internal/cost"
)

func TestCostReportThroughCLI(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"costs", "template", "--provider", "aws", "--region", "us-west-2"}, &out, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	var input cost.Input
	if err := json.Unmarshal(out.Bytes(), &input); err != nil {
		t.Fatal(err)
	}
	if input.Region != "us-west-2" || len(input.Items) < 20 {
		t.Fatalf("template incomplete: %v", input)
	}
	raw := out.String()
	out.Reset()
	if err := run([]string{"costs", "report", "--json"}, &out, strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	var report cost.Report
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.MonthlyTotalUSD != nil || len(report.Missing) == 0 {
		t.Fatalf("unpriced template showed definitive cost: %+v", report)
	}
}
