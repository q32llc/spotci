package sizing

import (
	"errors"
	"fmt"
	"math"
	"time"
)

const burstHistoryLimit = 8

// Burst represents a completed, observed run shape. Sequence is assigned by
// the caller transactionally per workload, independently of job observations.
type Burst struct {
	Sequence        uint64    `json:"sequence"`
	RunID           int64     `json:"run_id"`
	StartedAt       time.Time `json:"started_at"`
	PeakConcurrency int       `json:"peak_concurrency"`
	Complete        bool      `json:"complete"`
}

type BurstHistory struct {
	WorkloadKey  string  `json:"workload_key"`
	LastSequence uint64  `json:"last_sequence"`
	Samples      []Burst `json:"samples"`
}

func ObserveBurst(history *BurstHistory, burst Burst) error {
	if len(history.WorkloadKey) != 64 || burst.Sequence == 0 || burst.RunID <= 0 || burst.StartedAt.IsZero() || burst.PeakConcurrency < 1 {
		return errors.New("invalid burst observation")
	}
	if burst.Sequence <= history.LastSequence {
		return nil
	}
	for _, old := range history.Samples {
		if old.RunID == burst.RunID {
			return nil
		}
	}
	if len(history.Samples) > 0 && !burst.StartedAt.After(history.Samples[len(history.Samples)-1].StartedAt) {
		return errors.New("burst histories must be chronologically ordered")
	}
	history.LastSequence = burst.Sequence
	history.Samples = append(history.Samples, burst)
	if len(history.Samples) > burstHistoryLimit {
		history.Samples = history.Samples[len(history.Samples)-burstHistoryLimit:]
	}
	return nil
}

