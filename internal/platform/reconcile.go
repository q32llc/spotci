package platform

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/placement"
)

type poolView struct {
	RunnerParity       contract.RunnerParity
	DispatchRevision   uint64
	DispatchedRevision uint64
	ContainerSlots     int
	Workers            map[string]*worker
	Requests           map[int64]time.Time
	RequestSizes       map[int64]string
	RequestPools       map[int64]string
	RegionHealth       map[string]placement.PoolHealth
	WarmPending        map[string]warmAllocation
	WarmReservedMicros int64
	Policy             poolPolicy
	PendingOperations  map[string]bool
	Recoveries         map[int64]recoveryCandidate
	ObservedAt         time.Time
	Active             []contract.Job
}

func viewState(st state) poolView {
	st.normalize()
	return poolView{RunnerParity: st.RunnerParity, DispatchRevision: st.DispatchRevision, DispatchedRevision: st.DispatchedRevision, ContainerSlots: len(st.ContainerRegistrations), Workers: st.Workers, Requests: st.Requests, RequestSizes: st.RequestSizes, RequestPools: st.RequestPools, RegionHealth: st.RegionHealth, WarmPending: st.WarmPending, WarmReservedMicros: st.WarmBudget.ReservedMicros, Policy: st.Policy, PendingOperations: st.PendingOperations, Recoveries: st.Recoveries, ObservedAt: st.ObservedAt}
}
func (s *Server) snapshot(ctx context.Context) (poolView, error) {
	v, err := s.store.ReadPool(ctx)
	sort.Slice(v.Active, func(i, j int) bool { return v.Active[i].ID < v.Active[j].ID })
	return v, err
}
func (s *Server) hardLimit() int {
	if s.cfg.MaxCapacity > 0 {
		return s.cfg.MaxCapacity
	}
	return 2
}
func (p poolPolicy) limit(now time.Time, hard int) int {
	if p.Limit > 0 && now.Before(p.ScaleExpiresAt) {
		return min(p.Limit, hard)
	}
	return 1
}
func (v poolView) queued() int64 {
	for _, job := range v.Active {
		if job.Status != "queued" || job.CancelRequested || (job.Execution != nil && job.Execution.Mode != "disposable_vm") {
			continue
		}
		reserved := false
		for _, wr := range v.Workers {
			if wr.Candidate == job.ID && wr.Assigned == 0 && wr.Phase != "retire" {
				reserved = true
				break
			}
		}
		if !reserved {
			return job.ID
		}
	}
	return 0
}
func (v poolView) pendingJobs() []int64 {
	var ids []int64
	for _, j := range v.Active {
		if j.Status != "queued" || j.CancelRequested || (j.Execution != nil && j.Execution.Mode != "disposable_vm") {
			continue
		}
		reserved := false
		for _, w := range v.Workers {
			if w.Candidate == j.ID && w.Assigned == 0 && w.Phase != "retire" {
				reserved = true
				break
			}
		}
		if !reserved {
			ids = append(ids, j.ID)
		}
	}
	return ids
}
func (v poolView) hasDemand(id int64) bool {
	for _, j := range v.Active {
		if j.ID == id && j.Status == "queued" && !j.CancelRequested && (j.Execution == nil || j.Execution.Mode == "disposable_vm") {
			return true
		}
	}
	return false
}
func member(ob Observation, id, name string) *Instance {
	for i := range ob.Instances {
		m := &ob.Instances[i]
		if m.ID == id || (m.ID == "" && m.Name == name) {
			return m
		}
	}
	return nil
}

// Empty or definitively failed launches can be canceled by lowering the
// desired target. Unidentified pending machines may still materialize.
func onlyFailedPlaceholders(ob Observation) bool {
	for _, instance := range ob.Instances {
		if instance.ID != "" || !instance.CapacityExhausted {
			return false
		}
	}
	return true
}

func settled(m Instance) bool { return m.Settled() }

