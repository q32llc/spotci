package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/executor"
)

type containerRegistration struct {
	Identity      executor.Identity
	JobID         int64
	RunnerName    string
	RunnerID      int64
	RunnerGroupID int64
	Seen          time.Time
	Registered    bool
	StopOperation string
}

func (r containerRegistration) runnerReference(defaultGroup int64) RunnerReference {
	group := r.RunnerGroupID
	if group == 0 {
		group = defaultGroup
	}
	return RunnerReference{ID: r.RunnerID, Name: r.RunnerName, GroupID: group}
}

func ensureContainerState(st *state) {
	if st.ContainerLedger.Version == 0 {
		st.ContainerLedger = executor.New()
	}
	if st.ContainerRegistrations == nil {
		st.ContainerRegistrations = map[string]containerRegistration{}
	}
	if st.ContainerAbsent == nil {
		st.ContainerAbsent = map[string]time.Time{}
	}
	if st.ContainerAbsentAssigned == nil {
		st.ContainerAbsentAssigned = map[string]bool{}
	}
	if st.ContainerHostSeen == nil {
		st.ContainerHostSeen = map[string]time.Time{}
	}
}

func (s *Server) resolveExecutionChoices(ctx context.Context) error {
	view, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	for _, job := range view.Active {
		if job.Status != "queued" || job.Execution == nil || job.Execution.Mode != "pending" {
			continue
		}
		selected := s.selectExecution(ctx, job)
		if err = s.store.Update(ctx, func(_ *state, j jobs) error {
			current, err := j.Get(job.ID)
			if err != nil {
				return err
			}
			if current.Status == "queued" && current.Execution != nil && current.Execution.Mode == "pending" {
				current.Execution = selected
				current.Events = addEvent(current.Events, "executor_selected", s.now(), "controller", selected.Reason)
				return j.Put(current)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) containerHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.Containers.Enabled {
		fail(w, 404, "container executor disabled")
		return
	}
	identity, err := s.authorize(r, s.cfg.Containers.ServiceAccount)
	if err != nil || identity.Account != s.cfg.Project || identity.InstanceID == "" || identity.InstanceName == "" {
		fail(w, 403, "container host identity denied")
		return
	}
	host, ok := s.containerHost(r.Context(), identity.InstanceID, identity.InstanceName)
	if !ok {
		fail(w, 403, "container host not approved")
		return
	}
	var event contract.ContainerEvent
	if err = json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&event); err != nil || event.InstanceID != identity.InstanceID || event.InstanceName != identity.InstanceName {
		fail(w, 400, "invalid container event")
		return
	}
	var response contract.ContainerResponse
	err = withLease(r.Context(), s.store, randomOwner(), s.now(), func(ctx context.Context) error {
		var eventErr error
		response, eventErr = s.containerEvent(ctx, host, event)
		return eventErr
	})
	if err != nil {
		if errors.Is(err, errBusy) {
			fail(w, 503, "retry container event")
		} else {
			fail(w, 400, "container event rejected")
		}
		return
	}
	writeJSON(w, response)
}

func slotIdentity(i contract.ContainerIdentity) executor.Identity {
	return executor.Identity{HostID: i.HostID, JobKey: i.JobKey, Generation: i.Generation}
}
func wireIdentity(i executor.Identity) contract.ContainerIdentity {
	return contract.ContainerIdentity{HostID: i.HostID, JobKey: i.JobKey, Generation: i.Generation}
}
func assignment(slot executor.Slot) *contract.ContainerAssignment {
	limits := slot.Decision.Limits
	return &contract.ContainerAssignment{Identity: wireIdentity(slot.Identity), Image: slot.Decision.Image, CPUMillis: limits.CPUMillis, MemoryMiB: limits.MemoryMiB, PIDs: limits.PIDs, WorkspaceMiB: limits.WorkspaceMiB}
}
func containerRunnerName(i executor.Identity) string {
	sum := sha256.Sum256([]byte(i.Key()))
	return "spotci-slot-" + hex.EncodeToString(sum[:16])
}

func (s *Server) containerPoll(ctx context.Context, host ContainerHostConfig, known []contract.ContainerIdentity) (contract.ContainerResponse, error) {
	out := contract.ContainerResponse{Action: "wait"}
	if err := s.store.Update(ctx, func(st *state, _ jobs) error {
		ensureContainerState(st)
		st.ContainerHostSeen[host.ID] = s.now()
		return nil
	}); err != nil {
		return out, err
	}
	if err := s.reapMissingContainerSlots(ctx, host, known); err != nil {
		return out, err
	}
	if err := s.resolveExecutionChoices(ctx); err != nil {
		return out, err
	}
	view, err := s.snapshot(ctx)
	if err != nil {
		return out, err
	}
	vmObserved, err := s.provider.Observe(ctx)
	if err != nil {
		return out, err
	}
	var selected *executor.Slot
	var registration containerRegistration
	var job contract.Job
	var route ContainerRoute
	now := s.now()
	for _, candidate := range view.Active {
		if candidate.Status != "queued" || candidate.CancelRequested || candidate.Execution == nil || candidate.Execution.Mode != executor.Container || candidate.Execution.SlotID != "" {
			continue
		}
		approved, ok := s.cfg.Containers.route(candidate)
		if !ok {
			continue
		}
		policy := executor.Policy{Enabled: true, Approvals: []executor.Approval{approved.Approval}}
		workload := executor.Workload{ID: candidate.ID, Attempt: candidate.Attempt, Repository: candidate.Repository, Workflow: approved.Approval.Workflow, Job: candidate.Name, Variant: candidate.SHA, Trusted: true, OptIn: true, CapabilitiesKnown: true}
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			selected = nil
			ensureContainerState(st)
			if st.Policy.Paused || len(st.ContainerRegistrations) >= s.cfg.Containers.MaxSlots || len(st.ContainerRegistrations)+max(vmObserved.Target, len(st.Workers)+len(st.Requests)+pendingWarmCount(st)) >= st.Policy.limit(now, s.hardLimit()) {
				return nil
			}
			current, err := j.Get(candidate.ID)
			if err != nil {
				return err
			}
			if current.Status != "queued" || current.CancelRequested || current.Execution == nil || current.Execution.Mode != executor.Container || current.Execution.SlotID != "" {
				return nil
			}
			slot, created, err := st.ContainerLedger.Reserve(host.Host, workload, policy, now)
			if err != nil || !created {
				return err
			}
			claimed, ok := st.ContainerLedger.Claim(slot.Identity)
			if !ok {
				return errors.New("container reservation could not be claimed")
			}
			registration = containerRegistration{Identity: claimed.Identity, JobID: current.ID, RunnerName: containerRunnerName(claimed.Identity), RunnerGroupID: s.cfg.Containers.RunnerGroupID, Seen: now}
			st.ContainerRegistrations[registration.Identity.Key()] = registration
			current.Execution.SlotID = registration.Identity.Key()
			current.Execution.HostID = host.ID
			current.Execution.Generation = registration.Identity.Generation
			current.Events = addEvent(current.Events, "container_reserved", now, "controller", "Reserved an isolated container slot")
			current.Events = addEvent(current.Events, "registration_requested", now, "controller", "Requested restricted JIT runner registration")
			if err = j.Put(current); err != nil {
				return err
			}
			copy := claimed
			selected = &copy
			job = current
			route = approved
			return nil
		})
		if err != nil {
			return out, err
		}
		if selected != nil {
			break
		}
	}
	if selected == nil {
		return out, nil
	}
	github, ok := s.github.(routedGitHub)
	if !ok {
		return out, errors.New("restricted GitHub runner registration unavailable")
	}
	result, err := github.RegisterContainer(ctx, registration.RunnerName, job, route, s.cfg.Containers)
	if err != nil {
		// Never issue a second JIT listener for an uncertain registration.
		// Remove the deterministic registration before marking the slot absent;
		// no JIT was returned to the host on this failed request.
		if removeErr := s.removeContainerRegistration(ctx, registration); removeErr != nil {
			return out, removeErr
		}
		return out, s.store.Update(ctx, func(st *state, j jobs) error {
			st.ContainerLedger.Stop(registration.Identity, now)
			st.ContainerLedger.Released(registration.Identity, "")
			current, err := j.Get(registration.JobID)
			if err != nil {
				return err
			}
			current.Execution.Mode = executor.VM
			current.Execution.Reason = "Restricted container registration failed; using a disposable VM."
			current.Execution.SlotID = ""
			current.Execution.HostID = ""
			current.Execution.Generation = 0
			current.Events = addEvent(current.Events, "executor_fallback", now, "controller", current.Execution.Reason)
			delete(st.ContainerRegistrations, registration.Identity.Key())
			delete(st.ContainerLedger.Slots, registration.Identity.Key())
			delete(st.ContainerLedger.Jobs, registration.Identity.JobKey)
			return j.Put(current)
		})
	}
	err = s.store.Update(ctx, func(st *state, j jobs) error {
		current, ok := st.ContainerRegistrations[registration.Identity.Key()]
		if !ok || current.RunnerName != result.Name {
			return errors.New("container registration generation changed")
		}
		current.RunnerID = result.ID
		current.Registered = true
		current.Seen = now
		st.ContainerRegistrations[registration.Identity.Key()] = current
		observed, err := j.Get(current.JobID)
		if err != nil {
			return err
		}
		observed.Events = addEvent(observed.Events, "registered", now, "github", "Restricted container runner registered")
		return j.Put(observed)
	})
	if err != nil {
		return out, err
	}
	return contract.ContainerResponse{Action: "run", Assignment: assignment(*selected), JIT: result.JIT, RunnerName: result.Name}, nil
}

