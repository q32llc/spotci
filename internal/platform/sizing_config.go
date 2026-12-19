package platform

import (
	"errors"
	"fmt"
	"math"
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

// WorkerShape describes an installation-approved execution shape independently
// of its native cloud machine type. Pools map each shape to provider capacity.
type WorkerShape struct {
	ID            string `json:"id"`
	VCPU          int    `json:"vcpu"`
	MemoryMiB     int64  `json:"memory_mib"`
	Architecture  string `json:"architecture"`
	DiskGiB       int    `json:"disk_gib"`
	ExecutionMode string `json:"execution_mode"`
}

func (c Config) shapeCatalog() []sizing.Size {
	if len(c.WorkerShapes) == 0 {
		if c.workerProvider() == "gcp" {
			return sizeCatalog
		}
		return nil
	}
	shapes := make([]sizing.Size, 0, len(c.WorkerShapes))
	for _, shape := range c.WorkerShapes {
		shapes = append(shapes, sizing.Size{ID: shape.ID, VCPU: shape.VCPU, MemoryMiB: shape.MemoryMiB})
	}
	return shapes
}

func (c Config) sizingEnabled() bool { return len(c.SizePools) > 0 }
func (c Config) sizeRate(source sizing.Size) (int64, string) {
	if price, exists := c.SizePrices[source.ID]; exists {
		if price.USDPerUnit != nil && *price.USDPerUnit > 0 && *price.USDPerUnit < float64(math.MaxInt64/3600)/1e6 {
			hourly := int64(math.Round(*price.USDPerUnit * 1e6))
			if hourly > 0 {
				return hourly, fmt.Sprintf("%s (%s); total worker-hour estimate", price.Source, price.AsOf)
			}
		}
		return 0, unknownRateSource
	}
	if rate, ok := c.SizeRates[source.ID]; ok {
		if rate > 0 {
			return rate, overrideRateSource
		}
		return 0, unknownRateSource
	}
	if c.workerProvider() == "gcp" && c.Region == "us-central1" && len(c.WorkerShapes) == 0 {
		return source.HourlyMicros, iowaRateSource
	}
	return 0, unknownRateSource
}
func (c Config) sizingPolicy() sizing.Policy {
	p := sizing.Policy{Default: c.DefaultSize, MaxConcurrency: c.MaxCapacity, SpeculativeBudgetMicros: c.PrewarmBudgetMicros, MaxPrewarm: time.Duration(c.PrewarmMinutes) * time.Minute}
	if p.MaxConcurrency == 0 {
		p.MaxConcurrency = 2
	}
	for _, size := range c.shapeCatalog() {
		if _, ok := c.SizePools[size.ID]; !ok {
			continue
		}
		size.HourlyMicros, _ = c.sizeRate(size)
		p.Sizes = append(p.Sizes, size)
	}
	return p
}
func (c Config) shape(id string) (sizing.Size, string, bool) {
	for _, size := range c.shapeCatalog() {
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
		if c.DefaultSize != "" || len(c.SizeRates) > 0 || len(c.SizePrices) > 0 || len(c.WorkerShapes) > 0 || c.PrewarmBudgetMicros > 0 {
			return errors.New("configure SPOTCI_DEFAULT_SIZE and SPOTCI_SIZE_POOLS together")
		}
		return nil
	}
	if c.DefaultSize == "" || c.SizePools[c.DefaultSize] != c.Pool {
		return errors.New("default size must use the installation's existing worker group")
	}
	declared := map[string]bool{}
	for _, shape := range c.WorkerShapes {
		if shape.ID == "" || declared[shape.ID] || shape.VCPU < 1 || shape.MemoryMiB < 1 || shape.DiskGiB < 1 || shape.Architecture == "" || shape.ExecutionMode != "disposable_vm" {
			return errors.New("invalid or duplicate configured worker shape")
		}
		if shape.Architecture != c.WorkerShapes[0].Architecture || shape.DiskGiB != c.WorkerShapes[0].DiskGiB {
			return errors.New("adaptive worker shapes must share architecture and boot disk capacity")
		}
		declared[shape.ID] = true
	}
	for size, price := range c.SizePrices {
		if _, _, ok := c.shape(size); !ok || price.Unit != "worker-hour" || strings.TrimSpace(price.Source) == "" {
			return errors.New("configured size prices require a known shape, source and worker-hour unit")
		}
		if _, err := time.Parse(time.DateOnly, price.AsOf); err != nil {
			return errors.New("configured size prices require a rate date")
		}
		if price.USDPerUnit == nil || *price.USDPerUnit < 0 || *price.USDPerUnit >= float64(math.MaxInt64/3600)/1e6 || math.IsNaN(*price.USDPerUnit) {
			return errors.New("invalid configured worker-hour price")
		}
		if _, exists := c.SizeRates[size]; exists {
			return errors.New("configure either sourced or legacy rate per shape")
		}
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
