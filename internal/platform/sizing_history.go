package platform

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/sizing"
)

const sizingKind = "SpotCIWorkloadSizing"

var errWorkloadIdentity = errors.New("workload identity unavailable")

type workloadSizing struct {
	Revision         int64
	PolicySignature  string
	AllowedLocations []string
	Policy           sizing.State
	Bursts           sizing.BurstHistory
	WarmIndexKey     string
}

func workloadFor(job contract.Job) (sizing.Workload, error) {
	variant := "linux-x64-vm/commit:" + job.SHA
	if gitObjectID(job.WorkflowBlobSHA) {
		variant = "linux-x64-vm/workflow-blob:" + strings.ToLower(job.WorkflowBlobSHA)
	}
	w := sizing.Workload{SchemaVersion: sizing.SchemaVersion, Repository: job.Repository, Workflow: fmt.Sprintf("workflow:%d", job.WorkflowID), Job: job.Name, Variant: variant}
	if locations := allowedLocations(job); len(locations) > 0 {
		w.Variant += "/locations:" + strings.Join(locations, ",")
	}
	if job.WorkflowID <= 0 || strings.TrimSpace(job.SHA) == "" || job.Name == "" || job.Repository == "" {
		return w, errWorkloadIdentity
	}
	return w, nil
}

