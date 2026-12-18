package placement

import (
	"context"
	"errors"
	"time"
)

const (
	Pending   = "pending"
	Exhausted = "exhausted"
	Lost      = "lost"
	Gone      = "gone"
)

// Provider observations are authoritative for the identified request. A
// transport error or delayed response is never equivalent to capacity failure.
// Exhausted certifies no instance was provisioned; Gone/Lost certifies the
// instance cannot execute work. Native IDs remain opaque to the scheduler.
type Observation struct {
	Request    Request   `json:"request"`
	Status     string    `json:"status"`
	InstanceID string    `json:"instance_id,omitempty"`
	NativeURL  string    `json:"native_url,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
}

// Ensure is idempotent by Request.ID. Poll and Retire use that same request
// identity. Providers implement their own credentials, capacity APIs and native
// worker identity verification before calling claim/complete.
type Provider interface {
	Ensure(context.Context, Request) (Observation, error)
	Poll(context.Context, Request) (Observation, error)
	Retire(context.Context, Request) (Observation, error)
}

func (l *Ledger) Resolve(config Config, observation Observation) (bool, error) {
	if err := l.validate(config); err != nil {
		return false, err
	}
	request := observation.Request
	lease, record, ok := l.current(request)
	if !ok {
		return false, nil
	}
	if observation.ObservedAt.IsZero() {
		return false, errors.New("provider observation time required")
	}
	// Authoritative loss/gone for the exact generation remains terminal even
	// if the provider observed it before a local claim reached persistence.
	if observation.ObservedAt.Before(lease.ObservedAt) && observation.Status != Lost && observation.Status != Gone {
		return false, nil
	}
	if lease.InstanceID != "" && observation.InstanceID != lease.InstanceID {
		return false, nil
	}
	switch observation.Status {
	case Pending:
		// Pending after a ready or retiring observation cannot clear identity.
		if lease.Phase != Provisioning {
			return false, nil
		}
		lease.ObservedAt = observation.ObservedAt.UTC()
		l.Leases[request.ID] = lease
		return true, nil
	case Ready:
		if observation.InstanceID == "" {
			return false, errors.New("ready observation missing instance identity")
		}
		if lease.Phase == Ready || lease.Phase == Claimed {
			return false, nil
		}
		for id, other := range l.Leases {
			if id != request.ID && other.Request.Pool.Provider == request.Pool.Provider && other.Request.Pool.Location == request.Pool.Location && other.InstanceID == observation.InstanceID {
				return false, errors.New("provider instance belongs to a different lease")
			}
		}
		// A canceled request can materialize while retiring. Keep its slot
		// occupied and attach the identity for subsequent authenticated retire.
		if lease.Phase == Provisioning {
			lease.Phase = Ready
			record.Events = append(record.Events, Event{Kind: "worker_ready", At: observation.ObservedAt.UTC(), Location: request.Pool.Location, Generation: request.Generation})
		}
		lease.InstanceID = observation.InstanceID
		lease.NativeURL = observation.NativeURL
		lease.ObservedAt = observation.ObservedAt.UTC()
		l.Leases[request.ID] = lease
		l.Jobs[request.JobKey] = record
		return true, nil
	case Exhausted:
		if lease.InstanceID != "" || (lease.Phase != Provisioning && lease.Phase != Retiring) {
			return false, nil
		}
		// Only a definitive rejection releases the reservation and permits a
		// new placement generation in another location.
		previous := l.Health[request.Pool.ID]
		if previous.ObservedAt.IsZero() || !previous.ObservedAt.After(observation.ObservedAt) {
			l.Health[request.Pool.ID] = PoolHealth{Available: false, ObservedAt: observation.ObservedAt.UTC(), Reason: "provider capacity exhausted"}
		}
		record.Events = append(record.Events, Event{Kind: "capacity_exhausted", At: observation.ObservedAt.UTC(), Location: request.Pool.Location, Generation: request.Generation})
	case Lost, Gone:
		if lease.Phase == Claimed && record.Status == Executing {
			record.Status = Interrupted
		}
		kind := "worker_lost"
		if lease.Phase == Retiring {
			kind = "retired"
		}
		record.Events = append(record.Events, Event{Kind: kind, At: observation.ObservedAt.UTC(), Location: request.Pool.Location, Generation: request.Generation})
	default:
		return false, errors.New("unknown provider observation")
	}
	record.LeaseID = ""
	delete(l.Leases, request.ID)
	l.Jobs[request.JobKey] = record
	return true, nil
}
