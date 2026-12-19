package platform

import (
	"strings"
	"testing"

	"github.com/q32llc/spotci/internal/cost"
)

func TestProviderShapeAndRateInputs(t *testing.T) {
	price := 0.0525
	config := Config{WorkerProvider: "aws", Region: "us-east-1", Pool: "pool-small", DefaultSize: "small", MaxCapacity: 2,
		SizePools: map[string]string{"small": "pool-small", "large": "pool-large"},
		WorkerShapes: []WorkerShape{
			{ID: "small", VCPU: 2, MemoryMiB: 4096, Architecture: "x86_64", DiskGiB: 30, ExecutionMode: "disposable_vm"},
			{ID: "large", VCPU: 4, MemoryMiB: 8192, Architecture: "x86_64", DiskGiB: 30, ExecutionMode: "disposable_vm"},
		},
		SizePrices: map[string]cost.Rate{"small": {USDPerUnit: &price, Unit: "worker-hour", Source: "regional rate plus disk/IP", AsOf: "2026-12-18"}},
	}
	if err := validateSizingConfig(config); err != nil {
		t.Fatal(err)
	}
	shape, source, ok := config.shape("small")
	if !ok || shape.HourlyMicros != 52500 || !strings.Contains(source, "2026-12-18") {
		t.Fatalf("incorrect sourced shape: %+v %s", shape, source)
	}
	shape, source, ok = config.shape("large")
	if !ok || shape.HourlyMicros != 0 || source != unknownRateSource {
		t.Fatal("missing regional rate was guessed")
	}
	config.WorkerShapes = nil
	if err := validateSizingConfig(config); err == nil {
		t.Fatal("aws inherited GCP shape catalog")
	}
}
