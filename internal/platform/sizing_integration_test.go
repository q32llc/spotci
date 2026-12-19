package platform

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type adaptiveFakeGroup struct {
	target    int
	instances []Instance
}

func (p *adaptiveFakeGroup) Observe(context.Context) (Observation, error) {
	return Observation{Target: p.target, Instances: append([]Instance(nil), p.instances...)}, nil
}
func (p *adaptiveFakeGroup) Resize(_ context.Context, n int) error {
	if n < len(p.instances) {
		return fmt.Errorf("attempted arbitrary downsize of live group")
	}
	p.target = n
	return nil
}
func (p *adaptiveFakeGroup) Delete(_ context.Context, instance Instance) error {
	for i, m := range p.instances {
		if m.ID == instance.ID {
			p.instances = append(p.instances[:i], p.instances[i+1:]...)
			p.target--
			return nil
		}
	}
	return ErrNotFound
}

type sizingFixture struct {
	s      *Server
	g      *actionGitHub
	groups map[string]*adaptiveFakeGroup
	now    *time.Time
}

func newSizingFixture(t *testing.T) sizingFixture {
	t.Helper()
	s, _, g, _, now := operationFixture()
	s.cfg.Region = "us-central1"
	s.cfg.DefaultSize = "e2-standard-2"
	s.cfg.SizePools = map[string]string{"e2-standard-2": "default", "e2-highcpu-2": "pool-small", "e2-standard-4": "pool-large"}
	groups := map[string]*adaptiveFakeGroup{}
	providers := map[string]Provider{}
	for size := range s.cfg.SizePools {
		group := &adaptiveFakeGroup{}
		groups[size] = group
		providers[size] = group
	}
	provider, err := newSizeProvider(providers, s.cfg.SizePools, s.cfg.DefaultSize, s.cfg.MaxCapacity)
	if err != nil {
		t.Fatal(err)
	}
	s.provider = provider
	return sizingFixture{s: s, g: g, groups: groups, now: now}
}
func (f sizingFixture) observe(t *testing.T, job contract.Job, status, runner, conclusion string) {
	t.Helper()
	job.Status = status
	job.RunnerName = runner
	if runner != "" {
		job.RunnerID = 7
	}
	job.Conclusion = conclusion
	kind := map[string]string{"queued": "queued", "in_progress": "running", "completed": "finished"}[status]
	job.Events = []contract.Event{{Kind: kind, At: *f.now}}
	f.g.jobs[job.ID] = job
	if err := f.s.observeJob(context.Background(), job, *f.now, "github API"); err != nil {
		t.Fatal(err)
	}
}
func (f sizingFixture) job(id int64, name string) contract.Job {
	j := contract.Job{ID: id, InstallationID: f.s.cfg.InstallationID, Repository: f.s.cfg.Repository, RunID: id + 100, Attempt: 1, SHA: "source-revision", Name: name}
	f.g.runs[j.RunID] = runObservation{ID: j.RunID, Attempt: 1, Status: "in_progress", WorkflowID: 5, HeadSHA: j.SHA, Path: ".github/workflows/build.yml"}
	return j
}
func (f sizingFixture) boot(t *testing.T, size string, id int64, claim bool) contract.WorkerResponse {
	t.Helper()
	instance := fmt.Sprintf("%d", id+1000)
	name := "worker-" + instance
	group := f.groups[size]
	if group.target == 0 {
		t.Fatalf("unrequested group %s", size)
	}
	group.instances = append(group.instances, Instance{ID: instance, Name: name, Action: "NONE"})
	event := contract.WorkerEvent{InstanceID: instance, InstanceName: name, Generation: 1, Kind: "boot"}
	out, err := f.s.Worker(context.Background(), event)
	if err != nil || out.Action != "wait" {
		t.Fatalf("worker boot: %+v %v", out, err)
	}
	if claim {
		event.Kind = "claim"
		out, err = f.s.Worker(context.Background(), event)
		if err != nil || out.Action != "run" {
			t.Fatalf("worker claim: %+v %v", out, err)
		}
	}
	return out
}
func (f sizingFixture) completeJob(t *testing.T, id int64, name, size string, complete bool, oom bool) contract.Job {
	t.Helper()
	job := f.job(id, name)
	f.observe(t, job, "queued", "", "")
	reconcileOK(t, f.s)
	queued, err := f.s.store.GetJob(context.Background(), id)
	if err != nil || queued.Sizing == nil || queued.Sizing.RequestedSize != size || f.groups[size].target != 1 {
		t.Fatalf("reservation %d: %+v %v", id, queued, err)
	}
	*f.now = f.now.Add(5 * time.Second)
	claim := f.boot(t, size, id, true)
	*f.now = f.now.Add(5 * time.Second)
	f.observe(t, job, "in_progress", claim.RunnerName, "")
	*f.now = f.now.Add(time.Minute)
	conclusion := "success"
	if oom {
		conclusion = "failure"
	}
	f.observe(t, job, "completed", claim.RunnerName, conclusion)
	reconcileOK(t, f.s)
	if f.groups[size].target != 1 {
		t.Fatal("worker retired before final measurement grace")
	}
	shape, _, _ := f.s.cfg.shape(size)
	metrics := &contract.WorkerMetrics{MeasuredAt: *f.now, DurationMillis: 65000, CPUTimeMicros: 12000000,
		PeakMemoryBytes: 300 * 1048576, MemoryLimitBytes: uint64(shape.MemoryMiB) * 1048576 * 9 / 10, VCPU: shape.VCPU, Complete: complete}
	if oom {
		metrics.OOMKills = 1
	}
	event := contract.WorkerEvent{InstanceID: fmt.Sprintf("%d", id+1000), InstanceName: fmt.Sprintf("worker-%d", id+1000), Generation: 1, Kind: "heartbeat", Metrics: metrics}
	out, err := f.s.Worker(context.Background(), event)
	if err != nil || out.Action != "wait" {
		t.Fatalf("terminal heartbeat before metrics grace: %+v %v", out, err)
	}
	event.Kind = "exit"
	out, err = f.s.Worker(context.Background(), event)
	if err != nil || out.Action != "retire" {
		t.Fatalf("worker exit: %+v %v", out, err)
	}
	reconcileOK(t, f.s)
	reconcileOK(t, f.s)
	observed, err := f.s.store.GetJob(context.Background(), id)
	if err != nil || observed.Sizing == nil || observed.Sizing.ActualSize != size || observed.Sizing.ObservationSequence == 0 {
		t.Fatalf("missing actual evidence: %+v %v", observed, err)
	}
	if observed.Sizing.MeasurementComplete != complete {
		t.Fatalf("measurement completeness: %+v", observed.Sizing)
	}
	if f.groups[size].target != 0 {
		t.Fatal("group did not return to zero")
	}
	*f.now = f.now.Add(5 * time.Second)
	return observed
}
func TestC4RealShapeAllocationAndMeasuredHistory(t *testing.T) {
	f := newSizingFixture(t)
	var job contract.Job
	for i := int64(1); i <= 5; i++ {
		job = f.completeJob(t, i, "build", "e2-standard-2", true, false)
	}
	if job.Sizing.NextDecision == nil || job.Sizing.NextDecision.Rule != "downsize_trial" || job.Sizing.NextDecision.Size.ID != "e2-highcpu-2" {
		t.Fatalf("no sizing trial: %+v", job.Sizing)
	}
	// New allocation uses the measured choice. Another workload remains cold.
	smaller := f.completeJob(t, 6, "build", "e2-highcpu-2", true, false)
	if smaller.Sizing.EstimatedCostMicros == nil || job.Sizing.EstimatedCostMicros == nil || *smaller.Sizing.EstimatedCostMicros >= *job.Sizing.EstimatedCostMicros {
		t.Fatal("smaller actual worker cost not reflected")
	}
	other := f.completeJob(t, 7, "memory", "e2-standard-2", false, false)
	if other.Sizing.WorkloadKey == job.Sizing.WorkloadKey || other.Sizing.NextDecision.Size.ID != "e2-standard-2" {
		t.Fatal("workload histories mixed")
	}
	oom := f.completeJob(t, 8, "memory", "e2-standard-2", true, true)
	if oom.Sizing.NextDecision.Size.ID != "e2-standard-2" {
		t.Fatal("one memory failure resized")
	}
	oom = f.completeJob(t, 9, "memory", "e2-standard-2", true, true)
	if oom.Sizing.NextDecision.Size.ID != "e2-standard-4" || oom.Sizing.NextDecision.Rule != "memory_upsize" {
		t.Fatalf("two observed memory failures not reflected: %+v", oom.Sizing)
	}
	f.completeJob(t, 10, "memory", "e2-standard-4", true, false)
	for _, group := range f.groups {
		if group.target != 0 {
			t.Fatal("idle speculative capacity")
		}
	}
}

