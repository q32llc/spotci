package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/q32llc/spotci/internal/cost"
)

func costCommand(args []string, out io.Writer, in io.Reader) error {
	if len(args) == 0 {
		return errors.New("use costs template or costs report")
	}
	flags := flag.NewFlagSet("costs "+args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	switch args[0] {
	case "template":
		provider := flags.String("provider", "aws", "provider")
		region := flags.String("region", "us-east-1", "region")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *provider != "aws" || *region == "" {
			return errors.New("use costs template --provider aws --region REGION")
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(cost.AWSTemplate(*region))
	case "report":
		file := flags.String("input", "-", "cost inputs JSON file, or '-' for stdin")
		jsonOutput := flags.Bool("json", false, "emit JSON")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("use costs report --input PATH [--json]")
		}
		reader := in
		if *file != "-" {
			f, err := os.Open(*file)
			if err != nil {
				return err
			}
			defer f.Close()
			reader = f
		}
		if reader == nil {
			return errors.New("cost report input required")
		}
		decoder := json.NewDecoder(io.LimitReader(reader, 4<<20))
		decoder.DisallowUnknownFields()
		var input cost.Input
		if err := decoder.Decode(&input); err != nil {
			return fmt.Errorf("cost inputs: %w", err)
		}
		if decoder.Decode(new(any)) != io.EOF {
			return errors.New("cost inputs contain trailing data")
		}
		report, err := cost.Build(input)
		if err != nil {
			return err
		}
		if *jsonOutput {
			encoder := json.NewEncoder(out)
			encoder.SetIndent("", "  ")
			return encoder.Encode(report)
		}
		renderCostReport(out, report)
		return nil
	default:
		return errors.New("use costs template or costs report")
	}
}

func costUSD(value *float64) string {
	if value == nil {
		return "unknown"
	}
	return fmt.Sprintf("$%.4f", *value)
}

func renderCostReport(out io.Writer, r cost.Report) {
	fmt.Fprintf(out, "Total CI cost · %s · %s\n", r.Provider, r.Region)
	if r.MonthlySuccesses != nil {
		fmt.Fprintf(out, "Projected monthly successful jobs: %d\n", *r.MonthlySuccesses)
	}
	fmt.Fprintf(out, "Estimated total per month: %s\n", costUSD(r.MonthlyTotalUSD))
	fmt.Fprintf(out, "Known monthly subtotal: $%.4f\n", r.KnownMonthlySubtotalUSD)
	fmt.Fprintf(out, "Fixed monthly investment: %s\n", costUSD(r.FixedMonthlyUSD))
	fmt.Fprintf(out, "Variable cost per successful job: %s\n", costUSD(r.VariablePerSuccessUSD))
	fmt.Fprintf(out, "Total cost per successful job: %s\n", costUSD(r.TotalCostPerSuccessUSD))
	fmt.Fprintf(out, "Baseline monthly cost: %s\n", costUSD(r.BaselineMonthlyUSD))
	fmt.Fprintf(out, "Estimated monthly savings: %s\n", costUSD(r.MonthlySavingsUSD))
	fmt.Fprintf(out, "Estimated annual savings: %s\n", costUSD(r.AnnualSavingsUSD))
	if r.BreakEvenSuccesses != nil {
		fmt.Fprintf(out, "Estimated savings start at %d successful jobs per month\n", *r.BreakEvenSuccesses)
	} else {
		fmt.Fprintf(out, "Break-even: %s\n", r.BreakEvenStatus)
	}
	fmt.Fprintln(out, "\nMonthly charges")
	for _, line := range r.Items {
		fmt.Fprintf(out, "  %s: %s (%s usage)\n", line.Label, costUSD(line.MonthlyUSD), line.Usage.Evidence)
		if line.Rate.Source != "" {
			fmt.Fprintf(out, "    Rate: %s (%s)\n", line.Rate.Source, line.Rate.AsOf)
		}
	}
	if len(r.Missing) > 0 {
		fmt.Fprintln(out, "\nMissing inputs")
		for _, missing := range r.Missing {
			fmt.Fprintf(out, "  %s\n", missing)
		}
	}
}
