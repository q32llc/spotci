package platform

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type poolView struct {
	Worker      *worker
	Candidate   int64
	RequestedAt time.Time
	ObservedAt  time.Time
	Active      []contract.Job
}

func (s *Server) snapshot(ctx context.Context) (poolView, error) {
	var view poolView
	err := s.store.Update(ctx, func(st *state, j jobs) error {
		view = poolView{Worker: st.Worker, Candidate: st.Candidate, RequestedAt: st.RequestedAt, ObservedAt: st.ObservedAt}
		for id := range st.Active {
			job, err := j.Get(id)
			if err != nil {
				return err
			}
			view.Active = append(view.Active, job)
		}
		sort.Slice(view.Active, func(i, k int) bool { return view.Active[i].ID < view.Active[k].ID })
		return nil
	})
	return view, err
}
func (v poolView) queued() int64 {
	for _, job := range v.Active {
		if job.Status == "queued" && (job.Execution == nil || job.Execution.Mode == "disposable_vm") {
			return job.ID
		}
	}
	return 0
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
func (s *Server) Reconcile(ctx context.Context) error {
	return withLease(ctx, s.store, randomOwner(), s.now(), func(ctx context.Context) error {
		if err := s.reconcile(ctx); err != nil {
			return err
		}
		return s.store.Update(ctx, func(st *state, _ jobs) error { st.ObservedAt = s.now(); return nil })
	})
}
func (s *Server) reconcile(ctx context.Context) error {
	view, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	// Refresh known jobs so a missed completion webhook does not keep demand live indefinitely.
	for _, known := range view.Active {
		job, refreshErr := s.github.Job(ctx, known.ID)
		if refreshErr != nil {
			slog.Warn("GitHub job observation unavailable", "job", known.ID, "error", refreshErr)
			continue
		}
		if job.ID == known.ID && rank(job.Status) > 0 {
			if err = s.observeJob(ctx, job, s.now(), "github API"); err != nil {
				return err
			}
		}
	}
	if err = s.resolveExecutionChoices(ctx); err != nil {
		return err
	}
	if err = s.reconcileContainerHost(ctx); err != nil {
		return err
	}
	view, err = s.snapshot(ctx)
	if err != nil {
		return err
	}
	ob, err := s.provider.Observe(ctx)
	if err != nil {
		return err
	}
	if ob.Target > 1 || len(ob.Instances) > 1 {
		return errors.New("pool exceeds pilot capacity; investigate drift")
	}
	queued := view.queued()
	now := s.now()
	if wr := view.Worker; wr != nil {
		m := member(ob, wr.InstanceID, wr.Name)
		if m == nil {
			if err = s.github.Remove(ctx, wr.RunnerName); err != nil {
				return err
			}
			if err = s.finishWorker(ctx, wr, now, "Worker absent from pool"); err != nil {
				return err
			}
			// Re-read state/target on subsequent task to avoid creating capacity during deletion.
			return nil
		}
		retire := wr.Phase == "retire" || wr.Phase == "claiming" && now.Sub(wr.Seen) > 2*time.Minute || now.Sub(wr.Seen) > 5*time.Minute || len(view.Active) == 0
		if retire {
			if err = s.markRetire(ctx, wr, now); err != nil {
				return err
			}
			// Managed delete decrements desired target. Wait for prior operations to settle.
			if m.Action == "NONE" || m.Action == "" {
				if err = s.provider.Delete(ctx, *m); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if queued == 0 {
		if ob.Target != 0 {
			if len(ob.Instances) == 0 {
				return s.provider.Resize(ctx, 0)
			}
			m := ob.Instances[0]
			if m.Action == "NONE" || m.Action == "" {
				return s.provider.Delete(ctx, m)
			}
		}
		return nil
	}
	// A VM that never reaches its supervisor must eventually be replaced.
	if ob.Target == 1 && !view.RequestedAt.IsZero() && now.Sub(view.RequestedAt) > 8*time.Minute {
		if len(ob.Instances) == 0 {
			return s.provider.Resize(ctx, 0)
		}
		m := ob.Instances[0]
		if m.Action == "NONE" || m.Action == "" {
			return s.provider.Delete(ctx, m)
		}
	}
	if ob.Target == 0 && len(ob.Instances) == 0 {
		if err = s.store.Update(ctx, func(st *state, j jobs) error {
			job, err := j.Get(queued)
			if err != nil {
				return err
			}
			if job.Status != "queued" {
				return errNoDemand
			}
			st.Candidate = queued
			st.RequestedAt = now
			job.Events = addEvent(job.Events, "capacity_requested", now, "controller", "Requested one worker")
			return j.Put(job)
		}); err != nil {
			if errors.Is(err, errNoDemand) {
				return nil
			}
			return err
		}
		return s.provider.Resize(ctx, 1)
	}
	return nil
}

var errNoDemand = errors.New("queued demand changed")

func (s *Server) markRetire(ctx context.Context, wr *worker, now time.Time) error {
	return s.store.Update(ctx, func(st *state, j jobs) error {
		if st.Worker == nil || st.Worker.InstanceID != wr.InstanceID {
			return nil
		}
		st.Worker.Phase = "retire"
		return recordWorkerEvent(st.Worker, j, "retirement_requested", now, "controller", "Worker retirement requested")
	})
}
func (s *Server) finishWorker(ctx context.Context, wr *worker, now time.Time, detail string) error {
	return s.store.Update(ctx, func(st *state, j jobs) error {
		if st.Worker == nil || st.Worker.InstanceID != wr.InstanceID {
			return nil
		}
		if st.Worker.Phase != "retire" {
			if err := recordWorkerEvent(st.Worker, j, "loss_unknown", now, "controller", "Worker disappeared without observed retirement"); err != nil {
				return err
			}
		}
		if err := recordWorkerEvent(st.Worker, j, "retired", now, "controller", detail); err != nil {
			return err
		}
		// Keep non-secret history for delayed GitHub assignment and diagnosis.
		if err := j.PutWorker(*st.Worker); err != nil {
			return err
		}
		st.Worker = nil
		st.Candidate = 0
		st.RequestedAt = time.Time{}
		return nil
	})
}
func recordWorkerEvent(wr *worker, j jobs, kind string, now time.Time, source, detail string) error {
	wr.Events = addEvent(wr.Events, kind, now, source, detail)
	id := wr.Assigned
	if id == 0 {
		id = wr.Candidate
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
	if e.Generation != 1 || e.InstanceID == "" || e.InstanceName == "" {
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
	view, err := s.snapshot(ctx)
	if err != nil {
		return out, err
	}
	if e.Kind == "boot" || e.Kind == "claim" {
		ob, err := s.provider.Observe(ctx)
		if err != nil {
			return out, err
		}
		m := member(ob, e.InstanceID, e.InstanceName)
		if ob.Target == 1 && (len(ob.Instances) == 0 || (m != nil && m.ID == "")) {
			// Regional group observations can lag the VM's first metadata request.
			return out, errBusy
		}
		if m == nil || m.ID != e.InstanceID || m.Name != e.InstanceName || ob.Target != 1 || len(ob.Instances) != 1 {
			out.Action = "retire"
			return out, nil
		}
	}
	if e.Kind == "boot" {
		if view.Worker != nil {
			if view.Worker.InstanceID != e.InstanceID {
				return out, errBusy
			}
			if view.Worker.Phase != "boot" {
				out.Action = "retire"
				return out, s.markRetire(ctx, view.Worker, now)
			}
			return out, nil
		}
		candidate := view.queued()
		if candidate == 0 {
			out.Action = "retire"
			return out, nil
		}
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			st.Worker = &worker{InstanceID: e.InstanceID, Name: e.InstanceName, Generation: e.Generation, Candidate: candidate, Phase: "boot", Seen: now}
			return recordWorkerEvent(st.Worker, j, "booting", now, "worker", "VM supervisor started")
		})
		return out, err
	}
	wr := view.Worker
	if wr == nil || wr.InstanceID != e.InstanceID || wr.Generation != e.Generation {
		out.Action = "retire"
		return out, nil
	}
	switch e.Kind {
	case "claim":
		if wr.Phase != "boot" {
			out.Action = "retire"
			return out, s.markRetire(ctx, wr, now)
		}
		if view.queued() == 0 {
			out.Action = "retire"
			return out, s.markRetire(ctx, wr, now)
		}
		name := fmt.Sprintf("spotci-%s-%d", e.InstanceID, e.Generation)
		// Persist the unique registration name before making the external call.
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			w := st.Worker
			w.RunnerName = name
			w.Phase = "claiming"
			w.Seen = now
			return recordWorkerEvent(w, j, "registration_requested", now, "controller", "Requested JIT registration")
		})
		if err != nil {
			return out, err
		}
		var registration Registration
		candidate, candidateErr := s.store.GetJob(ctx, wr.Candidate)
		if candidateErr != nil {
			return out, candidateErr
		}
		if candidate.Execution != nil && candidate.Execution.RouteLabel != "" {
			routed, ok := s.github.(routedGitHub)
			if !ok {
				return out, errors.New("route-specific disposable VM registration unavailable")
			}
			registration, err = routed.RegisterVMRoute(ctx, name, candidate.Execution.RouteLabel)
		} else {
			registration, err = s.github.Register(ctx, name)
		}
		if err != nil {
			slog.Warn("JIT registration failed", "error", err)
			out.Action = "retire"
			return out, s.markRetire(ctx, wr, now)
		}
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			w := st.Worker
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
		if wr.Phase == "retire" {
			out.Action = "retire"
			return out, nil
		}
		return out, s.store.Update(ctx, func(st *state, _ jobs) error { st.Worker.Seen = now; return nil })
	case "exit":
		out.Action = "retire"
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			w := st.Worker
			w.Phase = "retire"
			w.Seen = now
			return recordWorkerEvent(w, j, "worker_exit", now, "worker", "Runner process exited")
		})
		if err == nil {
			if dispatchErr := s.dispatcher.Dispatch(ctx); dispatchErr != nil {
				slog.Warn("worker exit dispatch failed", "error", dispatchErr)
			}
		}
		return out, err
	default:
		return out, errors.New("unknown worker event")
	}
}
