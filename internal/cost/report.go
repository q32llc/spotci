package cost

import (
	"fmt"
	"math"
)

func Build(input Input) (Report, error) {
	if err := input.validate(); err != nil {
		return Report{}, err
	}
	out := Report{Provider: input.Provider, Region: input.Region, MonthlySuccesses: input.MonthlySuccesses}
	fixed, variable := 0.0, 0.0
	fixedKnown, variableKnown := true, true
	if input.Provider == "aws" {
		present := map[string]bool{}
		for _, item := range input.Items {
			present[item.ID] = true
		}
		for _, required := range AWSTemplate(input.Region).Items {
			if present[required.ID] {
				continue
			}
			out.Missing = append(out.Missing, required.ID+": cost item")
			if required.Basis == Monthly {
				fixedKnown = false
			} else {
				variableKnown = false
			}
		}
	}

	for _, item := range input.Items {
		rate := input.Rates[item.Rate]
		quantity, missing := normalized(item.Usage, item.Basis, input.MonthlyHours)
		line := Line{ID: item.ID, Label: item.Label, Basis: item.Basis, Usage: item.Usage, Rate: rate, NormalizedQuantity: quantity, Missing: missing}
		// A deliberate, sourced zero indicates a service or usage class is unused;
		// there is no charge even when its unit rate has not been researched.
		if quantity != nil && *quantity == 0 {
			line.MonthlyUSD = pointer(0)
			if item.Basis == PerSuccess {
				line.CostPerSuccessUSD = pointer(0)
			}
		} else {
			line.Missing = append(line.Missing, rateMissing(rate)...)
			if len(line.Missing) == 0 {
				value := *quantity * *rate.USDPerUnit
				if !nonnegative(value) {
					return Report{}, fmt.Errorf("cost overflow in %q", item.ID)
				}
				if item.Basis == Monthly {
					line.MonthlyUSD = pointer(value)
					fixed += value
				} else {
					line.CostPerSuccessUSD = pointer(value)
					variable += value
					if input.MonthlySuccesses != nil {
						line.MonthlyUSD = pointer(value * float64(*input.MonthlySuccesses))
					}
				}
			}
		}
		if len(line.Missing) > 0 {
			for _, field := range line.Missing {
				out.Missing = append(out.Missing, item.ID+": "+field)
			}
			if item.Basis == Monthly {
				fixedKnown = false
			} else {
				variableKnown = false
			}
		}
		if line.MonthlyUSD != nil {
			out.KnownMonthlySubtotalUSD += *line.MonthlyUSD
		}
		out.Items = append(out.Items, line)
	}
	if !nonnegative(fixed) || !nonnegative(variable) || !nonnegative(out.KnownMonthlySubtotalUSD) {
		return Report{}, fmt.Errorf("total cost overflow")
	}
	if fixedKnown {
		out.FixedMonthlyUSD = pointer(fixed)
	}
	if variableKnown {
		out.VariablePerSuccessUSD = pointer(variable)
	}
	if input.MonthlySuccesses == nil {
		out.Missing = append(out.Missing, "monthly successful jobs")
	}
	if fixedKnown && variableKnown && input.MonthlySuccesses != nil {
		total := fixed + variable*float64(*input.MonthlySuccesses)
		if !nonnegative(total) {
			return Report{}, fmt.Errorf("total cost overflow")
		}
		out.MonthlyTotalUSD = pointer(total)
		if *input.MonthlySuccesses > 0 {
			out.TotalCostPerSuccessUSD = pointer(total / float64(*input.MonthlySuccesses))
		}
	}
	baseline(&out, input.Baseline)
	if out.MonthlyTotalUSD != nil && out.BaselineMonthlyUSD != nil {
		savings := *out.BaselineMonthlyUSD - *out.MonthlyTotalUSD
		if math.IsInf(savings*12, 0) {
			return Report{}, fmt.Errorf("annual savings overflow")
		}
		out.MonthlySavingsUSD = pointer(savings)
		out.AnnualSavingsUSD = pointer(savings * 12)
	}
	return out, nil
}

func knownRate(rate *Rate) bool { return rate != nil && len(rateMissing(*rate)) == 0 }

func baseline(out *Report, base Baseline) {
	out.BreakEvenStatus = "missing costs or baseline rates"
	if knownRate(base.MonthlyBill) {
		out.BaselineMonthlyUSD = base.MonthlyBill.USDPerUnit
	}
	if !knownRate(base.FixedMonthly) || !knownRate(base.PerSuccess) || !knownRate(base.MonthlyCredit) {
		out.Missing = append(out.Missing, "baseline fixed monthly cost, cost per success or monthly credit")
		if out.BaselineMonthlyUSD == nil {
			out.Missing = append(out.Missing, "baseline monthly bill")
		}
		return
	}
	fixed, variable, credit := *base.FixedMonthly.USDPerUnit, *base.PerSuccess.USDPerUnit, *base.MonthlyCredit.USDPerUnit
	if out.BaselineMonthlyUSD == nil && out.MonthlySuccesses != nil {
		value := math.Max(0, fixed+variable*float64(*out.MonthlySuccesses)-credit)
		if nonnegative(value) {
			out.BaselineMonthlyUSD = pointer(value)
		}
	}
	if out.FixedMonthlyUSD == nil || out.VariablePerSuccessUSD == nil {
		return
	}
	perSuccessSavings := variable - *out.VariablePerSuccessUSD
	fixedDifference := *out.FixedMonthlyUSD - fixed + credit
	if perSuccessSavings <= 0 {
		if fixedDifference < 0 {
			out.BreakEvenStatus = "savings may occur at lower volumes but do not increase with volume"
		} else {
			out.BreakEvenStatus = "no savings threshold at supplied rates"
		}
		return
	}
	threshold := math.Max(0, math.Floor(fixedDifference/perSuccessSavings)+1)
	if threshold >= float64(math.MaxInt64) || !nonnegative(threshold) {
		out.BreakEvenStatus = "threshold outside supported range"
		return
	}
	value := int64(threshold)
	out.BreakEvenSuccesses = &value
	out.BreakEvenStatus = "estimated threshold based on supplied marginal and fixed rates"
}