func TestC4UnknownRateAndIncompleteSamplesNeverDownsize(t *testing.T) {
	f := newSizingFixture(t)
	f.s.cfg.Region = "europe-west1"
	for i := int64(1); i <= 6; i++ {
		job := f.completeJob(t, i, "unknown-rate", "e2-standard-2", true, false)
		if job.Sizing.EstimatedCostMicros != nil || job.Sizing.HourlyRateMicros != nil || job.Sizing.NextDecision.Size.ID != "e2-standard-2" {
			t.Fatalf("unknown rate used for sizing: %+v", job.Sizing)
		}
	}
	f = newSizingFixture(t)
	for i := int64(1); i <= 7; i++ {
		job := f.completeJob(t, i, "incomplete", "e2-standard-2", i != 4, false)
		if job.Sizing.NextDecision.Size.ID != "e2-standard-2" {
			t.Fatal("incomplete observations allowed downsizing")
		}
	}
}

func TestC4OptInWarmReservationPromotesAndExpires(t *testing.T) {
	f := newSizingFixture(t)
	f.s.cfg.PrewarmBudgetMicros = 10000
	f.s.cfg.PrewarmMinutes = 5
	origin := *f.now
	var measured contract.Job
	for i := int64(0); i < 3; i++ {
		*f.now = origin.Add(time.Duration(i) * time.Hour)
		measured = f.completeJob(t, i+1, "recurring", "e2-standard-2", true, false)
	}
	*f.now = origin.Add(3*time.Hour - 4*time.Minute)
	reconcileOK(t, f.s)
	if f.groups["e2-standard-2"].target != 1 {
		t.Fatal("verified recurring workload did not reserve warm capacity")
	}
	var pool contract.Pool
	getRead(t, f.s, "/v1/pools/default", f.s.cfg.APISA, 200, &pool)
	if pool.SpeculativeReservedMicros <= 0 || pool.SpeculativeReservedMicros > 10000 {
		t.Fatalf("budget bound not reflected: %+v", pool)
	}
	reconcileOK(t, f.s)
	getRead(t, f.s, "/v1/pools/default", f.s.cfg.APISA, 200, &pool)
	firstCharge := pool.SpeculativeReservedMicros
	boot := f.boot(t, "e2-standard-2", 99, false)
	if boot.Action != "wait" {
		t.Fatal(boot)
	}
	event := contract.WorkerEvent{InstanceID: "1099", InstanceName: "worker-1099", Generation: 1, Kind: "claim"}
	response, err := f.s.Worker(context.Background(), event)
	if err != nil || response.Action != "wait" {
		t.Fatalf("warm worker registered without actual demand: %+v %v", response, err)
	}
	*f.now = origin.Add(3 * time.Hour)
	job := f.job(100, "recurring")
	f.observe(t, job, "queued", "", "")
	reconcileOK(t, f.s)
	response, err = f.s.Worker(context.Background(), event)
	if err != nil || response.Action != "run" {
		t.Fatalf("warm worker promotion: %+v %v", response, err)
	}
	f.observe(t, job, "in_progress", response.RunnerName, "")
	actual, err := f.s.store.GetJob(context.Background(), job.ID)
	if err != nil || actual.Sizing == nil || actual.Sizing.WorkloadKey != measured.Sizing.WorkloadKey || actual.Sizing.PrewarmRule != "recurring_burst" || actual.Sizing.ActualSize != "e2-standard-2" {
		t.Fatalf("warm promotion lost evidence: %+v", actual)
	}
	getRead(t, f.s, "/v1/pools/default", f.s.cfg.APISA, 200, &pool)
	if pool.SpeculativeReservedMicros != firstCharge || f.groups["e2-standard-2"].target != 1 {
		t.Fatalf("promotion consumed additional budget or slots: %+v", pool)
	}
}

