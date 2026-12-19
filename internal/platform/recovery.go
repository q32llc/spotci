package platform

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

func (s *Server) reconcileOperations(ctx context.Context) error {
	now := s.now().UTC()
	var pending []string
	if err := s.store.Update(ctx, func(st *state, j jobs) error {
		if st.Policy.ScaleOperation != "" && !now.Before(st.Policy.ScaleExpiresAt) {
			if err := completeOperation(st, j, st.Policy.ScaleOperation, "expired", "Temporary cap expired; base limit restored", now); err != nil {
				return err
			}
			st.Policy.ScaleOperation = ""
			st.Policy.ScaleExpiresAt = time.Time{}
			st.Policy.Limit = 0
			st.Policy.Version++
		}
		for id := range st.PendingOperations {
			pending = append(pending, id)
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Strings(pending)
	for _, id := range pending {
		var rec operationRecord
		if err := s.store.GetMeta(ctx, operationKind, id, &rec); err != nil {
			return err
		}
		if rec.Operation.Kind != contract.CancelRun {
			continue
		}
		api, ok := s.github.(githubActions)
		if !ok {
			return errors.New("GitHub run operations unavailable")
		}
		runID, _ := strconv.ParseInt(rec.Operation.Target, 10, 64)
		run, err := api.Run(ctx, runID)
		if err != nil {
			slog.Warn("GitHub cancellation observation unavailable", "error", err)
			continue
		}
		status, message := "", ""
		switch {
		case run.Attempt != rec.RunAttempt:
			status, message = "failed", "GitHub run attempt changed; no cancellation issued for a new attempt"
		case run.Status == "completed":
			if run.Conclusion == "cancelled" {
				status, message = "succeeded", "GitHub observed run cancellation"
			} else {
				status, message = "failed", "GitHub run already completed: "+run.Conclusion
			}
		case rec.Dispatched && now.Sub(rec.Operation.UpdatedAt) > 10*time.Minute:
			status, message = "uncertain", "Cancellation outcome was not confirmed by GitHub"
		}
		if status != "" {
			if err := s.store.Update(ctx, func(st *state, j jobs) error { return completeOperation(st, j, id, status, message, now) }); err != nil {
				return err
			}
			continue
		}
		if rec.Dispatched {
			continue
		}
		latest, err := api.Run(ctx, runID)
		if err != nil {
			slog.Warn("GitHub cancellation revalidation unavailable", "error", err)
			continue
		}
		if latest.Attempt != rec.RunAttempt || latest.Status == "completed" {
			if err := s.store.Update(ctx, func(st *state, j jobs) error {
				return completeOperation(st, j, id, "failed", "Run changed before cancellation dispatch", now)
			}); err != nil {
				return err
			}
			continue
		}
		// Record the external intent before dispatch. An ambiguous response
		// cannot lead to a second cancellation targeting a different attempt.
		if err := s.store.Update(ctx, func(st *state, j jobs) error {
			rec.Dispatched = true
			rec.Operation.UpdatedAt = now
			rec.Operation.Message = "Cancellation submitted to GitHub"
			return saveOperation(j, rec)
		}); err != nil {
			return err
		}
		if err := api.CancelRun(ctx, runID); err != nil {
			slog.Warn("GitHub cancellation response unavailable", "error", err)
			if err := s.store.Update(ctx, func(st *state, j jobs) error {
				rec.Operation.Status = "uncertain"
				rec.Operation.Message = "Cancellation response unavailable; observing GitHub for outcome"
				return saveOperation(j, rec)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) markLost(ctx context.Context, wr *worker, now time.Time) (bool, error) {
	confirmed := false
	err := s.store.Update(ctx, func(st *state, j jobs) error {
		w := st.Workers[wr.InstanceID]
		if w == nil || w.Generation != wr.Generation {
			return nil
		}
		if w.Phase == "lost" || w.Phase == "retire" && w.AbsentAt.IsZero() && !w.AbsentIdentityPending {
			confirmed = true
			return nil
		}
		if w.AbsentAt.IsZero() {
			w.AbsentAt = now
			if w.Assigned != 0 {
				job, err := j.Get(w.Assigned)
				if err != nil {
					return err
				}
				wasRunning := job.Status == "in_progress" || w.AbsentIdentityPending
				w.AbsentWhileRunning = wasRunning && workerOwnsJob(w, job) && !job.CancelRequested
				w.AbsentIdentityPending = wasRunning && !w.AbsentWhileRunning && plausibleWorkerIdentity(w, job)
				if w.AbsentIdentityPending {
					if err := recordWorkerEvent(w, j, "runner_identity_pending", now, "controller", "Awaiting GitHub's exact runner identity before deciding loss recovery"); err != nil {
						return err
					}
				}
			}
			return recordWorkerEvent(w, j, "worker_missing", now, "provider", "First observation of worker absence")
		}
		if now.Sub(w.AbsentAt) < 5*time.Second {
			return nil
		}
		if w.AbsentIdentityPending {
			job, err := j.Get(w.Assigned)
			if err != nil {
				return err
			}
			if workerOwnsJob(w, job) && !job.CancelRequested {
				w.AbsentWhileRunning = true
			} else if plausibleWorkerIdentity(w, job) && now.Sub(w.AbsentAt) < 30*time.Second {
				// Known-job refresh follows this reconciliation pass. Give a
				// legacy partial identity or transient observation time to
				// obtain an exact GitHub match before releasing the record.
				return nil
			} else {
				if err := recordWorkerEvent(w, j, "loss_identity_unconfirmed", now, "controller", "Worker loss confirmed, but GitHub runner identity could not establish job ownership"); err != nil {
					return err
				}
			}
			w.AbsentIdentityPending = false
		}
		confirmed = true
		w.Phase = "lost"
		if err := recordWorkerEvent(w, j, "loss_unknown", now, "controller", "Worker disappeared without observed retirement"); err != nil {
			return err
		}
		if w.Assigned == 0 || !w.AbsentWhileRunning {
			return nil
		}
		for _, e := range w.Events {
			if e.Kind == "worker_exit" {
				return nil
			}
		}
		job, err := j.Get(w.Assigned)
		if err != nil {
			return err
		}
		if !workerOwnsJob(w, job) || job.Status == "completed" && job.Conclusion == "success" || job.CancelRequested {
			return nil
		}
		rec := recoveryCandidate{JobID: job.ID, WorkerID: w.InstanceID, RunnerID: w.RunnerID, RunnerName: w.RunnerName, Generation: w.Generation, Project: s.cfg.Project, RunID: job.RunID, Attempt: job.Attempt, DetectedAt: now, Status: "waiting"}
		if err := recordWorkerEvent(w, j, "worker_lost", now, "provider", "Assigned worker absent from consecutive observations after observed execution"); err != nil {
			return err
		}
		return recoveryEvent(st, j, rec, "recovery_waiting", "Waiting for GitHub to report a terminal job and run", now, false)
	})
	return confirmed, err
}

func plausibleWorkerIdentity(w *worker, job contract.Job) bool {
	return !job.CancelRequested && w.Assigned == job.ID &&
		(job.RunnerName == "" || job.RunnerName == w.RunnerName) &&
		(job.RunnerID <= 0 || w.RunnerID <= 0 || job.RunnerID == w.RunnerID)
}
func recoveryEvent(st *state, j jobs, rec recoveryCandidate, kind, detail string, now time.Time, finished bool) error {
	job, err := j.Get(rec.JobID)
	if err != nil {
		return err
	}
	job.Events = addEvent(job.Events, kind, now, "controller", detail)
	job.Recovery = &contract.Recovery{Status: strings.TrimPrefix(kind, "recovery_"), RetryAttempt: rec.RetryAttempt, RerunJobIDs: rec.RerunJobIDs, Attribution: rec.Attribution, ObservedAt: now, Message: detail}
	if err := j.Put(job); err != nil {
		return err
	}
	if finished {
		delete(st.Recoveries, rec.JobID)
	} else {
		st.Recoveries[rec.JobID] = rec
	}
	status := "pending"
	switch job.Recovery.Status {
	case "observed":
		status = "succeeded"
	case "expired":
		status = "expired"
	case "suppressed":
		status = "failed"
	case "uncertain":
		status = "uncertain"
	}
	id := "recovery-" + strconv.FormatInt(job.ID, 10)
	affected := []int64{job.ID}
	if rec.Attribution != nil {
		for _, id := range rec.Attribution.ExecutedJobIDs {
			if id != job.ID {
				affected = append(affected, id)
			}
		}
	}
	op := contract.Operation{OperationPreview: contract.OperationPreview{Kind: "recover_job", Target: strconv.FormatInt(job.ID, 10)},
		ID: id, Actor: "system", Project: rec.Project, InstallationID: job.InstallationID, Status: status,
		CreatedAt: rec.DetectedAt.UTC(), ExpiresAt: rec.DetectedAt.Add(30 * time.Minute).UTC(), UpdatedAt: now,
		AffectedJobs: affected, Message: detail, RecoveryAttribution: rec.Attribution,
	}
	return saveOperation(j, operationRecord{Operation: op, RunAttempt: rec.Attempt})
}
func (s *Server) recoveryResult(ctx context.Context, rec recoveryCandidate, kind, detail string, now time.Time) error {
	return s.store.Update(ctx, func(st *state, j jobs) error { return recoveryEvent(st, j, rec, kind, detail, now, true) })
}

func (s *Server) reconcileRecovery(ctx context.Context) error {
	v, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	if len(v.Recoveries) == 0 {
		return nil
	}
	api, ok := s.github.(githubActions)
	if !ok {
		return nil
	}
	now := s.now().UTC()
	var candidates []recoveryCandidate
	for _, candidate := range v.Recoveries {
		candidates = append(candidates, candidate)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].JobID < candidates[j].JobID })
	for _, rec := range candidates {
		if rec.WorkerID != "" && v.Workers[rec.WorkerID] != nil {
			continue
		}
		key := strconv.FormatInt(rec.RunID, 10)
		var cancelled bool
		err := s.store.GetMeta(ctx, cancelledRunKind, key, &cancelled)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if cancelled {
			if err := s.recoveryResult(ctx, rec, "recovery_suppressed", "Run was intentionally canceled", now); err != nil {
				return err
			}
			continue
		}
		if now.Sub(rec.DetectedAt) > 30*time.Minute {
			if err := s.recoveryResult(ctx, rec, "recovery_expired", "Recovery observation window expired", now); err != nil {
				return err
			}
			continue
		}
		run, err := api.Run(ctx, rec.RunID)
		if err != nil {
			slog.Warn("GitHub recovery run observation unavailable", "error", err)
			continue
		}
		if rec.Status == "dispatching" {
			if run.Attempt <= rec.Attempt || run.Status != "completed" {
				continue
			}
			attempt := rec.Attempt + 1
			jobs, err := api.RunJobs(ctx, rec.RunID, attempt)
			if err != nil {
				slog.Warn("GitHub retry jobs observation unavailable", "error", err)
				continue
			}
			prior, err := api.RunJobs(ctx, rec.RunID, rec.Attempt)
			if err != nil {
				slog.Warn("GitHub original attempt jobs unavailable; retry execution attribution incomplete", "error", err)
				prior = nil
			}
			rec.RetryAttempt = attempt
			rec.Attribution = attributeRetry(rec, prior, jobs)
			rec.RerunJobIDs = append([]int64(nil), rec.Attribution.AttemptJobIDs...)
			if err := s.recoveryResult(ctx, rec, "recovery_observed", attributionMessage(attempt, rec.Attribution), now); err != nil {
				return err
			}
			continue
		}
		if run.Attempt != rec.Attempt || run.Conclusion == "cancelled" {
			if err := s.recoveryResult(ctx, rec, "recovery_suppressed", "GitHub run canceled or attempt changed", now); err != nil {
				return err
			}
			continue
		}
		if run.Status != "completed" {
			continue
		}
		job, err := s.store.GetJob(ctx, rec.JobID)
		if err != nil {
			return err
		}
		if job.Status != "completed" {
			continue
		}
		if job.Conclusion != "failure" || run.Conclusion != "failure" {
			if err := s.recoveryResult(ctx, rec, "recovery_suppressed", "No eligible infrastructure-associated failed job", now); err != nil {
				return err
			}
			continue
		}
		rec, identityConfirmed, err := s.confirmRecoveryIdentity(ctx, rec, job, now)
		if err != nil {
			return err
		}
		if !identityConfirmed {
			if err := s.store.Update(ctx, func(_ *state, j jobs) error {
				current, err := j.Get(rec.JobID)
				if err != nil {
					return err
				}
				current.Events = addEvent(current.Events, "recovery_identity_pending", now, "controller", "Recovery waits for exact GitHub and worker registration identity")
				return j.Put(current)
			}); err != nil {
				return err
			}
			continue
		}
		latest, err := api.Run(ctx, rec.RunID)
		if err != nil {
			slog.Warn("GitHub recovery revalidation unavailable", "error", err)
			continue
		}
		if latest.Attempt != rec.Attempt || latest.Status != "completed" || latest.Conclusion != "failure" {
			if err := s.recoveryResult(ctx, rec, "recovery_suppressed", "Could not revalidate original failed run before dispatch", now); err != nil {
				return err
			}
			continue
		}
		// One automatic job-specific retry per run. GitHub reruns the selected
		// job and its dependent jobs, preserving unrelated sibling results.
		claimed := false
		err = s.store.Update(ctx, func(st *state, j jobs) error {
			claimed = false
			current, err := j.Get(rec.JobID)
			if err != nil {
				return err
			}
			if !rec.ownsJob(current) || current.CancelRequested || current.Status != "completed" || current.Conclusion != "failure" {
				return nil
			}
			var prior int64
			if err := j.GetMeta(retryKind, key, &prior); err == nil {
				return recoveryEvent(st, j, rec, "recovery_suppressed", "Run already used its automatic retry", now, true)
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			var intentional bool
			if err := j.GetMeta(cancelledRunKind, key, &intentional); err == nil && intentional {
				return recoveryEvent(st, j, rec, "recovery_suppressed", "Run intentionally canceled", now, true)
			} else if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if err := j.PutMeta(retryKind, key, rec.JobID); err != nil {
				return err
			}
			rec.Status = "dispatching"
			rec.RetryAttempt = rec.Attempt + 1
			claimed = true
			return recoveryEvent(st, j, rec, "recovery_requested", "Requested one job-specific GitHub retry (dependent jobs may also rerun)", now, false)
		})
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		if err := api.RerunJob(ctx, rec.JobID); err != nil {
			// GitHub might have received the request despite a lost response.
			// Never retry the external mutation. Observe the next attempt.
			slog.Warn("GitHub retry response unavailable", "error", err)
			if err := s.store.Update(ctx, func(st *state, j jobs) error {
				return recoveryEvent(st, j, rec, "recovery_uncertain", "GitHub retry response unavailable; observing attempt", now, false)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

var _ githubActions = (*GitHubApp)(nil)
