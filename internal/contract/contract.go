// Package contract defines the versioned wire formats shared by SpotCI services.
package contract

import "time"

const (
	HealthPath    = "/health"
	WebhookPath   = "/webhooks/github"
	ReconcilePath = "/reconcile"
	WorkerPath    = "/v1/worker/events"
	JobsPath      = "/v1/jobs/"
)

type Event struct {
	Kind   string    `json:"kind"`
	At     time.Time `json:"at"`
	Source string    `json:"source"`
	Detail string    `json:"detail,omitempty"`
}

type Job struct {
	ID                     int64          `json:"id"`
	InstallationID         int64          `json:"installation_id"`
	Repository             string         `json:"repository"`
	RunID                  int64          `json:"run_id"`
	Attempt                int            `json:"attempt"`
	SHA                    string         `json:"sha"`
	Name                   string         `json:"name"`
	Ref                    string         `json:"ref,omitempty"`
	ObservedAt             *time.Time     `json:"observed_at,omitempty"`
	Status                 string         `json:"status"`
	Conclusion             string         `json:"conclusion,omitempty"`
	CancelRequested        bool           `json:"cancel_requested,omitempty"`
	Outcome                string         `json:"outcome,omitempty"`
	Recovery               *Recovery      `json:"recovery,omitempty"`
	Sizing                 *JobSizing     `json:"sizing,omitempty"`
	Placement              *JobPlacement  `json:"placement,omitempty"`
	WorkflowID             int64          `json:"workflow_id,omitempty"`
	WorkflowBlobSHA        string         `json:"workflow_blob_sha,omitempty"`
	WorkflowBlobChecked    bool           `json:"workflow_blob_checked,omitempty"`
	Workflow               string         `json:"workflow,omitempty"`
	GitHubURL              string         `json:"github_url"`
	RunnerID               int64          `json:"runner_id,omitempty"`
	RunnerName             string         `json:"runner_name,omitempty"`
	RunnerIdentityObserved bool           `json:"runner_identity_observed,omitempty"`
	RunnerIdentityConflict bool           `json:"runner_identity_conflict,omitempty"`
	InstanceID             string         `json:"instance_id,omitempty"`
	Generation             int64          `json:"generation,omitempty"`
	Events                 []Event        `json:"events"`
	Labels                 []string       `json:"labels,omitempty"`
	Execution              *ExecutionInfo `json:"execution,omitempty"`
}

type WorkerEvent struct {
	InstanceID   string         `json:"instance_id"`
	InstanceName string         `json:"instance_name"`
	Generation   int64          `json:"generation"`
	Kind         string         `json:"kind"` // boot, claim, heartbeat, exit, interrupted
	Metrics      *WorkerMetrics `json:"metrics,omitempty"`
}

// WorkerMetrics is a bounded cgroup observation for the disposable worker's
// runner process group. Partial samples are evidence, never sizing decisions.
type WorkerMetrics struct {
	MeasuredAt       time.Time `json:"measured_at"`
	DurationMillis   int64     `json:"duration_millis"`
	CPUTimeMicros    uint64    `json:"cpu_time_micros"`
	PeakMemoryBytes  uint64    `json:"peak_memory_bytes"`
	MemoryLimitBytes uint64    `json:"memory_limit_bytes"`
	VCPU             int       `json:"vcpu"`
	OOMKills         uint64    `json:"oom_kills"`
	Complete         bool      `json:"complete"`
}

type WorkerResponse struct {
	Generation int64  `json:"generation"`
	Action     string `json:"action"` // wait, run, retire
	JIT        string `json:"jit,omitempty"`
	RunnerName string `json:"runner_name,omitempty"`
}

// Recovery describes an observed job-specific recovery attempt.
type Recovery struct {
	Status       string `json:"status"`
	RetryAttempt int    `json:"retry_attempt,omitempty"`
	// RerunJobIDs preserves the original wire meaning: all job metadata IDs
	// reported for the GitHub attempt, including carried-forward results.
	RerunJobIDs []int64              `json:"rerun_job_ids,omitempty"`
	Attribution *RecoveryAttribution `json:"attribution,omitempty"`
	ObservedAt  time.Time            `json:"observed_at"`
	Message     string               `json:"message"`
}

// RecoveryAttribution separates GitHub attempt metadata from observed executions.
// An unresolved row cannot establish whether a job executed again.
type RecoveryAttribution struct {
	Status               string  `json:"status"` // complete, partial, unclassified
	AttemptJobIDs        []int64 `json:"attempt_job_ids"`
	ExecutedJobIDs       []int64 `json:"executed_job_ids"`
	CarriedForwardJobIDs []int64 `json:"carried_forward_job_ids"`
	UnresolvedJobIDs     []int64 `json:"unresolved_job_ids"`
}