func TestC4WarmBudgetDisabledAndExpiry(t *testing.T) {
	f := newSizingFixture(t)
	origin := *f.now
	var measured contract.Job
	for i := int64(0); i < 3; i++ {
		*f.now = origin.Add(time.Duration(i) * time.Hour)
		measured = f.completeJob(t, i+1, "recurring", "e2-standard-2", true, false)
	}
	*f.now = origin.Add(3*time.Hour - 4*time.Minute)
	reconcileOK(t, f.s)
	if f.groups["e2-standard-2"].target != 0 {
		t.Fatal("default speculation allocated worker")
	}
	f.s.cfg.PrewarmBudgetMicros = 1
	f.s.cfg.PrewarmMinutes = 5
	reconcileOK(t, f.s)
	if f.groups["e2-standard-2"].target != 0 {
		t.Fatal("insufficient budget allocated capacity")
	}
	f.s.cfg.PrewarmBudgetMicros = 10000
	reconcileOK(t, f.s)
	if f.groups["e2-standard-2"].target != 1 {
		t.Fatal("opted-in prewarm not allocated")
	}
	f.boot(t, "e2-standard-2", 98, false)
	*f.now = origin.Add(3*time.Hour + time.Minute)
	event := contract.WorkerEvent{InstanceID: "1098", InstanceName: "worker-1098", Generation: 1, Kind: "claim"}
	response, err := f.s.Worker(context.Background(), event)
	if err != nil || response.Action != "retire" {
		t.Fatalf("warm worker exceeded expiry: %+v %v", response, err)
	}
	reconcileOK(t, f.s)
	reconcileOK(t, f.s)
	if f.groups["e2-standard-2"].target != 0 {
		t.Fatal("expired speculation did not retire")
	}
	var state workloadSizing
	if err := f.s.store.GetMeta(context.Background(), sizingKind, measured.Sizing.WorkloadKey, &state); err != nil || len(state.Bursts.Samples) != 3 {
		t.Fatalf("durable burst evidence missing: %+v %v", state, err)
	}
}

