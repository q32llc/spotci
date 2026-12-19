package contract

import "time"

// RunnerParity reports the most recent inventory attempt, including the last
// complete comparison when a subsequent read is unavailable or partial.
type RunnerParity struct {
	Status                 string                `json:"status"`
	AttemptedAt            *time.Time            `json:"attempted_at,omitempty"`
	Current                *RunnerParitySnapshot `json:"current,omitempty"`
	LastComplete           *RunnerParitySnapshot `json:"last_complete,omitempty"`
	LastCompleteAgeSeconds *int64                `json:"last_complete_age_seconds,omitempty"`
}

type RunnerParitySnapshot struct {
	ObservedAt            time.Time           `json:"observed_at"`
	WorkerProvider        string              `json:"worker_provider"`
	VMInventory           string              `json:"vm_inventory"`
	ContainerInventory    string              `json:"container_inventory"`
	PhysicalWorkers       *int                `json:"physical_workers,omitempty"`
	PhysicalTarget        *int                `json:"physical_target,omitempty"`
	PendingPhysical       *int                `json:"pending_physical,omitempty"`
	RetiringPhysical      *int                `json:"retiring_physical,omitempty"`
	ContainerHosts        *int                `json:"container_hosts,omitempty"`
	DurableWorkers        int                 `json:"durable_workers"`
	LogicalSlots          int                 `json:"logical_slots"`
	PendingVMRequests     int                 `json:"pending_vm_requests"`
	PendingRegistrations  int                 `json:"pending_registrations"`
	RetiringRegistrations int                 `json:"retiring_registrations"`
	UnclaimedWorkers      *int                `json:"unclaimed_workers,omitempty"`
	Groups                []RunnerParityGroup `json:"groups"`
	IssueCount            int                 `json:"issue_count"`
	Issues                []RunnerParityIssue `json:"issues"`
}

type RunnerParityGroup struct {
	ID           int64  `json:"id"`
	Inventory    string `json:"inventory"`
	Durable      int    `json:"durable_registrations"`
	Actual       *int   `json:"github_registrations,omitempty"`
	ExactMatches *int   `json:"exact_matches,omitempty"`
	Offline      *int   `json:"offline,omitempty"`
	Busy         *int   `json:"busy,omitempty"`
}

type RunnerParityIssue struct {
	Kind       string `json:"kind"`
	GroupID    int64  `json:"group_id,omitempty"`
	RunnerID   int64  `json:"runner_id,omitempty"`
	RunnerName string `json:"runner_name,omitempty"`
	WorkerID   string `json:"worker_id,omitempty"`
}
