// Package cost compares the total monthly investment in self-hosted CI.
// Every rate and quantity carries provenance and missing inputs remain unknown.
package cost

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	Monthly    = "monthly"
	PerSuccess = "per_success"
	Measured   = "measured"
	Estimate   = "estimate"
)

type Rate struct {
	USDPerUnit *float64 `json:"usd_per_unit"`
	Unit       string   `json:"unit"`
	Source     string   `json:"source"`
	AsOf       string   `json:"as_of"`
	Reference  string   `json:"reference,omitempty"`
}

type Usage struct {
	Quantity        *float64 `json:"quantity"`
	Evidence        string   `json:"evidence"`
	Source          string   `json:"source"`
	WindowHours     *float64 `json:"window_hours,omitempty"`
	WindowSuccesses *int64   `json:"window_successes,omitempty"`
}

type Item struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Basis string `json:"basis"`
	Rate  string `json:"rate"`
	Usage Usage  `json:"usage"`
}

type Baseline struct {
	MonthlyBill   *Rate `json:"monthly_bill,omitempty"`
	FixedMonthly  *Rate `json:"fixed_monthly,omitempty"`
	PerSuccess    *Rate `json:"per_success,omitempty"`
	MonthlyCredit *Rate `json:"monthly_credit,omitempty"`
}

type Input struct {
	Provider         string          `json:"provider"`
	Region           string          `json:"region"`
	MonthlyHours     float64         `json:"monthly_hours"`
	MonthlySuccesses *int64          `json:"monthly_successes"`
	Rates            map[string]Rate `json:"rates"`
	Items            []Item          `json:"items"`
	Baseline         Baseline        `json:"baseline"`
}

type Line struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	Basis              string   `json:"basis"`
	Usage              Usage    `json:"usage"`
	Rate               Rate     `json:"rate"`
	NormalizedQuantity *float64 `json:"normalized_quantity"`
	MonthlyUSD         *float64 `json:"monthly_usd"`
	CostPerSuccessUSD  *float64 `json:"cost_per_success_usd,omitempty"`
	Missing            []string `json:"missing,omitempty"`
}

type Report struct {
	Provider                string   `json:"provider"`
	Region                  string   `json:"region"`
	MonthlySuccesses        *int64   `json:"monthly_successes"`
	Items                   []Line   `json:"items"`
	KnownMonthlySubtotalUSD float64  `json:"known_monthly_subtotal_usd"`
	MonthlyTotalUSD         *float64 `json:"monthly_total_usd"`
	FixedMonthlyUSD         *float64 `json:"fixed_monthly_usd"`
	VariablePerSuccessUSD   *float64 `json:"variable_per_success_usd"`
	TotalCostPerSuccessUSD  *float64 `json:"total_cost_per_success_usd,omitempty"`
	BaselineMonthlyUSD      *float64 `json:"baseline_monthly_usd,omitempty"`
	MonthlySavingsUSD       *float64 `json:"monthly_savings_usd,omitempty"`
	AnnualSavingsUSD        *float64 `json:"annual_savings_usd,omitempty"`
	BreakEvenSuccesses      *int64   `json:"break_even_successes,omitempty"`
	BreakEvenStatus         string   `json:"break_even_status"`
	Missing                 []string `json:"missing,omitempty"`
}

func pointer(n float64) *float64 { return &n }
func nonnegative(n float64) bool { return n >= 0 && !math.IsNaN(n) && !math.IsInf(n, 0) }

func rateMissing(r Rate) []string {
	var missing []string
	if r.USDPerUnit == nil {
		missing = append(missing, "unit rate")
	}
	if strings.TrimSpace(r.Source) == "" {
		missing = append(missing, "rate source")
	}
	if _, err := time.Parse(time.DateOnly, r.AsOf); err != nil {
		missing = append(missing, "rate date")
	}
	return missing
}

func normalized(usage Usage, basis string, monthlyHours float64) (*float64, []string) {
	var missing []string
	if usage.Quantity == nil {
		missing = append(missing, "usage quantity")
	}
	if strings.TrimSpace(usage.Source) == "" {
		missing = append(missing, "usage source")
	}
	if usage.Evidence != Measured && usage.Evidence != Estimate {
		missing = append(missing, "usage evidence")
	}
	if usage.Evidence == Measured {
		if basis == Monthly && (usage.WindowHours == nil || *usage.WindowHours <= 0) {
			missing = append(missing, "measurement window hours")
		}
		if basis == PerSuccess && (usage.WindowSuccesses == nil || *usage.WindowSuccesses <= 0) {
			missing = append(missing, "measurement successful jobs")
		}
	}
	if len(missing) > 0 {
		return nil, missing
	}
	value := *usage.Quantity
	if usage.Evidence == Measured {
		if basis == Monthly {
			value = value * monthlyHours / *usage.WindowHours
		} else {
			value = value / float64(*usage.WindowSuccesses)
		}
	}
	return pointer(value), nil
}

func (i Input) validate() error {
	if strings.TrimSpace(i.Provider) == "" || strings.TrimSpace(i.Region) == "" || !nonnegative(i.MonthlyHours) || i.MonthlyHours <= 0 {
		return errors.New("provider, region and positive monthly hours are required")
	}
	if i.MonthlySuccesses != nil && *i.MonthlySuccesses < 0 {
		return errors.New("monthly successes must be nonnegative")
	}
	seen := map[string]bool{}
	if len(i.Items) == 0 {
		return errors.New("at least one cost item is required")
	}
	for key, rate := range i.Rates {
		if key == "" || strings.TrimSpace(rate.Unit) == "" || rate.USDPerUnit != nil && !nonnegative(*rate.USDPerUnit) {
			return fmt.Errorf("invalid rate %q", key)
		}
	}
	for _, item := range i.Items {
		if item.ID == "" || item.Label == "" || seen[item.ID] || item.Basis != Monthly && item.Basis != PerSuccess {
			return fmt.Errorf("invalid or duplicate cost item %q", item.ID)
		}
		seen[item.ID] = true
		if _, ok := i.Rates[item.Rate]; !ok {
			return fmt.Errorf("unknown rate %q for %q", item.Rate, item.ID)
		}
		u := item.Usage
		if u.Quantity != nil && !nonnegative(*u.Quantity) || u.WindowHours != nil && !nonnegative(*u.WindowHours) || u.WindowSuccesses != nil && *u.WindowSuccesses < 0 {
			return fmt.Errorf("invalid usage for %q", item.ID)
		}
	}
	for _, r := range []*Rate{i.Baseline.MonthlyBill, i.Baseline.FixedMonthly, i.Baseline.PerSuccess, i.Baseline.MonthlyCredit} {
		if r != nil && r.USDPerUnit != nil && !nonnegative(*r.USDPerUnit) {
			return errors.New("baseline costs must be nonnegative")
		}
	}
	return nil
}