func TestC4ActualAssignmentShapeMismatchAndAggregateCap(t *testing.T) {
	f := newSizingFixture(t)
	reconcileOK(t, f.s)
	historical := f.job(90, "light")
	historical.WorkflowID = 5
	historical.Status = "completed"
	if err := f.s.store.Update(context.Background(), func(st *state, j jobs) error {
		_, err := f.s.chooseSizing(j, &historical, *f.now)
		if err != nil {
			return err
		}
		return j.Put(historical)
	}); err != nil {
		t.Fatal(err)
	}
	intent := preview(t, f.s, contract.OperationPreview{Kind: contract.PinSize, Target: "90", Size: "e2-highcpu-2"})
	commit(t, f.s, intent, "pin")
	// An older preview cannot undo a subsequent change to the workload.
	stale := preview(t, f.s, contract.OperationPreview{Kind: contract.AutoSize, Target: "90"})
	pinAgain := preview(t, f.s, contract.OperationPreview{Kind: contract.PinSize, Target: "90", Size: "e2-highcpu-2"})
	commit(t, f.s, pinAgain, "pin-again")
	postOperation(t, f.s, contract.OperationCommitPath, f.s.cfg.OperatorEmail, contract.WriteScope, contract.OperationCommit{IntentID: stale.ID, IdempotencyKey: "stale-auto", Confirm: true}, 409)

	light, heavy := f.job(1, "light"), f.job(2, "heavy")
	f.observe(t, light, "queued", "", "")
	f.observe(t, heavy, "queued", "", "")
	reconcileOK(t, f.s)
	scale := preview(t, f.s, contract.OperationPreview{Kind: contract.ScalePool, Target: f.s.cfg.Pool, Limit: 2, DurationSeconds: 300})
	commit(t, f.s, scale, "scale")
	reconcileOK(t, f.s)
	if f.groups["e2-highcpu-2"].target != 1 || f.groups["e2-standard-2"].target != 1 || f.groups["e2-standard-4"].target != 0 {
		t.Fatal("aggregate shape plan incorrect")
	}
	small := f.boot(t, "e2-highcpu-2", 1, true)
	standard := f.boot(t, "e2-standard-2", 2, true)
	// GitHub matches generic labels and may dispatch a different queued job
	// than the controller's reservation candidate. Evidence follows assignment.
	f.observe(t, heavy, "in_progress", small.RunnerName, "")
	f.observe(t, light, "in_progress", standard.RunnerName, "")
	for _, job := range []contract.Job{light, heavy} {
		observed, err := f.s.store.GetJob(context.Background(), job.ID)
		if err != nil || observed.Sizing == nil || observed.Sizing.RequestedSize == observed.Sizing.ActualSize {
			t.Fatalf("missing mismatched assignment: %+v %v", observed, err)
		}
	}
	*f.now = f.now.Add(time.Minute)
	f.observe(t, heavy, "completed", small.RunnerName, "success")
	f.observe(t, light, "completed", standard.RunnerName, "success")
	for _, allocation := range []struct {
		id   int64
		size string
	}{{1, "e2-highcpu-2"}, {2, "e2-standard-2"}} {
		shape, _, _ := f.s.cfg.shape(allocation.size)
		metrics := &contract.WorkerMetrics{MeasuredAt: *f.now, DurationMillis: 60000, CPUTimeMicros: 10000000,
			PeakMemoryBytes: 256 * 1048576, MemoryLimitBytes: uint64(shape.MemoryMiB) * 1048576, VCPU: shape.VCPU, Complete: true}
		_, err := f.s.Worker(context.Background(), contract.WorkerEvent{InstanceID: fmt.Sprintf("%d", allocation.id+1000), InstanceName: fmt.Sprintf("worker-%d", allocation.id+1000), Generation: 1, Kind: "exit", Metrics: metrics})
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		reconcileOK(t, f.s)
	}
	for _, expected := range []struct {
		job    contract.Job
		actual string
	}{{light, "e2-standard-2"}, {heavy, "e2-highcpu-2"}} {
		job, err := f.s.store.GetJob(context.Background(), expected.job.ID)
		if err != nil || job.Sizing == nil || job.Sizing.ActualSize != expected.actual || job.Sizing.ObservationSequence != 1 {
			t.Fatalf("wrong actual history: %+v %v", job, err)
		}
		var state workloadSizing
		if err := f.s.store.GetMeta(context.Background(), sizingKind, job.Sizing.WorkloadKey, &state); err != nil || len(state.Policy.History) != 1 || state.Policy.History[0].Size != expected.actual {
			t.Fatalf("history bound to reservation rather than assignment: %+v %v", state, err)
		}
	}
	for _, group := range f.groups {
		if group.target != 0 {
			t.Fatal("mixed groups not cleaned up")
		}
	}
}

