package sizing

import (
	"encoding/json"
	"testing"
	"time"
)

func testPolicy() Policy {
	return Policy{Sizes: []Size{{ID: "small", VCPU: 2, MemoryMiB: 4096, HourlyMicros: 20000}, {ID: "general", VCPU: 4, MemoryMiB: 8192, HourlyMicros: 40000}, {ID: "large", VCPU: 8, MemoryMiB: 16384, HourlyMicros: 80000}}, Default: "general", MaxConcurrency: 3, MaxPrewarm: 5 * time.Minute}
}
func testWorkload(variant string) Workload {
	return Workload{SchemaVersion: 1, Repository: "owner/repo", Workflow: "test.yml", Job: "unit", Variant: variant}
}
func initial(t *testing.T, p Policy) State {
	t.Helper()
	s, err := New(p, testWorkload("linux-amd64-v1"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func observation(sequence uint64, size string) Observation {
	return Observation{Sequence: sequence, JobID: int64(sequence), Attempt: 1, Size: size, FinishedAt: time.Date(2026, 12, 17, 12, int(sequence), 0, 0, time.UTC), CPUCoreMillis: 60000, PeakMemoryMiB: 2000, Duration: 2 * time.Minute, Queue: 40 * time.Second, Concurrency: 1, CostMicros: 1400, Complete: true, Outcome: Success}
}
func observe(t *testing.T, p Policy, s *State, o Observation) Decision {
	t.Helper()
	d, err := Observe(p, s, o)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestColdStableTrialRegressionAndFreshEvidence(t *testing.T) {
	p := testPolicy()
	s := initial(t, p)
	d, err := Select(p, s)
	if err != nil || d.Size.ID != "general" || d.Rule != "cold_start" {
		t.Fatalf("cold: %+v %v", d, err)
	}
	for i := uint64(1); i <= 4; i++ {
		d = observe(t, p, &s, observation(i, "general"))
		if d.Changed {
			t.Fatal("premature resize")
		}
	}
	d = observe(t, p, &s, observation(5, "general"))
	if d.Size.ID != "small" || d.Rule != "downsize_trial" || !d.Changed {
		t.Fatalf("trial: %+v", d)
	}
	regression := observation(6, "small")
	regression.Duration = 3 * time.Minute
	regression.CostMicros = 1000
	d = observe(t, p, &s, regression)
	if d.Size.ID != "general" || d.Rule != "regression_revert" {
		t.Fatalf("regression: %+v", d)
	}
	for i := uint64(7); i <= 10; i++ {
		d = observe(t, p, &s, observation(i, "general"))
		if d.Changed {
			t.Fatal("stale evidence triggered another trial")
		}
	}
	d = observe(t, p, &s, observation(11, "general"))
	if d.Size.ID != "small" {
		t.Fatal("fresh evidence failed to trigger trial")
	}
	for i := uint64(12); i <= 14; i++ {
		sample := observation(i, "small")
		sample.CostMicros = 700
		d = observe(t, p, &s, sample)
	}
	if d.Rule != "trial_accepted" || s.Trial != nil {
		t.Fatalf("trial not accepted: %+v", d)
	}
	replay := observe(t, p, &s, observation(14, "small"))
	if replay.Changed || s.LastSequence != 14 {
		t.Fatal("replay changed sizing")
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err = json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	d, _ = Select(p, restored)
	if d.Size.ID != "small" {
		t.Fatal("persisted choice changed on reload")
	}
	d, err = Undo(p, &restored)
	if err != nil || d.Size.ID != "general" {
		t.Fatalf("undo: %+v %v", d, err)
	}
}

func TestSparseMemoryAndPinnedPriority(t *testing.T) {
	p := testPolicy()
	s := initial(t, p)
	for i := uint64(1); i <= 8; i++ {
		sample := observation(i, "general")
		if i%2 == 0 {
			sample.Complete = false
			sample.PeakMemoryMiB = 0
		}
		d := observe(t, p, &s, sample)
		if d.Changed {
			t.Fatal("sparse metrics downsized")
		}
	}
	for i := uint64(9); i <= 10; i++ {
		sample := observation(i, "general")
		sample.Outcome = MemoryFailure
		sample.Complete = false
		d := observe(t, p, &s, sample)
		if i == 9 && d.Changed {
			t.Fatal("first memory failure unexpectedly resized")
		}
		if i == 10 && (d.Rule != "memory_upsize" || d.Size.ID != "large") {
			t.Fatalf("memory upsize: %+v", d)
		}
	}
	for i := uint64(11); i <= 12; i++ {
		sample := observation(i, "large")
		sample.Outcome = MemoryFailure
		sample.Complete = false
		d := observe(t, p, &s, sample)
		if d.Size.ID != "large" {
			t.Fatal("memory failure exceeded size cap")
		}
	}
	if _, err := Pin(p, &s, "unknown"); err == nil {
		t.Fatal("invalid pin accepted")
	}
	d, err := Pin(p, &s, "general")
	if err != nil || d.Size.ID != "general" {
		t.Fatal("pin failed")
	}
	for i := uint64(13); i <= 14; i++ {
		sample := observation(i, "general")
		sample.Outcome = MemoryFailure
		sample.Complete = false
		d = observe(t, p, &s, sample)
		if d.Size.ID != "general" || d.Rule != "pinned" {
			t.Fatal("automatic policy overrode pin")
		}
	}
	d, err = Auto(p, &s)
	if err != nil || d.Size.ID != "large" || s.Pinned != "" {
		t.Fatal("auto did not restore persisted selection")
	}
}

func TestWorkloadIdentityIsolationAndUnstableObservations(t *testing.T) {
	one, _ := testWorkload("linux").Key()
	two, _ := testWorkload("arm").Key()
	if one == two {
		t.Fatal("variant histories merged")
	}
	p := testPolicy()
	s := initial(t, p)
	for i := uint64(1); i <= 5; i++ {
		sample := observation(i, "general")
		if i == 5 {
			sample.Concurrency = 2
		}
		d := observe(t, p, &s, sample)
		if d.Changed {
			t.Fatal("mixed concurrency downsized")
		}
	}
	if len(s.History) != 5 {
		t.Fatal("incomplete history")
	}
	for i := uint64(6); i <= 30; i++ {
		sample := observation(i, "general")
		sample.Complete = false
		observe(t, p, &s, sample)
	}
	if len(s.History) != historyLimit {
		t.Fatal("unbounded history")
	}
}

func TestPrewarmRecurringBudgetAndCaps(t *testing.T) {
	p := testPolicy()
	s := initial(t, p)
	budget := Budget{}
	history := BurstHistory{WorkloadKey: s.WorkloadKey}
	origin := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if err := ObserveBurst(&history, Burst{Sequence: uint64(i + 1), RunID: int64(i + 1), StartedAt: origin.Add(time.Duration(i) * time.Hour), PeakConcurrency: 4, Complete: true}); err != nil {
			t.Fatal(err)
		}
	}
	now := origin.Add(3*time.Hour - 5*time.Minute)
	d, err := PlanPrewarm(p, s, history, &budget, Demand{}, now)
	if err != nil || d.Rule != "disabled" || budget.ReservedMicros != 0 {
		t.Fatal("default speculative spend")
	}
	p.SpeculativeBudgetMicros = 7000 // each five-minute worker costs 3334 micro-USD
	d, err = PlanPrewarm(p, s, history, &budget, Demand{Occupied: 1}, now)
	if err != nil || d.Reservation == nil || d.Reservation.Count != 2 || budget.ReservedMicros != 6668 {
		t.Fatalf("budget/cap: %+v %+v %v", d, budget, err)
	}
	replay, err := PlanPrewarm(p, s, history, &budget, Demand{Occupied: 3}, now)
	if err != nil || replay.Rule != "already_reserved" || replay.Reservation.ID != d.Reservation.ID || budget.ReservedMicros != 6668 {
		t.Fatal("reservation replay spent again")
	}
	other := initial(t, p)
	other.WorkloadKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	differentHistory := history
	differentHistory.WorkloadKey = other.WorkloadKey
	d, err = PlanPrewarm(p, other, differentHistory, &budget, Demand{}, now)
	if err != nil || d.Rule != "budget_limit" {
		t.Fatal("budget not shared across workloads")
	}
	expired, err := PlanPrewarm(p, s, history, &budget, Demand{}, origin.Add(3*time.Hour))
	if err != nil || expired.Reservation != nil {
		t.Fatal("allocated after predicted burst")
	}
	irregular := history
	irregular.Samples = append([]Burst(nil), history.Samples...)
	irregular.Samples[2].StartedAt = origin.Add(4 * time.Hour)
	d, err = PlanPrewarm(p, s, irregular, &budget, Demand{}, now)
	if err != nil || d.Rule != "irregular_bursts" {
		t.Fatal("irregular history prewarmed")
	}
	capped, err := PlanPrewarm(p, s, history, &Budget{}, Demand{Occupied: 3}, now)
	if err != nil || capped.Rule != "capacity_limit" {
		t.Fatal("cap not enforced")
	}
}

// Compare identical simulated successful jobs on fixed and adaptive choices.
// The integration demo must supply observed cloud timing and billing estimates.
func TestReplayFixedAndAdaptiveCost(t *testing.T) {
	p := testPolicy()
	s := initial(t, p)
	var fixedCost, adaptiveCost int64
	var fixedQueue, adaptiveQueue time.Duration
	const jobs = 15
	for i := uint64(1); i <= jobs; i++ {
		fixed := observation(i, p.Default)
		fixedCost += fixed.CostMicros
		fixedQueue += fixed.Queue
		choice, err := Select(p, s)
		if err != nil {
			t.Fatal(err)
		}
		adaptive := fixed
		adaptive.Size = choice.Size.ID
		if adaptive.Size == "small" {
			adaptive.CostMicros = fixed.CostMicros / 2
		}
		adaptiveCost += adaptive.CostMicros
		adaptiveQueue += adaptive.Queue
		observe(t, p, &s, adaptive)
	}
	if adaptiveCost >= fixedCost || adaptiveQueue != fixedQueue || s.Selected != "small" {
		t.Fatalf("fixed cost=%d adaptive=%d fixed queue=%v adaptive=%v size=%s", fixedCost, adaptiveCost, fixedQueue, adaptiveQueue, s.Selected)
	}
	t.Logf("fixture cost/success (micro-USD): fixed=%d adaptive=%d; average queue: fixed=%v adaptive=%v", fixedCost/jobs, adaptiveCost/jobs, fixedQueue/jobs, adaptiveQueue/jobs)
}
