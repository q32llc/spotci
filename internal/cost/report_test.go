package cost

import (
	"math"
	"testing"
)

func number(n int64) *int64 { return &n }
func testRate(value float64) Rate {
	return Rate{USDPerUnit: pointer(value), Unit: "test unit", Source: "test tariff", AsOf: "2026-12-18"}
}
func estimate(value float64) Usage {
	return Usage{Quantity: pointer(value), Evidence: Estimate, Source: "test assumption"}
}
func measured(value float64, hours float64, successes int64) Usage {
	return Usage{Quantity: pointer(value), Evidence: Measured, Source: "test telemetry", WindowHours: pointer(hours), WindowSuccesses: number(successes)}
}
func expect(t *testing.T, p *float64, want float64) {
	t.Helper()
	if p == nil || math.Abs(*p-want) > 1e-9 {
		t.Fatalf("got %v, wanted %v", p, want)
	}
}
func TestCostBreakEvenAndMeasuredNormalization(t *testing.T) {
	input := Input{Provider: "fixture", Region: "x", MonthlyHours: 720, MonthlySuccesses: number(1000),
		Rates: map[string]Rate{"compute": testRate(.1), "storage": testRate(.5), "operator": testRate(100)},
		Items: []Item{
			{ID: "compute", Label: "Compute", Basis: PerSuccess, Rate: "compute", Usage: measured(20, 2, 10)},
			{ID: "boot", Label: "Boot", Basis: PerSuccess, Rate: "compute", Usage: estimate(.5)},
			{ID: "retry", Label: "Retry", Basis: PerSuccess, Rate: "compute", Usage: estimate(.5)},
			{ID: "storage", Label: "Image storage", Basis: Monthly, Rate: "storage", Usage: measured(2, 24, 0)},
			{ID: "operator", Label: "Operator", Basis: Monthly, Rate: "operator", Usage: estimate(.5)},
		},
		Baseline: Baseline{FixedMonthly: &Rate{USDPerUnit: pointer(0), Source: "baseline invoice", AsOf: "2026-12-18"}, PerSuccess: &Rate{USDPerUnit: pointer(.5), Source: "baseline invoice", AsOf: "2026-12-18"}, MonthlyCredit: &Rate{USDPerUnit: pointer(20), Source: "baseline invoice", AsOf: "2026-12-18"}},
	}
	report, err := Build(input)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, report.FixedMonthlyUSD, 80)
	expect(t, report.VariablePerSuccessUSD, .30)
	expect(t, report.MonthlyTotalUSD, 380)
	expect(t, report.BaselineMonthlyUSD, 480)
	expect(t, report.MonthlySavingsUSD, 100)
	expect(t, report.AnnualSavingsUSD, 1200)
	expect(t, report.TotalCostPerSuccessUSD, .38)
	if report.BreakEvenSuccesses == nil || *report.BreakEvenSuccesses != 501 || len(report.Missing) != 0 {
		t.Fatalf("threshold %v missing %v", report.BreakEvenSuccesses, report.Missing)
	}
}
func TestMissingInputsAndExplicitZero(t *testing.T) {
	input := AWSTemplate("us-east-1")
	input.MonthlySuccesses = number(0)
	for index := range input.Items {
		input.Items[index].Usage = estimate(0)
	}
	input.Items[0].Usage = estimate(1)
	report, err := Build(input)
	if err != nil {
		t.Fatal(err)
	}
	if report.MonthlyTotalUSD != nil || report.FixedMonthlyUSD == nil || *report.FixedMonthlyUSD != 0 || len(report.Missing) == 0 {
		t.Fatalf("unknown rate hidden: %+v", report)
	}
	input.Items[0].Usage = estimate(0)
	report, err = Build(input)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, report.MonthlyTotalUSD, 0)
	input.Items = input.Items[1:]
	report, err = Build(input)
	if err != nil {
		t.Fatal(err)
	}
	if report.MonthlyTotalUSD != nil || report.VariablePerSuccessUSD != nil {
		t.Fatal("missing AWS line silently omitted")
	}
}
func TestIdleDayIncludesRecurringCharges(t *testing.T) {
	input := Input{Provider: "fixture", Region: "x", MonthlyHours: 720, MonthlySuccesses: number(0),
		Rates: map[string]Rate{"worker": testRate(.05), "storage": testRate(.1)},
		Items: []Item{{ID: "worker", Label: "Worker", Rate: "worker", Basis: PerSuccess, Usage: estimate(1)}, {ID: "storage", Label: "Retained image", Rate: "storage", Basis: Monthly, Usage: measured(1, 24, 0)}},
	}
	report, err := Build(input)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, report.MonthlyTotalUSD, 3)
	if report.TotalCostPerSuccessUSD != nil {
		t.Fatal("divided idle month by zero jobs")
	}
}
func TestMissingMeasurementDenominator(t *testing.T) {
	input := Input{Provider: "fixture", Region: "x", MonthlyHours: 720, MonthlySuccesses: number(10), Rates: map[string]Rate{"worker": testRate(.05)}, Items: []Item{{ID: "worker", Label: "Worker", Rate: "worker", Basis: PerSuccess, Usage: measured(2, 24, 0)}}}
	report, err := Build(input)
	if err != nil {
		t.Fatal(err)
	}
	if report.MonthlyTotalUSD != nil || len(report.Missing) == 0 {
		t.Fatal("unmeasurable per-job cost accepted")
	}
}