func (s *Server) Reconcile(ctx context.Context) error {
	return withLease(ctx, s.store, randomOwner(), s.now(), func(ctx context.Context) error {
		snapshot, err := s.store.ReadPool(ctx)
		if err != nil {
			return err
		}
		if err := s.reconcile(ctx); err != nil {
			return err
		}
		return s.store.Update(ctx, func(st *state, _ jobs) error {
			st.ObservedAt = s.now()
			st.ackDispatch(snapshot.DispatchRevision)
			return nil
		})
	})
}
func (s *Server) reconcile(ctx context.Context) error {
	if err := s.reconcileOperations(ctx); err != nil {
		return err
	}
	v, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	ob, err := s.provider.Observe(ctx)
	s.observeRunnerParity(ctx, v, ob, err)
	if err != nil {
		return err
	}
	if ob.Target > s.hardLimit() || len(ob.Instances) > s.hardLimit() {
		return errors.New("pool exceeds configured hard capacity; investigate drift")
	}
	now := s.now()
	var retired []*worker
	deferCapacity := false
	for _, wr := range v.Workers {
		if member(ob, wr.InstanceID, wr.Name) != nil {
			if !wr.AbsentAt.IsZero() {
				if err := s.store.Update(ctx, func(st *state, _ jobs) error {
					w := st.Workers[wr.InstanceID]
					if w != nil {
						w.AbsentAt = time.Time{}
						w.AbsentWhileRunning = false
						w.AbsentIdentityPending = false
					}
					return nil
				}); err != nil {
					return err
				}
			}
			continue
		}
		// Persist loss evidence before refreshing GitHub's terminal stage or
		// attempting registration cleanup. A busy stale registration can be
		// retried without losing the worker's identity or recovery candidate.
		confirmed, err := s.markLost(ctx, wr, now)
		if err != nil {
			return err
		}
		if !confirmed {
			continue
		}
		if err := s.removeWorkerRegistration(ctx, wr); err != nil {
			slog.Warn("Absent worker registration cleanup pending", "error", err)
			continue
		}
		if err := s.finishWorker(ctx, wr, now, "Worker absent from pool"); err != nil {
			return err
		}
		if wr.Phase == "retire" && wr.AbsentAt.IsZero() && wr.Assigned != 0 {
			retired = append(retired, wr)
		} else {
			deferCapacity = true
		}
	}
	if err := s.enrichWorkloadIdentities(ctx, v); err != nil {
		return err
	}
	if err := s.refreshKnownJobs(ctx, v); err != nil {
		return err
	}
	if err := s.discoverDemand(ctx); err != nil {
		return err
	}
	if err := s.resolveExecutionChoices(ctx); err != nil {
		return err
	}
	if err := s.reconcileContainerHost(ctx); err != nil {
		return err
	}
	if err := s.reconcileRecovery(ctx); err != nil {
		return err
	}
	if deferCapacity {
		return nil
	}
	if len(retired) > 0 {
		// A registered worker can exit before GitHub's assignment or terminal
		// update arrives. Keep the existing reconciliation boundary unless
		// each retired worker had an observed assignment that is now terminal.
		for _, wr := range retired {
			job, err := s.store.GetJob(ctx, wr.Assigned)
			if err != nil {
				return err
			}
			if job.Status != "completed" {
				return nil
			}
		}
		// Normal retirement has released the runner registration and durable
		// reservation. Reobserve the provider before reserving its replacement.
		// A stale or reappearing instance must not count as released capacity.
		ob, err = s.provider.Observe(ctx)
		if err != nil {
			return err
		}
		if ob.Target > s.hardLimit() || len(ob.Instances) > s.hardLimit() {
			return errors.New("pool exceeds configured hard capacity; investigate drift")
		}
		for _, wr := range retired {
			if member(ob, wr.InstanceID, wr.Name) != nil {
				return nil
			}
		}
		now = s.now()
	}
	v, err = s.snapshot(ctx)
	if err != nil {
		return err
	}
	limit := max(0, v.Policy.limit(now, s.hardLimit())-v.ContainerSlots)
	for _, wr := range v.Workers {
		m := member(ob, wr.InstanceID, wr.Name)
		if m == nil {
			continue
		}
		if m.ID == "" {
			continue
		}
		if wr.Phase == "warm" {
			continue
		}
		retire := wr.Phase == "retire" || wr.Phase == "claiming" && now.Sub(wr.Seen) > 2*time.Minute || now.Sub(wr.Seen) > 5*time.Minute || len(v.Active) == 0
		if wr.Phase == "boot" && (wr.DrainOperation != "" || v.Policy.Paused || !v.hasDemand(wr.Candidate)) {
			retire = true
		}
		if unassignedOffer(wr) && (retire || expiredOffer(v, wr, now)) {
			withdrawn, err := s.withdrawOffer(ctx, wr, now)
			if err != nil {
				return err
			}
			if withdrawn {
				return nil // Reobserve after the exact registration is withdrawn.
			}
			continue // A busy or unconfirmed registration still owns capacity.
		}
		if retire {
			if s.waitForFinalMetrics(wr, now) {
				continue
			}
			if err := s.markRetire(ctx, wr, now); err != nil {
				return err
			}
			if settled(*m) {
				if err := s.provider.Delete(ctx, *m); err != nil {
					return err
				}
				return nil // Reobserve target before changing another instance.
			}
		}
	}
	if s.cfg.sizingEnabled() {
		return s.reconcileSizedCapacity(ctx, v, ob, now)
	}
	queued := v.pendingJobsForLocation(s.cfg.Region)
	// Running/registered workers already occupy slots. Keep assigned workers
	// even when a temporary cap expires or a pool is paused.
	live := 0
	for _, w := range v.Workers {
		if w.Phase != "retire" && w.Phase != "lost" {
			live++
		}
	}
	desired := min(limit, live+len(queued))
	if v.Policy.Paused {
		desired = live
	}
	desired = max(live, desired)
	// Unclaimed capacity can be removed safely, without resizing down a
	// managed group containing live workers (which could select an arbitrary VM).
	for _, m := range ob.Instances {
		if memberWorker(v.Workers, m) != nil {
			continue
		}
		expired := false
		for _, at := range v.Requests {
			if now.Sub(at) > 8*time.Minute {
				expired = true
			}
		}
		if m.ID != "" && (ob.Target > desired || expired) && settled(m) {
			if err := s.provider.Delete(ctx, m); err != nil {
				return err
			}
			return s.store.Update(ctx, func(st *state, _ jobs) error { st.Requests = map[int64]time.Time{}; return nil })
		}
	}
	if onlyFailedPlaceholders(ob) && live == 0 && ob.Target > 0 {
		expired := false
		for _, at := range v.Requests {
			if now.Sub(at) > 8*time.Minute {
				expired = true
			}
		}
		if desired == 0 || expired {
			if err := s.provider.Resize(ctx, 0); err != nil {
				return err
			}
			return s.store.Update(ctx, func(st *state, _ jobs) error { st.Requests = map[int64]time.Time{}; return nil })
		}
	}
	if desired <= ob.Target || v.Policy.Paused {
		return nil
	}
	// Existing retirements must settle before allocating their replacement.
	for _, w := range v.Workers {
		if w.Phase == "retire" || w.Phase == "lost" {
			return nil
		}
	}
	if len(ob.Instances) > ob.Target {
		return nil
	}
	actualDesired := 0
	if err := s.store.Update(ctx, func(st *state, j jobs) error {
		if st.Policy.Paused {
			return errNoDemand
		}
		current := viewState(*st)
		for id := range st.Active {
			job, err := j.Get(id)
			if err != nil {
				return err
			}
			current.Active = append(current.Active, job)
		}
		sort.Slice(current.Active, func(i, j int) bool { return current.Active[i].ID < current.Active[j].ID })
		ids := current.pendingJobsForLocation(s.cfg.Region)
		actualDesired = min(desired, max(0, st.Policy.limit(now, s.hardLimit())-len(st.ContainerRegistrations)), live+len(ids))
		if actualDesired <= ob.Target {
			return errNoDemand
		}
		valid := map[int64]bool{}
		for _, id := range ids {
			valid[id] = true
		}
		for id := range st.Requests {
			if !valid[id] {
				delete(st.Requests, id)
			}
		}
		for _, id := range ids {
			if len(st.Requests) >= actualDesired-live {
				break
			}
			if _, ok := st.Requests[id]; ok {
				continue
			}
			job, err := j.Get(id)
			if err != nil {
				return err
			}
			_, allowed, err := s.queuePlacement(st, &job, s.cfg.DefaultSize, nil, now)
			if err != nil {
				return err
			}
			if !allowed {
				continue
			}
			st.Requests[id] = now
			job.Events = addEvent(job.Events, "capacity_requested", now, "controller", "Requested a worker")
			if err := j.Put(job); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		if errors.Is(err, errNoDemand) {
			return nil
		}
		return err
	}
	return s.provider.Resize(ctx, actualDesired)
}
func memberWorker(ws map[string]*worker, m Instance) *worker {
	if w := ws[m.ID]; w != nil {
		return w
	}
	if m.ID == "" {
		for _, w := range ws {
			if w.Name == m.Name {
				return w
			}
		}
	}
	return nil
}

var errNoDemand = errors.New("queued demand changed")

func (s *Server) markRetire(ctx context.Context, wr *worker, now time.Time) error {
	return s.store.Update(ctx, func(st *state, j jobs) error {
		w := st.Workers[wr.InstanceID]
		if w == nil || w.Generation != wr.Generation {
			return nil
		}
		w.Phase = "retire"
		return recordWorkerEvent(w, j, "retirement_requested", now, "controller", "Worker retirement requested")
	})
}
func (s *Server) finishWorker(ctx context.Context, wr *worker, now time.Time, detail string) error {
	return s.store.Update(ctx, func(st *state, j jobs) error {
		w := st.Workers[wr.InstanceID]
		if w == nil || w.Generation != wr.Generation {
			return nil
		}
		if err := recordWorkerEvent(w, j, "retired", now, "controller", detail); err != nil {
			return err
		}
		w.RetiredAt = now
		if w.Assigned != 0 {
			job, err := j.Get(w.Assigned)
			if err != nil {
				return err
			}
			if err := s.recordSizingObservation(j, &job, w, now); err != nil {
				return err
			}
			if err := j.Put(job); err != nil {
				return err
			}
		}
		if err := j.PutWorker(*w); err != nil {
			return err
		}
		if w.DrainOperation != "" {
			status, message := "succeeded", "Worker retired"
			for _, e := range w.Events {
				if e.Kind == "loss_unknown" {
					status, message = "failed", "Worker disappeared during drain"
					break
				}
			}
			if err := completeOperation(st, j, w.DrainOperation, status, message, now); err != nil {
				return err
			}
		}
		delete(st.Workers, w.InstanceID)
		delete(st.Requests, w.Candidate)
		delete(st.RequestSizes, w.Candidate)
		delete(st.RequestPools, w.Candidate)
		return nil
	})
}
func recordWorkerEvent(w *worker, j jobs, kind string, now time.Time, source, detail string) error {
	w.Events = addEvent(w.Events, kind, now, source, detail)
	id := w.Assigned
	if id == 0 {
		id = w.Candidate
	}
	if id == 0 {
		return nil
	}
	job, err := j.Get(id)
	if err != nil {
		return err
	}
	job.Events = addEvent(job.Events, kind, now, source, detail)
	return j.Put(job)
}
func (s *Server) Worker(ctx context.Context, e contract.WorkerEvent) (contract.WorkerResponse, error) {
	out := contract.WorkerResponse{Generation: e.Generation, Action: "wait"}
	if e.Generation <= 0 || e.InstanceID == "" || e.InstanceName == "" {
		out.Action = "retire"
		return out, nil
	}
	err := withLease(ctx, s.store, randomOwner(), s.now(), func(ctx context.Context) error {
		var err error
		out, err = s.worker(ctx, e)
		return err
	})
	return out, err
}
func (s *Server) worker(ctx context.Context, e contract.WorkerEvent) (contract.WorkerResponse, error) {
	out := contract.WorkerResponse{Generation: e.Generation, Action: "wait"}
	now := s.now()
	v, err := s.snapshot(ctx)
	if err != nil {
		return out, err
	}
	wr := v.Workers[e.InstanceID]
	if wr != nil && (wr.Generation != e.Generation || wr.Name != e.InstanceName) {
		out.Action = "retire"
		return out, nil
	}
	if e.Kind == "claim" && wr != nil && wr.Phase == "warm" {
		if wr.Generation != e.Generation || wr.Name != e.InstanceName {
			out.Action = "retire"
			return out, nil
		}
		action, err := s.warmClaim(ctx, wr, now)
		if err != nil {
			return out, err
		}
		if action != "promoted" {
			out.Action = action
			return out, nil
		}
		v, err = s.snapshot(ctx)
		if err != nil {
			return out, err
		}
		wr = v.Workers[e.InstanceID]
	}
	var actualShape, actualPool, actualLocation string
	if e.Kind == "boot" || e.Kind == "claim" {
		ob, err := s.provider.Observe(ctx)
		if err != nil {
			return out, err
		}
		m := member(ob, e.InstanceID, e.InstanceName)
		if ob.Target > 0 && (len(ob.Instances) == 0 || m != nil && m.ID == "") {
			return out, errBusy
		}
		if m == nil || m.ID != e.InstanceID || m.Name != e.InstanceName || m.EffectiveGeneration() != e.Generation || ob.Target < 1 || ob.Target > s.hardLimit() || len(ob.Instances) > s.hardLimit() {
			out.Action = "retire"
			return out, nil
		}
		actualShape, actualPool, actualLocation = m.MachineType, m.PoolName, m.Location
		if actualLocation == "" {
			actualLocation = s.regionForPool(actualPool)
		}
		if s.cfg.sizingEnabled() && (actualShape == "" || !s.validShapePool(actualShape, actualPool) || wr != nil && wr.Size != "" && (wr.Size != actualShape || (wr.PoolName != "" && wr.PoolName != actualPool) || (wr.Location != "" && wr.Location != actualLocation))) {
			out.Action = "retire"
			return out, nil
		}

	}
	if e.Kind == "boot" {
		if wr != nil {
			if wr.Phase != "boot" && wr.Phase != "warm" {
				out.Action = "retire"
				return out, s.markRetire(ctx, wr, now)
			}
			return out, nil
		}
		candidate := v.queuedForLocation(s.cfg.Region)
		warmID := ""
		if s.cfg.sizingEnabled() {
			candidate = s.candidateForPool(v, actualShape, actualPool)
			if candidate == 0 {
				warmID = s.warmForPool(v, actualShape, actualPool, now)
			}
		}
		if candidate == 0 && warmID == "" || v.Policy.Paused || len(v.Workers)+v.ContainerSlots >= v.Policy.limit(now, s.hardLimit()) {
			out.Action = "retire"
			return out, nil
		}
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			if st.Policy.Paused {
				return errNoDemand
			}
			if warmID != "" {
				warm, ok := st.WarmPending[warmID]
				if !ok || warm.Remaining < 1 || !now.Before(warm.Reservation.ExpiresAt) || !s.prewarmEnabled() {
					return errNoDemand
				}
				w := &worker{InstanceID: e.InstanceID, Name: e.InstanceName, Generation: e.Generation, Phase: "warm", Seen: now, Size: actualShape, PoolName: actualPool, Location: actualLocation, RequestedAt: warm.Reservation.StartsAt, WarmReservation: warmID, WarmWorkloadKey: warm.Reservation.WorkloadKey, WarmExpiresAt: warm.Reservation.ExpiresAt}
				st.Workers[e.InstanceID] = w
				warm.Remaining--
				if warm.Remaining == 0 {
					delete(st.WarmPending, warmID)
				} else {
					st.WarmPending[warmID] = warm
				}
				return recordWorkerEvent(w, j, "prewarm_booted", now, "worker", "Warm VM supervisor started")
			}
			job, err := j.Get(candidate)
			if err != nil {
				return err
			}
			if job.Status != "queued" || job.CancelRequested || !acceptsLocation(job, actualLocation) {
				return errNoDemand
			}
			w := &worker{InstanceID: e.InstanceID, Name: e.InstanceName, Generation: e.Generation, Candidate: candidate, Phase: "boot", Seen: now, Size: actualShape, PoolName: actualPool, Location: actualLocation, RequestedAt: st.Requests[candidate]}
			if job.Placement != nil {
				w.PlacementGeneration = job.Placement.Generation
			}
			st.Workers[e.InstanceID] = w
			delete(st.Requests, candidate)
			delete(st.RequestSizes, candidate)
			delete(st.RequestPools, candidate)
			if err := s.recordRegionRecovery(st, j, w, now); err != nil {
				return err
			}
			return recordWorkerEvent(w, j, "booting", now, "worker", "VM supervisor started in "+actualLocation)
		})
		if errors.Is(err, errNoDemand) {
			out.Action = "retire"
			return out, nil
		}
		return out, err
	}
	if wr == nil || wr.Generation != e.Generation || wr.Name != e.InstanceName {
		out.Action = "retire"
		return out, nil
	}
	switch e.Kind {
	case "claim":
		if wr.Phase != "boot" || wr.DrainOperation != "" || v.Policy.Paused || len(v.Workers)+v.ContainerSlots > v.Policy.limit(now, s.hardLimit()) || !v.hasDemand(wr.Candidate) {
			out.Action = "retire"
			return out, s.markRetire(ctx, wr, now)
		}
		name := fmt.Sprintf("spotci-%s-%d", e.InstanceID, e.Generation)
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			w := st.Workers[e.InstanceID]
			job, err := j.Get(w.Candidate)
			if err != nil {
				return err
			}
			if !acceptsLocation(job, actualLocation) {
				return errNoDemand
			}
			w.RunnerName = name
			w.RunnerGroupID = s.cfg.RunnerGroupID
			w.Phase = "claiming"
			w.Seen = now
			return recordWorkerEvent(w, j, "registration_requested", now, "controller", "Requested JIT registration")
		})
		if errors.Is(err, errNoDemand) {
			out.Action = "retire"
			return out, s.markRetire(ctx, wr, now)
		}
		if err != nil {
			return out, err
		}
		var registration Registration
		candidate, candidateErr := s.store.GetJob(ctx, wr.Candidate)
		if candidateErr != nil {
			return out, candidateErr
		}
		location := wr.Location
		if location == "" {
			location = s.cfg.Region
		}
		if candidate.Execution != nil && candidate.Execution.RouteLabel != "" {
			routed, ok := s.github.(routedGitHub)
			if !ok {
				return out, errors.New("route-specific VM registration unavailable")
			}
			registration, err = routed.RegisterVMRoute(ctx, name, candidate.Execution.RouteLabel, location)
		} else if regional, ok := s.github.(interface {
			RegisterInLocation(context.Context, string, string) (Registration, error)
		}); ok {
			location := wr.Location
			if location == "" {
				location = s.cfg.Region
			}
			registration, err = regional.RegisterInLocation(ctx, name, location)
		} else if s.cfg.regionalEnabled() {
			err = errors.New("regional runner registration unavailable")
		} else {
			registration, err = s.github.Register(ctx, name)
		}
		if err != nil {
			slog.Warn("JIT registration failed", "error", err)
			out.Action = "retire"
			return out, s.markRetire(ctx, wr, now)
		}
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			w := st.Workers[e.InstanceID]
			w.RunnerID = registration.ID
			w.Phase = "registered"
			w.Seen = now
			return recordWorkerEvent(w, j, "registered", now, "github", "Runner registration created")
		})
		if err != nil {
			return out, err
		}
		out.Action = "run"
		out.JIT = registration.JIT
		out.RunnerName = registration.Name
		return out, nil
	case "heartbeat":
		if wr.Phase == "retire" && !s.waitForFinalMetrics(wr, now) || wr.Phase == "lost" {
			out.Action = "retire"
			return out, nil
		}
		return out, s.store.Update(ctx, func(st *state, j jobs) error {
			w := st.Workers[e.InstanceID]
			w.Seen = now
			s.acceptMetrics(w, e, now)
			return s.updateAssignedSizing(j, w, now)
		})
	case "exit", "interrupted":
		out.Action = "retire"
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			st.requestDispatch()
			w := st.Workers[e.InstanceID]
			priorPhase := w.Phase
			w.Phase = "retire"
			w.Seen = now
			w.ExitSeen = true
			s.acceptMetrics(w, e, now)
			if err := s.updateAssignedSizing(j, w, now); err != nil {
				return err
			}
			if e.Kind == "interrupted" {
				if err := recordWorkerEvent(w, j, "worker_interrupted", now, "worker", "Supervisor interrupted by shutdown signal"); err != nil {
					return err
				}
				if priorPhase != "retire" && w.Assigned != 0 {
					job, err := j.Get(w.Assigned)
					if err != nil {
						return err
					}
					if job.Status == "in_progress" && workerOwnsJob(w, job) && !job.CancelRequested {
						rec := recoveryCandidate{JobID: job.ID, WorkerID: w.InstanceID, RunnerID: w.RunnerID, RunnerName: w.RunnerName, Generation: w.Generation, Project: s.cfg.Project, RunID: job.RunID, Attempt: job.Attempt, DetectedAt: now, Status: "waiting"}
						if err := recordWorkerEvent(w, j, "worker_lost", now, "worker", "Supervisor shutdown interrupted an assigned running job"); err != nil {
							return err
						}
						return recoveryEvent(st, j, rec, "recovery_waiting", "Waiting for worker removal and terminal GitHub outcome", now, false)
					}
					if job.Status == "in_progress" && plausibleWorkerIdentity(w, job) {
						w.AbsentIdentityPending = true
						return recordWorkerEvent(w, j, "runner_identity_pending", now, "controller", "Awaiting GitHub's exact runner identity after supervisor interruption")
					}
				}
				return nil
			}
			return recordWorkerEvent(w, j, "worker_exit", now, "worker", "Runner process exited")
		})
		if err == nil && s.dispatcher != nil {
			if dispatchErr := s.dispatchPending(ctx); dispatchErr != nil {
				slog.Warn("worker exit dispatch failed", "error", dispatchErr)
			}
		}
		return out, err
	default:
		return out, errors.New("unknown worker event")
	}
}
