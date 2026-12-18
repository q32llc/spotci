package platform

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/sizing"
)

const iowaRateSource = "Google Cloud Iowa Spot list + 30 GiB balanced disk + ephemeral IPv4 hourly estimate (2026-12-18); rates vary, network and taxes excluded"
const overrideRateSource = "Operator-configured hourly USD estimate; actual charges vary"
const unknownRateSource = "Unknown regional hourly rate; no cost estimate"

var sizeCatalog = []sizing.Size{
	{ID: "e2-highcpu-2", VCPU: 2, MemoryMiB: 2048, HourlyMicros: 29688 + 6610},
	{ID: "e2-standard-2", VCPU: 2, MemoryMiB: 8192, HourlyMicros: 40212 + 6610},
	{ID: "e2-standard-4", VCPU: 4, MemoryMiB: 16384, HourlyMicros: 80424 + 6610},
	{ID: "e2-standard-8", VCPU: 8, MemoryMiB: 32768, HourlyMicros: 160848 + 6610},
	{ID: "e2-standard-16", VCPU: 16, MemoryMiB: 65536, HourlyMicros: 321696 + 6610},
}

func (c Config) sizingEnabled() bool { return len(c.SizePools) > 0 }
func (c Config) sizeRate(source sizing.Size) (int64, string) {
	if rate, ok := c.SizeRates[source.ID]; ok {
		if rate > 0 {
			return rate, overrideRateSource
		}
		return 0, unknownRateSource
	}
	if c.Region == "us-central1" {
		return source.HourlyMicros, iowaRateSource
	}
	return 0, unknownRateSource
}
func (c Config) sizingPolicy() sizing.Policy {
	p := sizing.Policy{Default: c.DefaultSize, MaxConcurrency: c.MaxCapacity, SpeculativeBudgetMicros: c.PrewarmBudgetMicros, MaxPrewarm: time.Duration(c.PrewarmMinutes) * time.Minute}
	if p.MaxConcurrency == 0 {
		p.MaxConcurrency = 2
	}
	for _, size := range sizeCatalog {
		if _, ok := c.SizePools[size.ID]; !ok {
			continue
		}
		size.HourlyMicros, _ = c.sizeRate(size)
		p.Sizes = append(p.Sizes, size)
	}
	return p
}
func (c Config) shape(id string) (sizing.Size, string, bool) {
	for _, size := range sizeCatalog {
		if size.ID == id {
			if _, ok := c.SizePools[id]; !ok {
				return sizing.Size{}, "", false
			}
			rate, source := c.sizeRate(size)
			size.HourlyMicros = rate
			return size, source, true
		}
	}
	return sizing.Size{}, "", false
}
func validateSizingConfig(c Config) error {
	if len(c.SizePools) == 0 {
		if c.DefaultSize != "" || len(c.SizeRates) > 0 || c.PrewarmBudgetMicros > 0 {
			return errors.New("configure SPOTCI_DEFAULT_SIZE and SPOTCI_SIZE_POOLS together")
		}
		return nil
	}
	if c.DefaultSize == "" || c.SizePools[c.DefaultSize] != c.Pool {
		return errors.New("default size must use the installation's existing worker group")
	}
	seen := map[string]bool{}
	for size, pool := range c.SizePools {
		if _, _, ok := c.shape(size); !ok {
			return fmt.Errorf("unsupported machine size %q", size)
		}
		if strings.TrimSpace(pool) != pool || pool == "" || seen[pool] {
			return errors.New("size groups must be unique nonempty names")
		}
		seen[pool] = true
	}
	for size, rate := range c.SizeRates {
		if _, _, ok := c.shape(size); !ok || rate < 0 {
			return errors.New("invalid configured size rate")
		}
	}
	_, err := sizing.New(c.sizingPolicy(), sizing.Workload{SchemaVersion: sizing.SchemaVersion, Repository: "validation/repo", Workflow: "validation", Job: "validation", Variant: "validation"})
	return err
}
func costForAllocation(hourly int64, duration time.Duration) *int64 {
	if hourly <= 0 || duration <= 0 {
		return nil
	}
	seconds := int64(duration / time.Second)
	if duration%time.Second != 0 {
		seconds++
	}
	seconds = max(seconds, 60) // conservative minimum billable VM time
	if seconds > (1<<63-1-3599)/hourly {
		return nil
	}
	cost := (hourly*seconds + 3599) / 3600
	return &cost
}
