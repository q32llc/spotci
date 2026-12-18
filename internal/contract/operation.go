package contract

import "time"

const (
	ScalePool            = "scale_pool"
	PausePool            = "pause_pool"
	ResumePool           = "resume_pool"
	DrainRunner          = "drain_runner"
	CancelRun            = "cancel_run"
	PinSize              = "pin_size"
	UndoSize             = "undo_size"
	AutoSize             = "auto_size"
	OperationPreviewPath = "/v1/operations/preview"
	OperationCommitPath  = "/v1/operations/commit"
	OperationsPath       = "/v1/operations/"
	AuditPath            = "/v1/audit"
	ActorHeader          = "X-SpotCI-Actor"
	ScopeHeader          = "X-SpotCI-Scope"
	WriteScope           = "spotci.write"
)

var OperationKinds = []string{ScalePool, PausePool, ResumePool, DrainRunner, CancelRun, PinSize, UndoSize, AutoSize}

type OperationPreview struct {
	Kind            string `json:"kind"`
	Target          string `json:"target"`
	Limit           int    `json:"limit,omitempty"`
	DurationSeconds int    `json:"duration_seconds,omitempty"`
	Generation      int64  `json:"generation,omitempty"`
	Size            string `json:"size,omitempty"`
}

type OperationCommit struct {
	IntentID       string `json:"intent_id"`
	IdempotencyKey string `json:"idempotency_key"`
	Confirm        bool   `json:"confirm"`
}

type Operation struct {
	OperationPreview
	ID             string          `json:"id"`
	Actor          string          `json:"actor"`
	Project        string          `json:"project"`
	InstallationID int64           `json:"installation_id"`
	Status         string          `json:"status"`
	CreatedAt      time.Time       `json:"created_at"`
	ExpiresAt      time.Time       `json:"expires_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
	ScaleExpiresAt *time.Time      `json:"scale_expires_at,omitempty"`
	AffectedJobs   []int64         `json:"affected_jobs"`
	Message        string          `json:"message"`
	Version        int64           `json:"version"`
	SizingDecision *SizingDecision `json:"sizing_decision,omitempty"`
}

type OperationAudit struct {
	ID          string    `json:"id"`
	OperationID string    `json:"operation_id"`
	Actor       string    `json:"actor"`
	Kind        string    `json:"kind"`
	At          time.Time `json:"at"`
	Status      string    `json:"status"`
	Message     string    `json:"message"`
}

type AuditPage struct {
	Events     []OperationAudit `json:"events"`
	NextCursor string           `json:"next_cursor,omitempty"`
	ObservedAt time.Time        `json:"observed_at"`
}
