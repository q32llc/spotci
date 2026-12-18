// Package sizing makes bounded, explainable decisions for future worker allocations.
package sizing

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const SchemaVersion = 1
const historyLimit = 20
const minimumSamples = 5
const trialSamples = 3

// Variant is an explicit fingerprint of material inputs such as matrix values,
// architecture, executor, workflow definition and dependency workload shape.
// The scheduler must avoid merging distinct variants into the same history.
type Workload struct {
	SchemaVersion int    `json:"schema_version"`
	Repository    string `json:"repository"`
	Workflow      string `json:"workflow"`
	Job           string `json:"job"`
	Variant       string `json:"variant"`
}

func (w Workload) Key() (string, error) {
	if w.SchemaVersion != SchemaVersion || strings.TrimSpace(w.Repository) == "" || strings.TrimSpace(w.Workflow) == "" || strings.TrimSpace(w.Job) == "" || strings.TrimSpace(w.Variant) == "" {
		return "", errors.New("versioned repository, workflow, job and variant are required")
	}
	w.Repository = strings.ToLower(w.Repository)
	encoded, err := json.Marshal(w)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

type Size struct {
	ID           string `json:"id"`
	VCPU         int    `json:"vcpu"`
	MemoryMiB    int64  `json:"memory_mib"`
	HourlyMicros int64  `json:"hourly_micros"`
}

type Policy struct {
	// Sizes are ordered by increasing capacity; only these sizes are allowed.
	Sizes                   []Size        `json:"sizes"`
	Default                 string        `json:"default"`
	MaxConcurrency          int           `json:"max_concurrency"`
	SpeculativeBudgetMicros int64         `json:"speculative_budget_micros"`
	MaxPrewarm              time.Duration `json:"max_prewarm"`
}

func (p Policy) validate() error {
	if len(p.Sizes) == 0 || p.MaxConcurrency < 1 || p.SpeculativeBudgetMicros < 0 || p.MaxPrewarm < 0 || p.MaxPrewarm > 30*time.Minute {
		return errors.New("invalid sizing limits")
	}
	seen := map[string]bool{}
	var previous Size
	for _, size := range p.Sizes {
		if size.ID == "" || seen[size.ID] || size.VCPU < 1 || size.MemoryMiB < 1 || size.HourlyMicros < 0 || size.HourlyMicros > math.MaxInt64/3600 || size.MemoryMiB > math.MaxInt64/10 {
			return errors.New("invalid or duplicate size")
		}
		if previous.ID != "" && (size.VCPU < previous.VCPU || size.MemoryMiB < previous.MemoryMiB || size.HourlyMicros > 0 && previous.HourlyMicros > 0 && size.HourlyMicros < previous.HourlyMicros || (size.VCPU == previous.VCPU && size.MemoryMiB == previous.MemoryMiB)) {
			return errors.New("sizes must increase in capacity and cost")
		}
		seen[size.ID] = true
		previous = size
	}
	if !seen[p.Default] {
		return errors.New("default size is outside allowed range")
	}
	return nil
}

func (p Policy) index(id string) int {
	for i, size := range p.Sizes {
		if size.ID == id {
			return i
		}
	}
	return -1
}

const (
	Success       = "success"
	MemoryFailure = "memory_failure"
	TestFailure   = "test_failure"
	InfraFailure  = "infrastructure_failure"
	Canceled      = "canceled"
	Unknown       = "unknown"
)

// Sequence is a monotonic, transactionally assigned ingestion sequence per
// workload. Retries use the same sequence. Concurrent completion order need
// not match job start order. Complete certifies all metrics were observed.
type Observation struct {
	Sequence      uint64        `json:"sequence"`
	JobID         int64         `json:"job_id"`
	Attempt       int           `json:"attempt"`
	Size          string        `json:"size"`
	FinishedAt    time.Time     `json:"finished_at"`
	CPUCoreMillis int64         `json:"cpu_core_millis"`
	PeakMemoryMiB int64         `json:"peak_memory_mib"`
	Duration      time.Duration `json:"duration"`
	Queue         time.Duration `json:"queue"`
	Concurrency   int           `json:"concurrency"`
	CostMicros    int64         `json:"cost_micros"`
	Complete      bool          `json:"complete"`
	Outcome       string        `json:"outcome"`
}

func (o Observation) validate(p Policy) error {
	if o.Sequence == 0 || o.JobID <= 0 || o.Attempt < 1 || p.index(o.Size) < 0 || o.FinishedAt.IsZero() || o.Duration < 0 || o.Queue < 0 || o.CPUCoreMillis < 0 || o.PeakMemoryMiB < 0 || o.CostMicros < 0 || o.Concurrency < 0 {
		return errors.New("invalid workload observation")
	}
	switch o.Outcome {
	case Success, MemoryFailure, TestFailure, InfraFailure, Canceled, Unknown:
	default:
		return errors.New("unknown outcome")
	}
	if o.Complete && (o.Duration < time.Millisecond || o.Concurrency < 1 || o.PeakMemoryMiB <= 0 || p.Sizes[p.index(o.Size)].HourlyMicros > 0 && o.CostMicros <= 0) {
		return errors.New("complete observation requires duration, memory, concurrency and cost")
	}
	return nil
}

type Trial struct {
	Previous           string        `json:"previous"`
	BaselineDuration   time.Duration `json:"baseline_duration"`
	BaselineCostMicros int64         `json:"baseline_cost_micros"`
	Successes          int           `json:"successes"`
}

type State struct {
	Version      int           `json:"version"`
	WorkloadKey  string        `json:"workload_key"`
	Selected     string        `json:"selected"`
	Pinned       string        `json:"pinned,omitempty"`
	Previous     string        `json:"previous,omitempty"`
	Trial        *Trial        `json:"trial,omitempty"`
	History      []Observation `json:"history"`
	LastSequence uint64        `json:"last_sequence"`
	LearnAfter   uint64        `json:"learn_after"`
	LastDecision Decision      `json:"last_decision"`
}

type Evidence struct {
	Samples          int           `json:"samples"`
	CompleteSamples  int           `json:"complete_samples"`
	MemoryFailures   int           `json:"memory_failures"`
	PeakMemoryMiB    int64         `json:"peak_memory_mib"`
	AverageCPUCores  float64       `json:"average_cpu_cores"`
	MedianDuration   time.Duration `json:"median_duration"`
	MedianQueue      time.Duration `json:"median_queue"`
	MedianCostMicros int64         `json:"median_cost_micros"`
	HourlyMicros     int64         `json:"hourly_micros"`
	Confidence       string        `json:"confidence"`
}

type Decision struct {
	WorkloadKey string   `json:"workload_key"`
	Size        Size     `json:"size"`
	Previous    string   `json:"previous,omitempty"`
	Rule        string   `json:"rule"`
	Reason      string   `json:"reason"`
	Changed     bool     `json:"changed"`
	Evidence    Evidence `json:"evidence"`
}

func New(p Policy, workload Workload) (State, error) {
	if err := p.validate(); err != nil {
		return State{}, err
	}
	key, err := workload.Key()
	if err != nil {
		return State{}, err
	}
	state := State{Version: SchemaVersion, WorkloadKey: key, Selected: p.Default, History: []Observation{}}
	state.LastDecision = decision(p, state, "cold_start", "Using the default size until complete observations are available.", "", false, Evidence{Confidence: "low"})
	return state, nil
}

func check(p Policy, s State) error {
	if err := p.validate(); err != nil {
		return err
	}
	if s.Version != SchemaVersion || len(s.WorkloadKey) != 64 || p.index(s.Selected) < 0 || (s.Pinned != "" && p.index(s.Pinned) < 0) {
		return errors.New("invalid persisted sizing state or selected size outside current limits")
	}
	return nil
}

func decision(p Policy, s State, rule, reason, previous string, changed bool, evidence Evidence) Decision {
	selected := s.Selected
	if s.Pinned != "" {
		selected = s.Pinned
	}
	size := p.Sizes[p.index(selected)]
	evidence.HourlyMicros = size.HourlyMicros
	return Decision{WorkloadKey: s.WorkloadKey, Size: size, Previous: previous, Rule: rule, Reason: reason, Changed: changed, Evidence: evidence}
}

// Select returns the latest persisted choice for a future allocation; it never
// resizes an already-running worker.
func Select(p Policy, state State) (Decision, error) {
	if err := check(p, state); err != nil {
		return Decision{}, err
	}
	return decision(p, state, state.LastDecision.Rule, state.LastDecision.Reason, state.LastDecision.Previous, false, state.LastDecision.Evidence), nil
}

func setDecision(p Policy, state *State, rule, reason, previous string, changed bool, evidence Evidence) Decision {
	result := decision(p, *state, rule, reason, previous, changed, evidence)
	state.LastDecision = result
	return result
}

// Observe updates the supplied persisted state under the caller's transaction.
// Duplicate/replayed sequences return the existing decision without mutation.
func Observe(p Policy, state *State, observation Observation) (Decision, error) {
	if err := check(p, *state); err != nil {
		return Decision{}, err
	}
	if err := observation.validate(p); err != nil {
		return Decision{}, err
	}
	if observation.Sequence <= state.LastSequence {
		return Select(p, *state)
	}
	for _, old := range state.History {
		if old.JobID == observation.JobID && old.Attempt == observation.Attempt {
			return Select(p, *state)
		}
	}
	state.LastSequence = observation.Sequence
	state.History = append(state.History, observation)
	if len(state.History) > historyLimit {
		state.History = state.History[len(state.History)-historyLimit:]
	}
	if state.Pinned != "" {
		return setDecision(p, state, "pinned", "Operator pin controls the next allocation.", "", false, Evidence{Confidence: "operator"}), nil
	}
	if observation.Size != state.Selected {
		return Select(p, *state)
	}
	if state.Trial != nil {
		trial := state.Trial
		if observation.Outcome == MemoryFailure || (observation.Complete && observation.Outcome == Success && (float64(observation.Duration) > float64(trial.BaselineDuration)*1.25 || float64(observation.CostMicros) > float64(trial.BaselineCostMicros)*1.10)) {
			previous := state.Selected
			state.Selected = trial.Previous
			state.Trial = nil
			state.LearnAfter = observation.Sequence
			state.Previous = ""
			return setDecision(p, state, "regression_revert", "Reverted the trial after memory, duration or cost regression.", previous, true, Evidence{Confidence: "observed", Samples: trial.Successes + 1}), nil
		}
		if observation.Complete && observation.Outcome == Success {
			trial.Successes++
		}
		if trial.Successes >= trialSamples {
			state.Trial = nil
			state.LearnAfter = observation.Sequence
			return setDecision(p, state, "trial_accepted", "The smaller size passed three complete trial observations.", trial.Previous, false, Evidence{Confidence: "observed", Samples: trial.Successes}), nil
		}
		return setDecision(p, state, "trial_running", "Collecting complete observations for the selected trial.", trial.Previous, false, Evidence{Confidence: "low", Samples: trial.Successes}), nil
	}
	recent := recentObservations(*state)
	evidence := summarize(recent)
	index := p.index(state.Selected)
	if evidence.MemoryFailures >= 2 && index < len(p.Sizes)-1 {
		previous := state.Selected
		state.Selected = p.Sizes[index+1].ID
		state.Previous = previous
		state.LearnAfter = observation.Sequence
		return setDecision(p, state, "memory_upsize", fmt.Sprintf("Moved to %d MiB after %d recent memory failures.", p.Sizes[index+1].MemoryMiB, evidence.MemoryFailures), previous, true, evidence), nil
	}
	if index > 0 && stable(recent) && evidence.MemoryFailures == 0 {
		target := p.Sizes[index-1]
		if evidence.PeakMemoryMiB <= target.MemoryMiB*7/10 && evidence.AverageCPUCores <= float64(target.VCPU)*0.65 && target.HourlyMicros > 0 && p.Sizes[index].HourlyMicros > 0 && target.HourlyMicros < p.Sizes[index].HourlyMicros {
			previous := state.Selected
			state.Previous = previous
			state.Selected = target.ID
			state.Trial = &Trial{Previous: previous, BaselineDuration: evidence.MedianDuration, BaselineCostMicros: evidence.MedianCostMicros}
			state.LearnAfter = observation.Sequence
			return setDecision(p, state, "downsize_trial", "Stable complete measurements fit the next smaller size with headroom.", previous, true, evidence), nil
		}
	}
	reason := "Retaining the current size until complete stable observations support a change."
	if evidence.MemoryFailures > 0 {
		reason = "Recent memory failures block downsizing."
	}
	return setDecision(p, state, "retain_size", reason, "", false, evidence), nil
}

func recentObservations(state State) []Observation {
	result := []Observation{}
	for i := len(state.History) - 1; i >= 0 && len(result) < minimumSamples; i-- {
		observation := state.History[i]
		if observation.Sequence <= state.LearnAfter {
			break
		}
		if observation.Size != state.Selected {
			break
		}
		result = append(result, observation)
	}
	return result
}

func Pin(p Policy, state *State, size string) (Decision, error) {
	if err := check(p, *state); err != nil {
		return Decision{}, err
	}
	if p.index(size) < 0 {
		return Decision{}, errors.New("pin outside allowed size range")
	}
	previous := state.Selected
	if state.Pinned != "" {
		previous = state.Pinned
	}
	state.Pinned = size
	state.Trial = nil
	state.LearnAfter = state.LastSequence
	return setDecision(p, state, "pinned", "Operator pinned this size.", previous, previous != size, Evidence{Confidence: "operator"}), nil
}

func Auto(p Policy, state *State) (Decision, error) {
	if err := check(p, *state); err != nil {
		return Decision{}, err
	}
	previous := state.Pinned
	state.Pinned = ""
	state.LearnAfter = state.LastSequence
	return setDecision(p, state, "automatic", "Automatic sizing restored; waiting for fresh evidence.", previous, previous != "" && previous != state.Selected, Evidence{Confidence: "low"}), nil
}

func Undo(p Policy, state *State) (Decision, error) {
	if err := check(p, *state); err != nil {
		return Decision{}, err
	}
	if state.Pinned != "" {
		return Auto(p, state)
	}
	if p.index(state.Previous) < 0 {
		return Decision{}, errors.New("no previous size to restore")
	}
	previous := state.Selected
	state.Selected = state.Previous
	state.Previous = ""
	state.Trial = nil
	state.LearnAfter = state.LastSequence
	return setDecision(p, state, "undone", "Previous size restored; waiting for fresh evidence.", previous, true, Evidence{Confidence: "operator"}), nil
}
