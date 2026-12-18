package executor

import (
	"errors"
	"fmt"
	"time"
)

const SchemaVersion = 1
const (
	Reserved = "reserved"
	Claimed  = "claimed"
	Running  = "running"
	Stopping = "stopping"
	Done     = "done"
	Stopped  = "stopped"
)

type Host struct {
	ID           string `json:"id"`
	MaxSlots     int    `json:"max_slots"`
	CPUMillis    int64  `json:"cpu_millis"`
	MemoryMiB    int64  `json:"memory_mib"`
	WorkspaceMiB int64  `json:"workspace_mib"`
}

func (h Host) valid() bool {
	return h.ID != "" && h.MaxSlots > 0 && h.CPUMillis > 0 && h.MemoryMiB > 0 && h.WorkspaceMiB > 0
}

type Identity struct {
	HostID     string `json:"host_id"`
	JobKey     string `json:"job_key"`
	Generation uint64 `json:"generation"`
}

func (i Identity) Key() string { return fmt.Sprintf("%s/%s/%d", i.HostID, i.JobKey, i.Generation) }

type Slot struct {
	Identity   Identity   `json:"identity"`
	Decision   Decision   `json:"decision"`
	Phase      string     `json:"phase"`
	RuntimeID  string     `json:"runtime_id,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Metrics    *Metrics   `json:"metrics,omitempty"`
	Canceled   bool       `json:"canceled"`
}

type Ledger struct {
	Version        int               `json:"version"`
	NextGeneration uint64            `json:"next_generation"`
	Slots          map[string]Slot   `json:"slots"`
	Jobs           map[string]string `json:"jobs"`
}

func New() Ledger {
	return Ledger{Version: SchemaVersion, Slots: map[string]Slot{}, Jobs: map[string]string{}}
}
func (l *Ledger) valid() bool { return l.Version == SchemaVersion && l.Slots != nil && l.Jobs != nil }

func (l *Ledger) occupied(host Host) (slots int, cpu, mem, workspace int64) {
	for _, slot := range l.Slots {
		if slot.Identity.HostID != host.ID || slot.Phase == Done || slot.Phase == Stopped {
			continue
		}
		slots++
		cpu += slot.Decision.Limits.CPUMillis
		mem += slot.Decision.Limits.MemoryMiB
		workspace += slot.Decision.Limits.WorkspaceMiB
	}
	return
}

// Reserve must be persisted atomically with the shared host's capacity state.
// Existing job attempts are never assigned a second slot, including after stop.
func (l *Ledger) Reserve(host Host, job Workload, policy Policy, now time.Time) (Slot, bool, error) {
	decision, err := Select(policy, job)
	if err != nil {
		return Slot{}, false, err
	}
	if decision.Kind != Container {
		return Slot{}, false, nil
	}
	if !l.valid() || !host.valid() || job.ID <= 0 || job.Attempt < 1 || decision.Kind != Container || !decision.Limits.valid() || !pinnedImage.MatchString(decision.Image) || now.IsZero() {
		return Slot{}, false, errors.New("invalid container reservation")
	}
	key := job.Key()
	if id, exists := l.Jobs[key]; exists {
		slot, ok := l.Slots[id]
		if !ok {
			return Slot{}, false, errors.New("job slot tombstone missing")
		}
		return slot, false, nil
	}
	slots, cpu, mem, workspace := l.occupied(host)
	limits := decision.Limits
	if slots >= host.MaxSlots || cpu > host.CPUMillis-limits.CPUMillis || mem > host.MemoryMiB-limits.MemoryMiB || workspace > host.WorkspaceMiB-limits.WorkspaceMiB {
		return Slot{}, false, nil
	}
	if l.NextGeneration == ^uint64(0) {
		return Slot{}, false, errors.New("container slot generation exhausted")
	}
	l.NextGeneration++
	identity := Identity{HostID: host.ID, JobKey: key, Generation: l.NextGeneration}
	slot := Slot{Identity: identity, Decision: decision, Phase: Reserved, CreatedAt: now.UTC()}
	l.Slots[identity.Key()] = slot
	l.Jobs[key] = identity.Key()
	return slot, true, nil
}
func (l *Ledger) slot(identity Identity) (Slot, bool) {
	slot, ok := l.Slots[identity.Key()]
	return slot, ok && slot.Identity == identity && l.Jobs[identity.JobKey] == identity.Key()
}

// Claim authorizes a single delivery of the in-memory JIT credential. A replay
// cannot receive that credential again; recovery uses an authorized new attempt.
func (l *Ledger) Claim(identity Identity) (Slot, bool) {
	slot, ok := l.slot(identity)
	if !ok || slot.Phase != Reserved {
		return Slot{}, false
	}
	slot.Phase = Claimed
	l.Slots[identity.Key()] = slot
	return slot, true
}

func (l *Ledger) Started(identity Identity, runtimeID string, now time.Time) bool {
	slot, ok := l.slot(identity)
	if !ok || runtimeID == "" || now.IsZero() || (slot.Phase != Claimed && slot.Phase != Stopping) {
		return false
	}
	for _, other := range l.Slots {
		if other.Identity != identity && other.Identity.HostID == identity.HostID && other.RuntimeID == runtimeID && other.Phase != Done && other.Phase != Stopped {
			return false
		}
	}
	if slot.RuntimeID != "" {
		return false
	}
	slot.RuntimeID = runtimeID
	if slot.Phase == Claimed {
		slot.Phase = Running
	}
	start := now.UTC()
	slot.StartedAt = &start
	l.Slots[identity.Key()] = slot
	return true
}

// Complete attaches only this slot's measurements. Capacity remains occupied
// until confirmed runtime, network and workspace cleanup.
func (l *Ledger) Complete(identity Identity, runtimeID string, metrics Metrics, now time.Time) bool {
	slot, ok := l.slot(identity)
	if !ok || slot.Phase != Running || slot.RuntimeID != runtimeID || !metrics.valid() || now.IsZero() {
		return false
	}
	slot.Phase = Stopping
	finish := now.UTC()
	slot.FinishedAt = &finish
	slot.Metrics = &metrics
	l.Slots[identity.Key()] = slot
	return true
}

func (l *Ledger) Stop(identity Identity, now time.Time) (Slot, bool) {
	slot, ok := l.slot(identity)
	if !ok || slot.Phase == Done || slot.Phase == Stopped || now.IsZero() {
		return Slot{}, false
	}
	if slot.Phase == Stopping && slot.Canceled {
		return slot, false
	}
	if slot.Phase == Stopping && slot.Metrics != nil {
		return slot, false
	}
	slot.Phase = Stopping
	slot.Canceled = true
	finish := now.UTC()
	slot.FinishedAt = &finish
	l.Slots[identity.Key()] = slot
	return slot, true
}

// RecordStopped attributes final measurements for a canceled slot before release.
func (l *Ledger) RecordStopped(identity Identity, runtimeID string, metrics Metrics) bool {
	slot, ok := l.slot(identity)
	if !ok || slot.Phase != Stopping || !slot.Canceled || slot.Metrics != nil || slot.RuntimeID != runtimeID || !metrics.valid() || (metrics.Outcome != "canceled" && metrics.Outcome != "interrupted") {
		return false
	}
	slot.Metrics = &metrics
	l.Slots[identity.Key()] = slot
	return true
}

func (l *Ledger) Released(identity Identity, runtimeID string) bool {
	slot, ok := l.slot(identity)
	if !ok || slot.Phase != Stopping || slot.RuntimeID != runtimeID {
		return false
	}
	slot.Phase = Done
	if slot.Canceled {
		slot.Phase = Stopped
	}
	l.Slots[identity.Key()] = slot
	return true
}
