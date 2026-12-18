// Package executor selects and isolates opt-in trusted container workloads.
package executor

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const VM = "disposable_vm"
const Container = "container"

var pinnedImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]+@sha256:[a-f0-9]{64}$`)

type Resources struct {
	CPUMillis    int64 `json:"cpu_millis"`
	MemoryMiB    int64 `json:"memory_mib"`
	PIDs         int64 `json:"pids"`
	WorkspaceMiB int64 `json:"workspace_mib"`
}

func (r Resources) valid() bool {
	return r.CPUMillis > 0 && r.CPUMillis <= 1000000 && r.MemoryMiB >= 128 && r.MemoryMiB <= 10000000 && r.PIDs >= 32 && r.PIDs <= 65536 && r.WorkspaceMiB >= 64 && r.WorkspaceMiB <= 1048576 && r.WorkspaceMiB <= r.MemoryMiB-64
}

type Workload struct {
	ID         int64  `json:"id"`
	Attempt    int    `json:"attempt"`
	Repository string `json:"repository"`
	Workflow   string `json:"workflow"`
	Job        string `json:"job"`
	Variant    string `json:"variant"`
	// Trusted and capability analysis are supplied by the authorized admission
	// layer, not by arbitrary labels, job names, or workflow-provided inputs.
	Trusted               bool `json:"trusted"`
	OptIn                 bool `json:"opt_in"`
	CapabilitiesKnown     bool `json:"capabilities_known"`
	Docker                bool `json:"docker"`
	Privileged            bool `json:"privileged"`
	Services              bool `json:"services"`
	DeploymentCredentials bool `json:"deployment_credentials"`
	Unsupported           bool `json:"unsupported"`
}

func (w Workload) Key() string { return fmt.Sprintf("%d/%d", w.ID, w.Attempt) }

type Approval struct {
	Repository string    `json:"repository"`
	Workflow   string    `json:"workflow"`
	Job        string    `json:"job"`
	Variant    string    `json:"variant"`
	Image      string    `json:"image"`
	Limits     Resources `json:"limits"`
}

type Policy struct {
	Enabled   bool       `json:"enabled"`
	Approvals []Approval `json:"approvals"`
}

type Decision struct {
	Kind   string    `json:"kind"`
	Reason string    `json:"reason"`
	Image  string    `json:"image,omitempty"`
	Limits Resources `json:"limits"`
}

func Select(policy Policy, job Workload) (Decision, error) {
	if job.ID <= 0 || job.Attempt < 1 || job.Repository == "" || job.Workflow == "" || job.Job == "" || job.Variant == "" {
		return Decision{}, errors.New("versioned job scope is required")
	}
	vm := func(reason string) (Decision, error) { return Decision{Kind: VM, Reason: reason}, nil }
	switch {
	case !policy.Enabled || !job.OptIn:
		return vm("Disposable VM is the default executor.")
	case !job.Trusted:
		return vm("Container execution requires a trusted, approved workload.")
	case !job.CapabilitiesKnown:
		return vm("Workload capabilities could not be verified.")
	case job.Docker:
		return vm("Docker workloads require a disposable VM.")
	case job.Privileged:
		return vm("Privileged operations require a disposable VM.")
	case job.Services:
		return vm("Service containers require a disposable VM.")
	case job.DeploymentCredentials:
		return vm("Deployment credentials require a disposable VM.")
	case job.Unsupported:
		return vm("This workload requires capabilities unavailable in isolated containers.")
	}
	var selected *Approval
	for i := range policy.Approvals {
		approval := &policy.Approvals[i]
		if strings.EqualFold(approval.Repository, job.Repository) && approval.Workflow == job.Workflow && approval.Job == job.Job && approval.Variant == job.Variant {
			if selected != nil {
				return Decision{}, errors.New("duplicate container workload approval")
			}
			selected = approval
		}
	}
	if selected == nil {
		return vm("This workload revision has no container approval.")
	}
	if !pinnedImage.MatchString(selected.Image) || !selected.Limits.valid() {
		return Decision{}, errors.New("container approval requires a digest-pinned image and resource limits")
	}
	return Decision{Kind: Container, Reason: "The trusted workload revision is approved for an isolated container slot.", Image: selected.Image, Limits: selected.Limits}, nil
}

type Metrics struct {
	Duration      time.Duration `json:"duration"`
	CPUMillis     int64         `json:"cpu_millis"`
	PeakMemoryMiB int64         `json:"peak_memory_mib"`
	CostMicros    int64         `json:"cost_micros"`
	Complete      bool          `json:"complete"`
	Outcome       string        `json:"outcome"`
}

func (m Metrics) valid() bool {
	switch m.Outcome {
	case "success", "failure", "canceled", "interrupted", "memory_failure", "unknown":
	default:
		return false
	}
	return m.Duration >= 0 && m.CPUMillis >= 0 && m.PeakMemoryMiB >= 0 && m.CostMicros >= 0 && m.Outcome != "" && (!m.Complete || m.Duration > 0)
}
