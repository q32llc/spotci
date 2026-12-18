// Package placement is the transaction-friendly, provider-neutral job placement ledger.
package placement

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

const SchemaVersion = 1

type Pool struct {
	ID       string `json:"id"`
	Location string `json:"location"`
	Provider string `json:"provider"`
	Size     string `json:"size"`
	Limit    int    `json:"limit"`
}

type Config struct {
	Pools          []Pool `json:"pools"`
	AggregateLimit int    `json:"aggregate_limit"`
}

func (c Config) validate() error {
	if c.AggregateLimit < 1 || len(c.Pools) == 0 {
		return errors.New("positive aggregate capacity and a pool are required")
	}
	ids := map[string]bool{}
	for _, p := range c.Pools {
		if p.ID == "" || p.Location == "" || p.Provider == "" || p.Size == "" || p.Limit < 1 || ids[p.ID] {
			return errors.New("invalid or duplicate placement pool")
		}
		ids[p.ID] = true
	}
	return nil
}
func (c Config) pool(id string) (Pool, bool) {
	for _, p := range c.Pools {
		if p.ID == id {
			return p, true
		}
	}
	return Pool{}, false
}

type Job struct {
	ID                 int64    `json:"id"`
	Attempt            int      `json:"attempt"`
	Size               string   `json:"size"`
	AllowedLocations   []string `json:"allowed_locations,omitempty"`
	PreferredLocations []string `json:"preferred_locations,omitempty"`
}

func (j Job) Key() string { return fmt.Sprintf("%d/%d", j.ID, j.Attempt) }