func policySignature(p sizing.Policy) string {
	raw, _ := json.Marshal(p.Sizes)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
func (s *Server) loadSizing(j jobs, job contract.Job) (workloadSizing, error) {
	var out workloadSizing
	w, err := workloadFor(job)
	if err != nil {
		return out, err
	}
	key, err := w.Key()
	if err != nil {
		return out, err
	}
	if job.Sizing != nil && job.Sizing.WorkloadKey != "" && job.Sizing.WorkloadKey != key {
		return out, errWorkloadIdentity
	}
	p := s.cfg.sizingPolicy()
	signature := policySignature(p)
	err = j.GetMeta(sizingKind, key, &out)
	if errors.Is(err, ErrNotFound) {
		state, err := sizing.New(p, w)
		if err != nil {
			return out, err
		}
		out = workloadSizing{Revision: 1, PolicySignature: signature, Policy: state, Bursts: sizing.BurstHistory{WorkloadKey: key}, AllowedLocations: allowedLocations(job)}
		return out, j.PutMeta(sizingKind, key, out)
	}
	if err != nil {
		return out, err
	}
	if out.Policy.WorkloadKey != key {
		return out, errors.New("sizing history identity mismatch")
	}
	if out.PolicySignature != signature {
		// Rates or allowed shapes changed. Retain bounded history, but require
		// fresh comparable evidence before making another automatic trial.
		old := out.Policy.Selected
		if _, _, ok := s.cfg.shape(out.Policy.Selected); !ok {
			out.Policy.Selected = p.Default
		}
		if _, _, ok := s.cfg.shape(out.Policy.Pinned); !ok {
			out.Policy.Pinned = ""
		}
		out.Policy.Trial = nil
		out.Policy.Previous = ""
		out.Policy.LearnAfter = out.Policy.LastSequence
		out.Policy.LastDecision.Rule = "configuration_changed"
		out.Policy.LastDecision.Reason = "Allowed shapes or rates changed; waiting for fresh complete evidence."
		out.Policy.LastDecision.Previous = old
		out.Policy.LastDecision.Evidence = sizing.Evidence{Confidence: "low"}
		out.PolicySignature = signature
		out.Revision++
		if err := j.PutMeta(sizingKind, key, out); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *Server) defaultChoice(rule, reason string) contract.SizingDecision {
	size, _, _ := s.cfg.shape(s.cfg.DefaultSize)
	return contract.SizingDecision{Size: size, Rule: rule, Reason: reason, Evidence: sizing.Evidence{Confidence: "low", HourlyMicros: size.HourlyMicros}}
}

func (s *Server) chooseSizing(j jobs, job *contract.Job, now time.Time) (string, error) {
	decision := s.defaultChoice("insufficient_identity", "Using the default size because the workflow or source identity is missing.")
	state, err := s.loadSizing(j, *job)
	if err == nil {
		decision, err = sizing.Select(s.cfg.sizingPolicy(), state.Policy)
	}
	if err != nil && !errors.Is(err, errWorkloadIdentity) {
		return "", err
	}
	detail := jobSizing(job, now)
	detail.WorkloadKey = decision.WorkloadKey
	if decision.WorkloadKey != "" {
		detail.IdentityBasis = "commit"
		if gitObjectID(job.WorkflowBlobSHA) {
			detail.IdentityBasis = "workflow_blob"
		}
	}
	detail.RequestedSize = decision.Size.ID
	detail.Decision = &decision
	detail.Missing = []string{}
	if decision.WorkloadKey == "" {
		detail.Missing = append(detail.Missing, "workflow identity")
	}
	prewarmChoice(detail, s.prewarmEnabled(), state)
	job.Events = addEvent(job.Events, "sizing_selected", now, "controller", decision.Size.ID+": "+decision.Reason)
	return decision.Size.ID, nil
}
func jobSizing(job *contract.Job, now time.Time) *contract.JobSizing {
	if job.Sizing == nil {
		job.Sizing = &contract.JobSizing{ObservedAt: now.UTC(), Missing: []string{}}
	}
	return job.Sizing
}

func (s *Server) attachWorkerSizing(job *contract.Job, w *worker, now time.Time) {
	if !s.cfg.sizingEnabled() || w.Assigned != job.ID || w.Size == "" {
		return
	}
	d := jobSizing(job, now)
	if d.ObservationSequence > 0 {
		return
	}
	d.ActualSize = w.Size
	d.WorkerPool = w.PoolName
	if d.WorkloadKey == "" {
		if workload, err := workloadFor(*job); err == nil {
			d.WorkloadKey, _ = workload.Key()
		}
	}
	if w.Metrics != nil {
		d.Metrics = w.Metrics
	}
	if shape, source, ok := s.cfg.shape(w.Size); ok && d.RateSource == "" {
		d.RateSource = source
		if shape.HourlyMicros > 0 {
			rate := shape.HourlyMicros
			d.HourlyRateMicros = &rate
		} else {
			d.HourlyRateMicros = nil
		}
	}
	if d.RequestedSize != "" && d.RequestedSize != d.ActualSize {
		job.Events = addEvent(job.Events, "sizing_assignment_changed", now, "github", "Requested "+d.RequestedSize+"; GitHub assigned worker "+d.ActualSize)
	}
	if w.RetiredAt.IsZero() {
		d.MeasurementComplete = false
	} else if d.HourlyRateMicros != nil && !w.RequestedAt.IsZero() {
		d.EstimatedCostMicros = costForAllocation(*d.HourlyRateMicros, w.RetiredAt.Sub(w.RequestedAt))
	}
	if w.WarmReservation != "" {
		if w.WarmWorkloadKey == d.WorkloadKey {
			d.PrewarmRule = "recurring_burst"
			d.PrewarmReason = "Actual assignment ran on capacity warmed for this workload."
		} else {
			d.PrewarmRule = "assignment_changed"
			d.PrewarmReason = "GitHub assigned a warm worker to a different workload."
		}
	}
	d.ObservedAt = now.UTC()
}

func validWorkerMetrics(m *contract.WorkerMetrics, now time.Time, w *worker, shape sizing.Size) bool {
	if m == nil || m.MeasuredAt.IsZero() || m.MeasuredAt.After(now.Add(2*time.Minute)) || m.DurationMillis <= 0 || m.DurationMillis > int64((7*24*time.Hour)/time.Millisecond) || m.VCPU < 1 || m.VCPU != shape.VCPU || m.MemoryLimitBytes == 0 || m.PeakMemoryBytes == 0 || m.MemoryLimitBytes > uint64(shape.MemoryMiB)*1048576*105/100 || m.PeakMemoryBytes > m.MemoryLimitBytes*110/100 || m.OOMKills > 1000000 {
		return false
	}
	if !w.RequestedAt.IsZero() && m.MeasuredAt.Before(w.RequestedAt) {
		return false
	}
	maxCPU := uint64(m.DurationMillis) * 1000 * uint64(m.VCPU) * 120 / 100
	return m.CPUTimeMicros <= maxCPU
}
func (s *Server) acceptMetrics(w *worker, e contract.WorkerEvent, now time.Time) {
	shape, _, ok := s.cfg.shape(w.Size)
	if !ok || !validWorkerMetrics(e.Metrics, now, w, shape) {
		return
	}
	if w.Metrics != nil && (e.Metrics.MeasuredAt.Before(w.Metrics.MeasuredAt) || w.Metrics.Complete) {
		return
	}
	sample := *e.Metrics
	sample.Complete = sample.Complete && e.Kind == "exit"
	w.Metrics = &sample
}
func (s *Server) updateAssignedSizing(j jobs, w *worker, now time.Time) error {
	if !s.cfg.sizingEnabled() || w.Assigned == 0 {
		return nil
	}
	job, err := j.Get(w.Assigned)
	if err != nil {
		return err
	}
	s.attachWorkerSizing(&job, w, now)
	return j.Put(job)
}

func (s *Server) noteConcurrency(st *state, j jobs, job *contract.Job, now time.Time) error {
	if !s.cfg.sizingEnabled() || job.Status != "in_progress" || job.InstanceID == "" {
		return nil
	}
	key := ""
	if job.Sizing != nil {
		key = job.Sizing.WorkloadKey
	}
	if key == "" {
		return nil
	}
	var running []contract.Job
	for _, w := range st.Workers {
		if w.Assigned == 0 || w.Assigned == job.ID || w.Phase == "retire" || w.Phase == "lost" {
			continue
		}
		other, err := j.Get(w.Assigned)
		if err != nil {
			return err
		}
		if other.Status == "in_progress" && other.Sizing != nil && other.Sizing.WorkloadKey == key {
			running = append(running, other)
		}
	}
	count := len(running) + 1
	sizing := jobSizing(job, now)
	sizing.Concurrency = max(sizing.Concurrency, count)
	for _, other := range running {
		d := jobSizing(&other, now)
		if d.Concurrency < count {
			d.Concurrency = count
			if err := j.Put(other); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *Server) waitForFinalMetrics(w *worker, now time.Time) bool {
	return s.cfg.sizingEnabled() && w.Size != "" && !w.CompletedSeen.IsZero() && !w.ExitSeen && now.Sub(w.CompletedSeen) < 45*time.Second
}

func reportedTimes(job contract.Job) (queued, start, finish time.Time) {
	for _, e := range job.Events {
		if !strings.HasSuffix(e.Source, reportedTimeSuffix) {
			continue
		}
		switch e.Kind {
		case "queued":
			queued = e.At
		case "running":
			start = e.At
		case "finished":
			finish = e.At
		}
	}
	return
}
func observationOutcome(job contract.Job, m *contract.WorkerMetrics) string {
	if job.CancelRequested || job.Conclusion == "cancelled" {
		return sizing.Canceled
	}
	if m != nil && m.OOMKills > 0 {
		return sizing.MemoryFailure
	}
	if job.Conclusion == "success" {
		return sizing.Success
	}
	switch jobOutcome(job) {
	case "infrastructure_loss":
		return sizing.InfraFailure
	case "job_failure":
		return sizing.TestFailure
	default:
		return sizing.Unknown
	}
}

func (s *Server) recordSizingObservation(j jobs, job *contract.Job, w *worker, now time.Time) error {
	if !s.cfg.sizingEnabled() || w.Assigned != job.ID || w.Size == "" {
		return nil
	}
	s.attachWorkerSizing(job, w, now)
	d := job.Sizing
	if _, _, ok := s.cfg.shape(w.Size); !ok {
		d.Missing = append(d.Missing, "actual shape no longer configured for learning")
		return nil
	}
	if job.Status != "completed" || w.RetiredAt.IsZero() || d.ObservationSequence > 0 {
		return nil
	}
	state, err := s.loadSizing(j, *job)
	if errors.Is(err, errWorkloadIdentity) {
		d.Missing = append(d.Missing, "workflow identity")
		return nil
	}
	if err != nil {
		return err
	}
	d.WorkloadKey = state.Policy.WorkloadKey
	if d.IdentityBasis == "" {
		d.IdentityBasis = "commit"
		if gitObjectID(job.WorkflowBlobSHA) {
			d.IdentityBasis = "workflow_blob"
		}
	}
	d.Missing = []string{}
	q, start, finish := reportedTimes(*job)
	duration, queue := time.Duration(0), time.Duration(0)
	if q.IsZero() || start.IsZero() || finish.IsZero() || start.Before(q) || finish.Before(start) || finish.Sub(start) < time.Millisecond {
		d.Missing = append(d.Missing, "GitHub reported queue and execution timestamps")
	} else {
		duration = finish.Sub(start)
		queue = start.Sub(q)
	}
	m := w.Metrics
	if m == nil || !m.Complete || duration > 0 && m.DurationMillis+2000 < duration.Milliseconds() {
		d.Missing = append(d.Missing, "complete worker metrics")
	}
	if d.Concurrency < 1 {
		d.Missing = append(d.Missing, "observed execution concurrency")
	}
	if w.RequestedAt.IsZero() || w.RetiredAt.Before(w.RequestedAt) {
		d.Missing = append(d.Missing, "worker allocation timestamps")
	}
	current, _, _ := s.cfg.shape(w.Size)
	if (d.HourlyRateMicros == nil && current.HourlyMicros > 0) || (d.HourlyRateMicros != nil && *d.HourlyRateMicros != current.HourlyMicros) {
		d.Missing = append(d.Missing, "rate changed during allocation")
	}
	d.MeasurementComplete = len(d.Missing) == 0
	if d.EstimatedCostMicros == nil {
		d.Missing = append(d.Missing, "regional cost estimate")
		if d.HourlyRateMicros != nil {
			d.MeasurementComplete = false
		}
	}
	if job.Attempt < 1 {
		d.Missing = append(d.Missing, "GitHub run attempt")
		d.MeasurementComplete = false
		return nil
	}
	ob := sizing.Observation{Sequence: state.Policy.LastSequence + 1, JobID: job.ID, Attempt: job.Attempt, Size: w.Size, FinishedAt: finish, Duration: duration, Queue: queue, Concurrency: d.Concurrency, Complete: d.MeasurementComplete, Outcome: observationOutcome(*job, m)}
	if ob.FinishedAt.IsZero() {
		ob.FinishedAt = now.UTC()
	}
	if m != nil {
		ob.CPUCoreMillis = int64(m.CPUTimeMicros / 1000)
		ob.PeakMemoryMiB = int64((m.PeakMemoryBytes + 1048575) / 1048576)
	}
	if d.EstimatedCostMicros != nil {
		ob.CostMicros = *d.EstimatedCostMicros
	}
	decision, err := sizing.Observe(s.cfg.sizingPolicy(), &state.Policy, ob)
	if err != nil {
		return err
	}
	state.Revision++
	if !start.IsZero() && d.Concurrency > 0 {
		burst := sizing.Burst{Sequence: state.Bursts.LastSequence + 1, RunID: job.RunID, StartedAt: start, PeakConcurrency: d.Concurrency, Complete: d.MeasurementComplete && ob.Outcome == sizing.Success}
		if len(state.Bursts.Samples) == 0 || start.After(state.Bursts.Samples[len(state.Bursts.Samples)-1].StartedAt) {
			if err := sizing.ObserveBurst(&state.Bursts, burst); err != nil {
				return err
			}
		}
	}
	// Speculative allocations are disabled by default; the history is
	// persisted independently so later opt-in uses real recurring samples.
	if d.PrewarmRule == "" {
		prewarmChoice(d, s.prewarmEnabled(), state)
	}
	if err := indexWarmCandidate(j, &state); err != nil {
		return err
	}
	d.ObservationSequence = ob.Sequence
	d.NextDecision = &decision
	if decision.Changed {
		job.Events = addEvent(job.Events, "sizing_decision", now, "controller", decision.Reason)
	}
	return j.PutMeta(sizingKind, state.Policy.WorkloadKey, state)
}

func (s *Server) currentSizing(ctx context.Context, job *contract.Job) error {
	if !s.cfg.sizingEnabled() {
		return nil
	}
	if job.Sizing == nil {
		job.Sizing = &contract.JobSizing{ObservedAt: s.now().UTC(), Missing: []string{"no sizing observations available for this job"}}
		return nil
	}
	copy := *job.Sizing
	job.Sizing = &copy
	if job.Sizing.WorkloadKey == "" {
		return nil
	}
	var state workloadSizing
	if err := s.store.GetMeta(ctx, sizingKind, job.Sizing.WorkloadKey, &state); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if state.PolicySignature != policySignature(s.cfg.sizingPolicy()) {
		choice := s.defaultChoice("configuration_changed", "Configuration changed; waiting for new reservation.")
		job.Sizing.NextDecision = &choice
		return nil
	}
	decision, err := sizing.Select(s.cfg.sizingPolicy(), state.Policy)
	if err != nil {
		return err
	}
	job.Sizing.NextDecision = &decision
	return nil
}
func (s *Server) sizingHTTP(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		fail(w, 400, "invalid job id")
		return
	}
	job, err := s.store.GetJob(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		fail(w, 404, "job not found")
		return
	}
	if err != nil {
		fail(w, 503, "job unavailable")
		return
	}
	if err := s.currentSizing(r.Context(), &job); err != nil {
		fail(w, 503, "sizing unavailable")
		return
	}
	if job.Sizing == nil {
		job.Sizing = &contract.JobSizing{ObservedAt: s.now().UTC(), Missing: []string{"sizing is not configured"}}
	}
	writeJSON(w, job.Sizing)
}
