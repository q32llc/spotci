package contract

import "time"

const (
	FleetPath   = "/v1/fleet"
	JobListPath = "/v1/jobs"
	RunnersPath = "/v1/runners"
	PoolsPath   = "/v1/pools"
)

type JobSummary struct {
	ID              int64          `json:"id"`
	InstallationID  int64          `json:"installation_id"`
	Repository      string         `json:"repository"`
	RunID           int64          `json:"run_id"`
	Attempt         int            `json:"attempt"`
	SHA             string         `json:"sha"`
	Ref             string         `json:"ref,omitempty"`
	Name            string         `json:"name"`
	Status          string         `json:"status"`
	Conclusion      string         `json:"conclusion,omitempty"`
	CancelRequested bool           `json:"cancel_requested,omitempty"`
	Outcome         string         `json:"outcome,omitempty"`
	Recovery        *Recovery      `json:"recovery,omitempty"`
	Sizing          *JobSizing     `json:"sizing,omitempty"`
	Placement       *JobPlacement  `json:"placement,omitempty"`
	WorkflowID      int64          `json:"workflow_id,omitempty"`
	WorkflowBlobSHA string         `json:"workflow_blob_sha,omitempty"`
	Workflow        string         `json:"workflow,omitempty"`
	GitHubURL       string         `json:"github_url"`
	RunnerID        int64          `json:"runner_id,omitempty"`
	RunnerName      string         `json:"runner_name,omitempty"`
	InstanceID      string         `json:"instance_id,omitempty"`
	Generation      int64          `json:"generation,omitempty"`
	Pool            string         `json:"pool"`
	QueuedAt        *time.Time     `json:"queued_at,omitempty"`
	StartedAt       *time.Time     `json:"started_at,omitempty"`
	FinishedAt      *time.Time     `json:"finished_at,omitempty"`
	WaitSeconds     *int64         `json:"wait_seconds,omitempty"`
	ObservedAt      *time.Time     `json:"observed_at,omitempty"`
	ConsoleURL      string         `json:"console_url"`
	Execution       *ExecutionInfo `json:"execution,omitempty"`
}

type Pool struct {
	ID                        string          `json:"id"`
	Limit                     int             `json:"limit"`
	BaseLimit                 int             `json:"base_limit"`
	DefaultSize               string          `json:"default_size,omitempty"`
	ConfiguredSizes           []SizingSize    `json:"configured_sizes,omitempty"`
	Locations                 []RegionSummary `json:"locations,omitempty"`
	SpeculativeBudgetMicros   int64           `json:"speculative_budget_micros"`
	SpeculativeReservedMicros int64           `json:"speculative_reserved_micros"`
	WarmWorkers               int             `json:"warm_workers"`
	HardLimit                 int             `json:"hard_limit"`
	Paused                    bool            `json:"paused"`
	Version                   int64           `json:"version"`
	ScaleExpiresAt            *time.Time      `json:"scale_expires_at,omitempty"`
	Running                   int             `json:"running"`
	Queued                    int             `json:"queued"`
	ContainerSlots            int             `json:"container_slots"`
	ContainerSlotLimit        int             `json:"container_slot_limit"`
	WorkerCount               int             `json:"worker_count"`
	ObservedAt                time.Time       `json:"observed_at"`
	SourceObservedAt          *time.Time      `json:"source_observed_at,omitempty"`
	ConsoleURL                string          `json:"console_url"`
}

type Runner struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	InstanceID  string    `json:"instance_id"`
	Generation  int64     `json:"generation"`
	Phase       string    `json:"phase"`
	Draining    bool      `json:"draining"`
	MachineType string    `json:"machine_type,omitempty"`
	Location    string    `json:"location,omitempty"`
	WorkerPool  string    `json:"worker_pool,omitempty"`
	JobID       int64     `json:"job_id,omitempty"`
	ObservedAt  time.Time `json:"observed_at"`
	Pool        string    `json:"pool"`
	Events      []Event   `json:"events"`
	ConsoleURL  string    `json:"console_url"`
}

type Explanation struct {
	ObservedAt time.Time  `json:"observed_at"`
	Job        JobSummary `json:"job"`
	Pool       Pool       `json:"pool"`
	Reason     string     `json:"reason"`
	Message    string     `json:"message"`
	NextStep   string     `json:"next_step"`
	Evidence   []Event    `json:"evidence"`
	Missing    []string   `json:"missing"`
}

type FleetSummary struct {
	RunnerParity   RunnerParity  `json:"runner_parity"`
	ObservedAt     time.Time     `json:"observed_at"`
	Health         string        `json:"health"`
	Project        string        `json:"project"`
	InstallationID int64         `json:"installation_id"`
	Pool           Pool          `json:"pool"`
	Running        int           `json:"running"`
	Queued         int           `json:"queued"`
	OldestWaiting  *JobSummary   `json:"oldest_waiting,omitempty"`
	Recent         []JobSummary  `json:"recent"`
	Attention      []Explanation `json:"attention"`
}

type JobPage struct {
	ObservedAt time.Time    `json:"observed_at"`
	Jobs       []JobSummary `json:"jobs"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

type RunnerPage struct {
	ObservedAt time.Time `json:"observed_at"`
	Runners    []Runner  `json:"runners"`
	NextCursor string    `json:"next_cursor,omitempty"`
}

type PoolPage struct {
	ObservedAt time.Time `json:"observed_at"`
	Pools      []Pool    `json:"pools"`
}
