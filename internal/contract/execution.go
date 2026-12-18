package contract

import "time"

const ContainerWorkerPath = "/v1/container/events"

type ExecutionInfo struct {
	Mode                 string `json:"mode"`
	Reason               string `json:"reason"`
	RouteLabel           string `json:"route_label,omitempty"`
	SlotID               string `json:"slot_id,omitempty"`
	HostID               string `json:"host_id,omitempty"`
	Generation           uint64 `json:"generation,omitempty"`
	CPULimitMillis       int64  `json:"cpu_limit_millis,omitempty"`
	MemoryLimitMiB       int64  `json:"memory_limit_mib,omitempty"`
	CPUTimeMillis        int64  `json:"cpu_time_millis,omitempty"`
	PeakMemoryMiB        int64  `json:"peak_memory_mib,omitempty"`
	DurationMillis       int64  `json:"duration_millis,omitempty"`
	EstimatedCostMicros  int64  `json:"estimated_cost_micros,omitempty"`
	CostAssumption       string `json:"cost_assumption,omitempty"`
	MeasurementsComplete bool   `json:"measurements_complete"`
	Outcome              string `json:"outcome,omitempty"`
}

type ContainerIdentity struct {
	HostID     string `json:"host_id"`
	JobKey     string `json:"job_key"`
	Generation uint64 `json:"generation"`
}

type ContainerAssignment struct {
	Identity     ContainerIdentity `json:"identity"`
	Image        string            `json:"image"`
	CPUMillis    int64             `json:"cpu_millis"`
	MemoryMiB    int64             `json:"memory_mib"`
	PIDs         int64             `json:"pids"`
	WorkspaceMiB int64             `json:"workspace_mib"`
}

type ContainerMetrics struct {
	CPUTimeMillis  int64     `json:"cpu_time_millis"`
	PeakMemoryMiB  int64     `json:"peak_memory_mib"`
	DurationMillis int64     `json:"duration_millis"`
	Complete       bool      `json:"complete"`
	Outcome        string    `json:"outcome"`
	MeasuredAt     time.Time `json:"measured_at"`
}

type ContainerEvent struct {
	InstanceID   string              `json:"instance_id"`
	InstanceName string              `json:"instance_name"`
	Kind         string              `json:"kind"`
	Identity     *ContainerIdentity  `json:"identity,omitempty"`
	RuntimeID    string              `json:"runtime_id,omitempty"`
	Metrics      *ContainerMetrics   `json:"metrics,omitempty"`
	KnownSlots   []ContainerIdentity `json:"known_slots,omitempty"`
}

type ContainerResponse struct {
	Action     string               `json:"action"`
	Assignment *ContainerAssignment `json:"assignment,omitempty"`
	JIT        string               `json:"jit,omitempty"`
	RunnerName string               `json:"runner_name,omitempty"`
}