func (s *Server) containerEvent(ctx context.Context, host ContainerHostConfig, event contract.ContainerEvent) (contract.ContainerResponse, error) {
	if event.Kind == "poll" {
		return s.containerPoll(ctx, host, event.KnownSlots)
	}
	out := contract.ContainerResponse{Action: "stop"}
	if event.Identity == nil || event.Identity.HostID != host.ID || event.Identity.Generation == 0 {
		return out, errors.New("container event has wrong identity")
	}
	identity := slotIdentity(*event.Identity)
	now := s.now()
	var remove containerRegistration
	err := s.store.Update(ctx, func(st *state, j jobs) error {
		ensureContainerState(st)
		registration, ok := st.ContainerRegistrations[identity.Key()]
		if !ok || registration.Identity != identity {
			return nil
		}
		slot, ok := st.ContainerLedger.Slots[identity.Key()]
		if !ok {
			return nil
		}
		job, err := j.Get(registration.JobID)
		if err != nil {
			return err
		}
		if job.Execution == nil || job.Execution.SlotID != identity.Key() {
			return errors.New("container job attribution changed")
		}
		registration.Seen = now
		st.ContainerRegistrations[identity.Key()] = registration
		switch event.Kind {
		case "started":
			if !st.ContainerLedger.Started(identity, event.RuntimeID, now) && slot.RuntimeID != event.RuntimeID {
				return errors.New("container runtime generation mismatch")
			}
			if job.Status == "completed" || job.CancelRequested {
				st.ContainerLedger.Stop(identity, now)
			} else {
				out.Action = "wait"
			}
			job.Events = addEvent(job.Events, "booting", now, "worker", "Isolated container slot started")
		case "heartbeat":
			if slot.RuntimeID != event.RuntimeID || slot.RuntimeID == "" {
				return errors.New("container runtime generation mismatch")
			}
			if job.CancelRequested || (job.Status == "completed" && job.Conclusion == "cancelled") || slot.Phase == executor.Stopping {
				st.ContainerLedger.Stop(identity, now)
			} else {
				out.Action = "wait"
			}
		case "complete":
			if event.Metrics == nil || slot.RuntimeID != event.RuntimeID {
				return errors.New("container completion identity or metrics missing")
			}
			measured := event.Metrics
			if measured.DurationMillis < 0 || measured.CPUTimeMillis < 0 || measured.PeakMemoryMiB < 0 {
				return errors.New("invalid container measurements")
			}
			// Conservative allocated CPU share of the explicitly configured host
			// hourly estimate. Real cloud billing remains separate.
			cost := int64(float64(host.HourlyCostMicros)*float64(slot.Decision.Limits.CPUMillis)/float64(host.CPUMillis)*float64(measured.DurationMillis)/3600000.0 + 0.999999)
			metrics := executor.Metrics{Duration: time.Duration(measured.DurationMillis) * time.Millisecond, CPUMillis: measured.CPUTimeMillis, PeakMemoryMiB: measured.PeakMemoryMiB, CostMicros: cost, Complete: measured.Complete, Outcome: measured.Outcome}
			if slot.Phase == executor.Stopping && slot.Canceled {
				metrics.Outcome = "canceled"
				st.ContainerLedger.RecordStopped(identity, event.RuntimeID, metrics)
			} else if !st.ContainerLedger.Complete(identity, event.RuntimeID, metrics, now) && slot.Metrics == nil {
				return errors.New("container completion was not attributable")
			}
			job.Execution.CPUTimeMillis = measured.CPUTimeMillis
			job.Execution.PeakMemoryMiB = measured.PeakMemoryMiB
			job.Execution.DurationMillis = measured.DurationMillis
			job.Execution.EstimatedCostMicros = cost
			job.Execution.CostAssumption = "Configured host hourly estimate prorated by reserved CPU share and slot duration"
			job.Execution.MeasurementsComplete = measured.Complete
			job.Execution.Outcome = metrics.Outcome
			job.Events = addEvent(job.Events, "worker_exit", now, "worker", "Container runner exited")
		case "released":
			if slot.Phase != executor.Stopping {
				st.ContainerLedger.Stop(identity, now)
				slot = st.ContainerLedger.Slots[identity.Key()]
			}
			if slot.RuntimeID != "" && slot.RuntimeID != event.RuntimeID {
				return errors.New("container release identity mismatch")
			}
			remove = registration
		default:
			return errors.New("unknown container event")
		}
		return j.Put(job)
	})
	if err != nil {
		return out, err
	}
	if remove.RunnerName != "" || remove.RunnerID != 0 {
		if err = s.removeContainerRegistration(ctx, remove); err != nil {
			return out, err
		}
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			registration, ok := st.ContainerRegistrations[identity.Key()]
			if !ok {
				return nil
			}
			slot := st.ContainerLedger.Slots[identity.Key()]
			if !st.ContainerLedger.Released(identity, slot.RuntimeID) {
				return errors.New("container release not confirmed")
			}
			job, err := j.Get(registration.JobID)
			if err != nil {
				return err
			}
			job.Events = addEvent(job.Events, "retired", now, "controller", "Container workspace, network and runner removed")
			if registration.StopOperation != "" {
				if err := completeOperation(st, j, registration.StopOperation, "succeeded", "Selected container slot stopped and cleaned up", now); err != nil {
					return err
				}
			}
			// Preserve delayed GitHub assignment correlation without retaining
			// the active slot ledger indefinitely in the pool entity.
			wr := worker{InstanceID: host.ID, Name: host.InstanceName, Generation: int64(identity.Generation), RunnerName: registration.RunnerName, RunnerID: registration.RunnerID, RunnerGroupID: registration.RunnerGroupID, Candidate: job.ID, Assigned: job.ID, Phase: "retire", Seen: now}
			if registration.RunnerName != "" {
				if err = j.PutWorker(wr); err != nil {
					return err
				}
			}
			delete(st.ContainerRegistrations, identity.Key())
			delete(st.ContainerLedger.Slots, identity.Key())
			delete(st.ContainerLedger.Jobs, identity.JobKey)
			st.requestDispatch()
			return j.Put(job)
		})
	}
	if err == nil && (remove.RunnerName != "" || remove.RunnerID != 0) {
		_ = s.dispatchPending(ctx)
	}
	return out, err
}

