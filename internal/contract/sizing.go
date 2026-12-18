package contract

import (
	"time"

	"github.com/q32llc/spotci/internal/sizing"
)

type SizingDecision = sizing.Decision
type SizingSize = sizing.Size

// JobSizing records the selection made when reserving capacity, the shape
// actually assigned by GitHub, and measured evidence from that exact worker.
type JobSizing struct {
	IdentityBasis       string          `json:"identity_basis,omitempty"`
	WorkloadKey         string          `json:"workload_key,omitempty"`
	RequestedSize       string          `json:"requested_size,omitempty"`
	ActualSize          string          `json:"actual_size,omitempty"`
	WorkerPool          string          `json:"worker_pool,omitempty"`
	Decision            *SizingDecision `json:"decision,omitempty"`
	NextDecision        *SizingDecision `json:"next_decision,omitempty"`
	Metrics             *WorkerMetrics  `json:"metrics,omitempty"`
	MeasurementComplete bool            `json:"measurement_complete"`
	EstimatedCostMicros *int64          `json:"estimated_cost_micros,omitempty"`
	HourlyRateMicros    *int64          `json:"hourly_rate_micros,omitempty"`
	RateSource          string          `json:"rate_source,omitempty"`
	ObservedAt          time.Time       `json:"observed_at"`
	Concurrency         int             `json:"concurrency,omitempty"`
	Missing             []string        `json:"missing"`
	PrewarmRule         string          `json:"prewarm_rule,omitempty"`
	PrewarmReason       string          `json:"prewarm_reason,omitempty"`
	ObservationSequence uint64          `json:"observation_sequence,omitempty"`
}