func includes(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
func (j Job) allows(p Pool) bool {
	return p.Size == j.Size && (len(j.AllowedLocations) == 0 || includes(j.AllowedLocations, p.Location))
}

const (
	Waiting      = "waiting"
	Executing    = "executing"
	Completed    = "completed"
	Interrupted  = "interrupted"
	Canceled     = "canceled"
	Provisioning = "provisioning"
	Ready        = "ready"
	Claimed      = "claimed"
	Retiring     = "retiring"
)

type PoolHealth struct {
	Available  bool      `json:"available"`
	ObservedAt time.Time `json:"observed_at"`
	Reason     string    `json:"reason"`
	Recovered  bool      `json:"recovered,omitempty"`
}

type Event struct {
	Kind       string    `json:"kind"`
	At         time.Time `json:"at"`
	Location   string    `json:"location,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Generation uint64    `json:"generation,omitempty"`
}

type JobRecord struct {
	Job     Job     `json:"job"`
	Status  string  `json:"status"`
	LeaseID string  `json:"lease_id,omitempty"`
	Events  []Event `json:"events"`
}

type Request struct {
	ID         string `json:"id"`
	JobKey     string `json:"job_key"`
	Generation uint64 `json:"generation"`
	Pool       Pool   `json:"pool"`
}

type Lease struct {
	Request    Request   `json:"request"`
	Phase      string    `json:"phase"`
	InstanceID string    `json:"instance_id,omitempty"`
	NativeURL  string    `json:"native_url,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
}

type Ledger struct {
	Version        int                   `json:"version"`
	NextGeneration uint64                `json:"next_generation"`
	Jobs           map[string]JobRecord  `json:"jobs"`
	Leases         map[string]Lease      `json:"leases"`
	Health         map[string]PoolHealth `json:"health"`
}

func New(config Config) (Ledger, error) {
	if err := config.validate(); err != nil {
		return Ledger{}, err
	}
	return Ledger{Version: SchemaVersion, Jobs: map[string]JobRecord{}, Leases: map[string]Lease{}, Health: map[string]PoolHealth{}}, nil
}

func (l *Ledger) validate(config Config) error {
	if err := config.validate(); err != nil {
		return err
	}
	if l.Version != SchemaVersion || l.Jobs == nil || l.Leases == nil || l.Health == nil {
		return errors.New("invalid placement ledger")
	}
	return nil
}

func (l *Ledger) Enqueue(config Config, job Job, now time.Time) error {
	if err := l.validate(config); err != nil {
		return err
	}
	if job.ID <= 0 || job.Attempt < 1 || strings.TrimSpace(job.Size) == "" || now.IsZero() {
		return errors.New("invalid placement job")
	}
	job.AllowedLocations = append([]string(nil), job.AllowedLocations...)
	job.PreferredLocations = append([]string(nil), job.PreferredLocations...)
	if existing, ok := l.Jobs[job.Key()]; ok {
		if !reflect.DeepEqual(existing.Job, job) {
			return errors.New("queued job placement scope changed")
		}
		return nil
	}
	allowed := false
	for _, p := range config.Pools {
		if job.allows(p) {
			allowed = true
			break
		}
	}
	if !allowed {
		return errors.New("job has no allowed pool at selected size")
	}
	for _, loc := range job.PreferredLocations {
		if len(job.AllowedLocations) > 0 && !includes(job.AllowedLocations, loc) {
			return errors.New("preferred location outside allowed scope")
		}
	}
	l.Jobs[job.Key()] = JobRecord{Job: job, Status: Waiting, Events: []Event{{Kind: "queued", At: now.UTC()}}}
	return nil
}

func (l *Ledger) SetPoolHealth(config Config, id string, health PoolHealth) error {
	if err := l.validate(config); err != nil {
		return err
	}
	if _, ok := config.pool(id); !ok || health.ObservedAt.IsZero() {
		return errors.New("unknown pool or invalid health observation")
	}
	previous, exists := l.Health[id]
	if exists && !health.ObservedAt.After(previous.ObservedAt) {
		return nil
	}
	health.Recovered = exists && health.Available && (!previous.Available || previous.Recovered)
	l.Health[id] = health
	return nil
}

type Decision struct {
	Rule    string   `json:"rule"`
	Reason  string   `json:"reason"`
	Request *Request `json:"request,omitempty"`
	Replay  bool     `json:"replay,omitempty"`
}

func (l *Ledger) occupancy(pool string) int {
	count := 0
	for _, lease := range l.Leases {
		if pool == "" || lease.Request.Pool.ID == pool {
			count++
		}
	}
	return count
}

func (l *Ledger) orderedPools(config Config, job Job) []Pool {
	result := []Pool{}
	seen := map[string]bool{}
	for _, location := range job.PreferredLocations {
		for _, pool := range config.Pools {
			if pool.Location == location && job.allows(pool) && !seen[pool.ID] {
				result = append(result, pool)
				seen[pool.ID] = true
			}
		}
	}
	for _, pool := range config.Pools {
		if job.allows(pool) && !seen[pool.ID] {
			result = append(result, pool)
		}
	}
	return result
}

// Reserve creates a durable lease before the caller invokes a provider. All
// pending, ready, claimed, and retiring leases occupy capacity. Call under the
// same datastore transaction as the scheduler's global capacity state.
func (l *Ledger) Reserve(config Config, key string, now time.Time) (Decision, error) {
	if err := l.validate(config); err != nil {
		return Decision{}, err
	}
	record, ok := l.Jobs[key]
	if !ok || now.IsZero() {
		return Decision{}, errors.New("unknown job or observation time")
	}
	if record.LeaseID != "" {
		lease, exists := l.Leases[record.LeaseID]
		if !exists {
			return Decision{}, errors.New("job lease missing")
		}
		if record.Status == Waiting && lease.Phase == Provisioning {
			return Decision{Rule: "reserved", Reason: "Provisioning already reserved", Request: &lease.Request, Replay: true}, nil
		}
		return Decision{Rule: "already_allocated", Reason: "Job already has an occupied lease"}, nil
	}
	if record.Status != Waiting {
		return Decision{Rule: "terminal", Reason: "Only waiting jobs can be placed"}, nil
	}
	if l.occupancy("") >= config.AggregateLimit {
		return Decision{Rule: "aggregate_limit", Reason: "Aggregate worker capacity is occupied"}, nil
	}
	pools := l.orderedPools(config, record.Job)
	blocked := []string{}
	for i, pool := range pools {
		if health, exists := l.Health[pool.ID]; exists && !health.Available {
			blocked = append(blocked, pool.Location+" unavailable")
			continue
		}
		if l.occupancy(pool.ID) >= pool.Limit {
			blocked = append(blocked, pool.Location+" at capacity")
			continue
		}
		if l.NextGeneration == ^uint64(0) {
			return Decision{}, errors.New("placement generation exhausted")
		}
		l.NextGeneration++
		request := Request{ID: fmt.Sprintf("%s/%d", key, l.NextGeneration), JobKey: key, Generation: l.NextGeneration, Pool: pool}
		l.Leases[request.ID] = Lease{Request: request, Phase: Provisioning, ObservedAt: now.UTC()}
		record.LeaseID = request.ID
		rule, reason := "preferred_location", "Selected the first permitted location with available capacity"
		if health, exists := l.Health[pool.ID]; exists && health.Recovered && i == 0 {
			rule, reason = "preferred_location_recovered", "Preferred location recovered from capacity exhaustion"
			health.Recovered = false
			l.Health[pool.ID] = health
		}
		if i > 0 {
			rule = "regional_failover"
			reason = strings.Join(blocked, "; ")
		}
		record.Events = append(record.Events, Event{Kind: rule, At: now.UTC(), Location: pool.Location, Reason: reason, Generation: request.Generation})
		l.Jobs[key] = record
		return Decision{Rule: rule, Reason: reason, Request: &request}, nil
	}
	reason := "No capacity in permitted locations"
	if len(blocked) > 0 {
		reason = strings.Join(blocked, "; ")
	}
	return Decision{Rule: "allowed_locations_unavailable", Reason: reason}, nil
}

func (l *Ledger) current(request Request) (Lease, JobRecord, bool) {
	lease, ok := l.Leases[request.ID]
	if !ok || lease.Request != request {
		return Lease{}, JobRecord{}, false
	}
	record, ok := l.Jobs[request.JobKey]
	if !ok || record.LeaseID != request.ID {
		return Lease{}, JobRecord{}, false
	}
	return lease, record, true
}

// Claim is a one-time authorization transition. A repeated request returns
// false, even from the same worker; a JIT credential must not be issued twice.
func (l *Ledger) Claim(request Request, instance string, now time.Time) (bool, error) {
	lease, record, ok := l.current(request)
	if !ok || instance == "" || now.IsZero() || lease.InstanceID != instance || lease.Phase != Ready || record.Status != Waiting || now.Before(lease.ObservedAt) {
		return false, nil
	}
	lease.Phase = Claimed
	lease.ObservedAt = now.UTC()
	record.Status = Executing
	record.Events = append(record.Events, Event{Kind: "running", At: now.UTC(), Location: lease.Request.Pool.Location, Generation: request.Generation})
	l.Leases[request.ID] = lease
	l.Jobs[request.JobKey] = record
	return true, nil
}

func (l *Ledger) Complete(request Request, instance string, now time.Time) (bool, error) {
	lease, record, ok := l.current(request)
	if !ok || lease.InstanceID != instance || lease.Phase != Claimed || record.Status != Executing || now.IsZero() || now.Before(lease.ObservedAt) {
		return false, nil
	}
	record.Status = Completed
	lease.Phase = Retiring
	lease.ObservedAt = now.UTC()
	record.Events = append(record.Events, Event{Kind: "finished", At: now.UTC(), Location: request.Pool.Location, Generation: request.Generation})
	l.Leases[request.ID] = lease
	l.Jobs[request.JobKey] = record
	return true, nil
}

func (l *Ledger) Cancel(key string, now time.Time) (*Request, error) {
	record, ok := l.Jobs[key]
	if !ok || now.IsZero() {
		return nil, errors.New("unknown job or invalid cancellation time")
	}
	if record.Status == Completed || record.Status == Interrupted {
		return nil, nil
	}
	if record.Status != Canceled {
		record.Status = Canceled
		record.Events = append(record.Events, Event{Kind: "canceled", At: now.UTC()})
	}
	l.Jobs[key] = record
	if record.LeaseID == "" {
		return nil, nil
	}
	lease, ok := l.Leases[record.LeaseID]
	if !ok {
		return nil, errors.New("job lease missing")
	}
	lease.Phase = Retiring
	l.Leases[record.LeaseID] = lease
	return &lease.Request, nil
}