func TestC4NormalRetirementImmediatelyReservesNextQueuedJob(t *testing.T) {
	f := newSizingFixture(t)
	size := f.s.cfg.DefaultSize
	first, next := f.job(801, "build"), f.job(802, "build")
	f.observe(t, first, "queued", "", "")
	reconcileOK(t, f.s)
	claim := f.boot(t, size, first.ID, true)
	f.observe(t, first, "in_progress", claim.RunnerName, "")
	f.observe(t, next, "queued", "", "")
	reconcileOK(t, f.s)
	if f.groups[size].target != 1 {
		t.Fatal("queued demand exceeded the current limit")
	}
	*f.now = f.now.Add(time.Minute)
	f.observe(t, first, "completed", claim.RunnerName, "success")
	event := contract.WorkerEvent{InstanceID: "1801", InstanceName: "worker-1801", Generation: 1, Kind: "exit"}
	if out, err := f.s.Worker(context.Background(), event); err != nil || out.Action != "retire" {
		t.Fatalf("worker exit: %+v %v", out, err)
	}
	reconcileOK(t, f.s)
	if f.groups[size].target != 0 || len(f.groups[size].instances) != 0 {
		t.Fatal("provider did not complete retirement before replacement")
	}
	// This is the first reconciliation confirming absence. It should both
	// archive the previous worker and reserve the next job while holding the lease.
	reconcileOK(t, f.s)
	view, err := f.s.snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if f.groups[size].target != 1 || len(view.Workers) != 0 || len(view.Requests) != 1 ||
		view.Requests[next.ID].IsZero() || view.RequestSizes[next.ID] != size {
		t.Fatalf("replacement not reserved immediately: target=%d workers=%d requests=%v", f.groups[size].target, len(view.Workers), view.Requests)
	}
	reconcileOK(t, f.s)
	if f.groups[size].target != 1 {
		t.Fatal("duplicate reconciliation exceeded the current limit")
	}
}
