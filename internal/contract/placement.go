package contract

import "time"

// JobPlacement reports the durable reservation decision and verified worker
// location. An empty actual location means assignment has not been observed.
type JobPlacement struct {
	AllowedLocations   []string  `json:"allowed_locations,omitempty"`
	PreferredLocations []string  `json:"preferred_locations,omitempty"`
	RequestedLocation  string    `json:"requested_location,omitempty"`
	ActualLocation     string    `json:"actual_location,omitempty"`
	Pool               string    `json:"pool,omitempty"`
	ActualPool         string    `json:"actual_pool,omitempty"`
	Rule               string    `json:"rule,omitempty"`
	Reason             string    `json:"reason,omitempty"`
	Generation         uint64    `json:"generation,omitempty"`
	ActualGeneration   uint64    `json:"actual_generation,omitempty"`
	ObservedAt         time.Time `json:"observed_at"`
}

type RegionSummary struct {
	Location    string    `json:"location"`
	Limit       int       `json:"limit"`
	WorkerCount int       `json:"worker_count"`
	Pending     int       `json:"pending"`
	Available   bool      `json:"available"`
	Reason      string    `json:"reason,omitempty"`
	ObservedAt  time.Time `json:"observed_at"`
}