// Reservation identifies a bounded speculative allocation. The scheduler uses
// ID as the idempotency key and retires idle workers no later than ExpiresAt.
// It must atomically reserve the budget and capacity with its fleet state.
type Reservation struct {
	ID          string    `json:"id"`
	WorkloadKey string    `json:"workload_key"`
	Size        string    `json:"size"`
	Count       int       `json:"count"`
	StartsAt    time.Time `json:"starts_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	CostMicros  int64     `json:"cost_micros"`
}

// Budget is shared across all workloads of an installation and persisted under
// the same transaction as allocation state. Reserved costs are charged up front
// conservatively, with no automatic refunds on cancellation or promotion.
type Budget struct {
	Month          string        `json:"month"`
	ReservedMicros int64         `json:"reserved_micros"`
	Reservations   []Reservation `json:"reservations"`
}

// Demand includes all occupied and already reserved slots, including from
// other workloads. Idle matching capacity can reduce the desired prewarm.
type Demand struct {
	Occupied     int `json:"occupied"`
	MatchingIdle int `json:"matching_idle"`
}

type PrewarmDecision struct {
	Rule        string       `json:"rule"`
	Reason      string       `json:"reason"`
	Reservation *Reservation `json:"reservation,omitempty"`
	SampleCount int          `json:"sample_count"`
}

func prewarmNo(rule, reason string) PrewarmDecision {
	return PrewarmDecision{Rule: rule, Reason: reason}
}

// PlanPrewarm reserves only repeatable, complete bursts observed at a stable
// cadence. It never extrapolates more slots than the smallest observed peak.
// Callers must serialize this with real demand/cap changes and persist Budget.
func PlanPrewarm(p Policy, state State, history BurstHistory, budget *Budget, demand Demand, now time.Time) (PrewarmDecision, error) {
	if err := check(p, state); err != nil {
		return PrewarmDecision{}, err
	}
	if history.WorkloadKey != state.WorkloadKey || demand.Occupied < 0 || demand.MatchingIdle < 0 || demand.MatchingIdle > demand.Occupied || now.IsZero() || budget.ReservedMicros < 0 {
		return PrewarmDecision{}, errors.New("invalid prewarm scope or allocation state")
	}
	if p.SpeculativeBudgetMicros == 0 || p.MaxPrewarm == 0 {
		return prewarmNo("disabled", "Speculative spending is disabled."), nil
	}
	if len(history.Samples) < 3 {
		return prewarmNo("insufficient_bursts", "At least three complete recurring bursts are required."), nil
	}
	samples := history.Samples[len(history.Samples)-3:]
	peak := samples[0].PeakConcurrency
	for _, sample := range samples {
		if !sample.Complete || sample.PeakConcurrency < 1 {
			return prewarmNo("incomplete_bursts", "Burst measurements are incomplete."), nil
		}
		if sample.PeakConcurrency < peak {
			peak = sample.PeakConcurrency
		}
	}
	firstGap := samples[1].StartedAt.Sub(samples[0].StartedAt)
	secondGap := samples[2].StartedAt.Sub(samples[1].StartedAt)
	if firstGap < time.Hour || firstGap > 7*24*time.Hour || secondGap < time.Hour || secondGap > 7*24*time.Hour || math.Abs(float64(firstGap-secondGap)) > float64(firstGap)*0.10 {
		return prewarmNo("irregular_bursts", "Observed bursts do not recur at a consistent cadence."), nil
	}
	predicted := samples[2].StartedAt.Add((firstGap + secondGap) / 2)
	// Use an expiry tied to the predicted burst so repeated planning cannot
	// extend idle speculation. Never prewarm after the expected start.
	if now.Before(predicted.Add(-p.MaxPrewarm)) || !now.Before(predicted) {
		return prewarmNo("outside_window", "The next recurring burst is outside the configured prewarm window."), nil
	}
	month := now.UTC().Format("2006-01")
	if budget.Month != month {
		budget.Month = month
		budget.ReservedMicros = 0
	}
	active := budget.Reservations[:0]
	for _, reservation := range budget.Reservations {
		if reservation.ExpiresAt.After(now) {
			active = append(active, reservation)
		}
	}
	budget.Reservations = active
	id := fmt.Sprintf("%s/%d", state.WorkloadKey, predicted.Unix())
	for _, reservation := range active {
		if reservation.ID == id {
			return PrewarmDecision{Rule: "already_reserved", Reason: "This burst already has an idempotent reservation.", Reservation: &reservation, SampleCount: 3}, nil
		}
	}
	count := min(peak-demand.MatchingIdle, p.MaxConcurrency-demand.Occupied)
	if count <= 0 {
		return prewarmNo("capacity_limit", "Demand and existing workers consume the permitted capacity."), nil
	}
	selected := state.Selected
	if state.Pinned != "" {
		selected = state.Pinned
	}
	size := p.Sizes[p.index(selected)]
	if size.HourlyMicros <= 0 {
		return prewarmNo("unknown_rate", "No rate estimate is configured for this allocation."), nil
	}
	seconds := int64(math.Ceil(predicted.Sub(now).Seconds()))
	// Integer USD micro-units rounded upward to avoid speculative overspend.
	cost := (size.HourlyMicros*seconds + 3599) / 3600
	available := p.SpeculativeBudgetMicros - budget.ReservedMicros
	if available < cost {
		return prewarmNo("budget_limit", "The remaining speculative allowance is insufficient."), nil
	}
	allowed := available / cost
	if int64(count) > allowed {
		count = int(allowed)
	}
	reservation := Reservation{ID: id, WorkloadKey: state.WorkloadKey, Size: selected, Count: count, StartsAt: now.UTC(), ExpiresAt: predicted.UTC(), CostMicros: cost * int64(count)}
	budget.ReservedMicros += reservation.CostMicros
	budget.Reservations = append(budget.Reservations, reservation)
	return PrewarmDecision{Rule: "recurring_burst", Reason: "Three complete recurring bursts support bounded speculative workers.", Reservation: &reservation, SampleCount: 3}, nil
}