func associateContainer(st *state, job *contract.Job, now time.Time) bool {
	for key, registration := range st.ContainerRegistrations {
		if !runnerMatches(*job, registration.RunnerID, registration.RunnerName) {
			continue
		}
		if registration.JobID != job.ID {
			job.Events = addEvent(job.Events, "executor_scope_mismatch", now, "controller", "Unexpected GitHub assignment to restricted container route; slot stop requested")
			st.ContainerLedger.Stop(registration.Identity, now)
			return true
		}
		job.InstanceID = registration.Identity.HostID
		job.Generation = int64(registration.Identity.Generation)
		if job.Status == "completed" && job.Conclusion == "cancelled" {
			st.ContainerLedger.Stop(registration.Identity, now)
		}
		st.ContainerRegistrations[key] = registration
		return true
	}
	return false
}

func containerOwnsJob(registration containerRegistration, job contract.Job) bool {
	return registration.JobID == job.ID && job.InstanceID == registration.Identity.HostID &&
		job.Generation == int64(registration.Identity.Generation) &&
		runnerMatches(job, registration.RunnerID, registration.RunnerName)
}

// The root-owned host polls with its durable journal inventory. A claimed
// registration missing from that inventory for two minutes can be removed only
// after the host reports absence; transport silence alone is never proof.
func (s *Server) reapMissingContainerSlots(ctx context.Context, host ContainerHostConfig, known []contract.ContainerIdentity) error {
	if len(known) > host.MaxSlots {
		return errors.New("container inventory exceeds configured host capacity")
	}
	present := map[string]bool{}
	for _, wire := range known {
		identity := slotIdentity(wire)
		if identity.HostID != host.ID || identity.Generation == 0 {
			return errors.New("invalid host inventory identity")
		}
		present[identity.Key()] = true
	}
	now := s.now()
	missing := []containerRegistration{}
	if err := s.store.Update(ctx, func(st *state, _ jobs) error {
		ensureContainerState(st)
		missing = nil
		for key, r := range st.ContainerRegistrations {
			if r.Identity.HostID == host.ID && !present[key] && now.Sub(r.Seen) > 2*time.Minute {
				missing = append(missing, r)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, r := range missing {
		if err := s.removeContainerRegistration(ctx, r); err != nil {
			return err
		}
		if err := s.store.Update(ctx, func(st *state, j jobs) error {
			current, ok := st.ContainerRegistrations[r.Identity.Key()]
			if !ok || current.Seen != r.Seen {
				return nil
			}
			slot, ok := st.ContainerLedger.Slots[r.Identity.Key()]
			if !ok {
				return nil
			}
			st.ContainerLedger.Stop(r.Identity, now)
			st.ContainerLedger.Released(r.Identity, slot.RuntimeID)
			job, err := j.Get(r.JobID)
			if err != nil {
				return err
			}
			if job.Execution != nil && job.Execution.SlotID == r.Identity.Key() {
				if slot.RuntimeID == "" && job.Status == "queued" && !job.CancelRequested {
					job.Execution.Mode = executor.VM
					job.Execution.Reason = "Container claim was not delivered; using a disposable VM."
					job.Execution.SlotID = ""
					job.Execution.HostID = ""
					job.Execution.Generation = 0
				} else {
					job.Execution.Outcome = "interrupted"
					job.Events = addEvent(job.Events, "loss_unknown", now, "controller", "Container slot absent from authenticated host inventory")
				}
			}
			if r.StopOperation != "" {
				if err := completeOperation(st, j, r.StopOperation, "succeeded", "Selected slot confirmed absent from authenticated host inventory", now); err != nil {
					return err
				}
			}
			delete(st.ContainerRegistrations, r.Identity.Key())
			delete(st.ContainerLedger.Slots, r.Identity.Key())
			delete(st.ContainerLedger.Jobs, r.Identity.JobKey)
			if slot.RuntimeID != "" && job.Status == "in_progress" && containerOwnsJob(current, job) && !job.CancelRequested {
				return s.recordContainerRecovery(st, j, job, current, now)
			}
			return j.Put(job)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) containerHost(ctx context.Context, id, name string) (ContainerHostConfig, bool) {
	if host, ok := s.cfg.Containers.host(id, name); ok {
		return host, true
	}
	if s.containerProvider == nil || s.cfg.Containers.ManagedPool == nil {
		return ContainerHostConfig{}, false
	}
	observed, err := s.containerProvider.Observe(ctx)
	if err != nil || observed.Target != 1 {
		return ContainerHostConfig{}, false
	}
	instance := member(observed, id, name)
	if instance == nil || instance.ID != id || instance.Name != name {
		return ContainerHostConfig{}, false
	}
	host := s.cfg.Containers.ManagedPool.Host
	host.ID = id
	host.InstanceName = name
	return host, true
}

// Managed shared capacity starts only on verified container demand and
// returns to zero once every reserved slot has confirmed cleanup.
func (s *Server) reconcileContainerHost(ctx context.Context) error {
	if s.containerProvider == nil {
		return nil
	}
	view, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	demand := false
	for _, job := range view.Active {
		if job.Status == "queued" && !job.CancelRequested && !view.Policy.Paused && job.Execution != nil && job.Execution.Mode == executor.Container && job.Execution.SlotID == "" {
			demand = true
			break
		}
	}
	if demand {
		vm, err := s.provider.Observe(ctx)
		if err != nil {
			return err
		}
		if vm.Target+view.ContainerSlots >= view.Policy.limit(s.now(), s.hardLimit()) {
			demand = false
		}
	}
	active := false
	var requested time.Time
	seen := map[string]time.Time{}
	if err = s.store.Update(ctx, func(st *state, _ jobs) error {
		ensureContainerState(st)
		active = len(st.ContainerRegistrations) > 0
		requested = st.ContainerRequestedAt
		for id, at := range st.ContainerHostSeen {
			seen[id] = at
		}
		return nil
	}); err != nil {
		return err
	}
	observed, err := s.containerProvider.Observe(ctx)
	if err != nil {
		return err
	}
	if observed.Target > 1 || len(observed.Instances) > 1 {
		return errors.New("managed container pool exceeds configured host cap")
	}
	if active {
		if err = s.recoverAbsentContainerHosts(ctx, observed); err != nil {
			return err
		}
		if err = s.store.Update(ctx, func(st *state, _ jobs) error { active = len(st.ContainerRegistrations) > 0; return nil }); err != nil {
			return err
		}
	}
	if demand || active {
		now := s.now()
		if observed.Target == 0 && len(observed.Instances) == 0 && !active {
			if err = s.store.Update(ctx, func(st *state, _ jobs) error {
				st.ContainerRequestedAt = now
				st.ContainerHostSeen = map[string]time.Time{}
				return nil
			}); err != nil {
				return err
			}
			return s.containerProvider.Resize(ctx, 1)
		}
		if demand && !active && observed.Target == 1 {
			if requested.IsZero() {
				return s.store.Update(ctx, func(st *state, _ jobs) error { st.ContainerRequestedAt = now; return nil })
			}
			if now.Sub(requested) > 8*time.Minute {
				if onlyFailedPlaceholders(observed) {
					return s.containerProvider.Resize(ctx, 0)
				}
				instance := observed.Instances[0]
				if instance.ID != "" && now.Sub(seen[instance.ID]) > 5*time.Minute && instance.Settled() {
					return s.containerProvider.Delete(ctx, instance)
				}
			}
		}
		return nil
	}
	if observed.Target == 0 {
		return s.store.Update(ctx, func(st *state, _ jobs) error {
			st.ContainerRequestedAt = time.Time{}
			st.ContainerHostSeen = map[string]time.Time{}
			return nil
		})
	}
	if onlyFailedPlaceholders(observed) {
		return s.containerProvider.Resize(ctx, 0)
	}
	instance := observed.Instances[0]
	if instance.ID != "" && instance.Settled() {
		return s.containerProvider.Delete(ctx, instance)
	}
	return nil
}

func (s *Server) recoverAbsentContainerHosts(ctx context.Context, observed Observation) error {
	present := map[string]bool{}
	for _, instance := range observed.Instances {
		if instance.ID != "" {
			present[instance.ID] = true
		}
	}
	now := s.now()
	lost := []containerRegistration{}
	if err := s.store.Update(ctx, func(st *state, j jobs) error {
		ensureContainerState(st)
		lost = nil
		for _, registration := range st.ContainerRegistrations {
			hostID := registration.Identity.HostID
			if present[hostID] {
				delete(st.ContainerAbsent, hostID)
				delete(st.ContainerAbsentAssigned, registration.Identity.Key())
				continue
			}
			// A group listing may lag during scaling; require persistent absence.
			since := st.ContainerAbsent[hostID]
			if since.IsZero() {
				st.ContainerAbsent[hostID] = now
				since = now
			}
			if _, checked := st.ContainerAbsentAssigned[registration.Identity.Key()]; !checked {
				job, err := j.Get(registration.JobID)
				if err != nil {
					return err
				}
				st.ContainerAbsentAssigned[registration.Identity.Key()] = job.Status == "in_progress" && containerOwnsJob(registration, job) && !job.CancelRequested
			}
			if now.Sub(since) >= 2*time.Minute {
				lost = append(lost, registration)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, registration := range lost {
		if err := s.removeContainerRegistration(ctx, registration); err != nil {
			return err
		}
		if err := s.store.Update(ctx, func(st *state, j jobs) error {
			current, ok := st.ContainerRegistrations[registration.Identity.Key()]
			if !ok || current.Identity != registration.Identity {
				return nil
			}
			slot, ok := st.ContainerLedger.Slots[registration.Identity.Key()]
			if !ok {
				return nil
			}
			st.ContainerLedger.Stop(registration.Identity, now)
			st.ContainerLedger.Released(registration.Identity, slot.RuntimeID)
			job, err := j.Get(registration.JobID)
			if err != nil {
				return err
			}
			if job.Execution != nil && job.Execution.SlotID == registration.Identity.Key() {
				if slot.RuntimeID == "" && job.Status == "queued" && !job.CancelRequested {
					job.Execution.Mode = executor.VM
					job.Execution.Reason = "Managed container host disappeared before starting the slot; using a disposable VM."
					job.Execution.SlotID = ""
					job.Execution.HostID = ""
					job.Execution.Generation = 0
				} else {
					job.Execution.Outcome = "interrupted"
					job.Events = addEvent(job.Events, "loss_unknown", now, "controller", "Managed container host disappeared; recovery requires a new authorized job attempt")
				}
			}
			if registration.StopOperation != "" {
				if err := completeOperation(st, j, registration.StopOperation, "succeeded", "Selected container host confirmed absent", now); err != nil {
					return err
				}
			}
			delete(st.ContainerRegistrations, registration.Identity.Key())
			delete(st.ContainerLedger.Slots, registration.Identity.Key())
			delete(st.ContainerLedger.Jobs, registration.Identity.JobKey)
			delete(st.ContainerAbsent, registration.Identity.HostID)
			assigned := st.ContainerAbsentAssigned[registration.Identity.Key()]
			delete(st.ContainerAbsentAssigned, registration.Identity.Key())
			if assigned && containerOwnsJob(current, job) && !job.CancelRequested && job.Conclusion != "success" {
				return s.recordContainerRecovery(st, j, job, current, now)
			}
			return j.Put(job)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) recordContainerRecovery(st *state, j jobs, job contract.Job, registration containerRegistration, now time.Time) error {
	job.Events = addEvent(job.Events, "worker_lost", now, "provider", "Assigned container slot disappeared after observed execution")
	if err := j.Put(job); err != nil {
		return err
	}
	rec := recoveryCandidate{JobID: job.ID, WorkerID: registration.Identity.HostID, RunnerID: registration.RunnerID, RunnerName: registration.RunnerName, Generation: int64(registration.Identity.Generation), Project: s.cfg.Project, RunID: job.RunID, Attempt: job.Attempt, DetectedAt: now, Status: "waiting"}
	return recoveryEvent(st, j, rec, "recovery_waiting", "Waiting for GitHub to report a terminal job and run", now, false)
}
