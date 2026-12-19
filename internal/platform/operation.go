package platform

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/executor"
)

var (
	errConflict = errors.New("target changed or intent expired; preview again")
	errInvalid  = errors.New("invalid operation parameters or confirmation")
	errDenied   = errors.New("operator permission and write scope required")
)

type operationRecord struct {
	Operation   contract.Operation
	Fingerprint string
	CommitKey   string
	RunAttempt  int
	Dispatched  bool
}

func (s *Server) operator(r *http.Request) (string, error) {
	id, err := s.authorize(r, s.cfg.APISA, s.cfg.MCPSA, s.cfg.OperatorPrincipal)
	if err != nil {
		return "", errDenied
	}
	if s.cfg.OperatorPrincipal != "" && id.Principal == s.cfg.OperatorPrincipal {
		if id.Subject != "" {
			return id.Subject, nil
		}
		return id.Principal, nil
	}
	actor := strings.ToLower(strings.TrimSpace(r.Header.Get(contract.ActorHeader)))
	if !contract.EmailAllowed(s.cfg.OperatorEmail, actor) || !slices.Contains(strings.Fields(r.Header.Get(contract.ScopeHeader)), contract.WriteScope) {
		return "", errDenied
	}
	return actor, nil
}
func opError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errDenied):
		fail(w, 403, err.Error())
	case errors.Is(err, errInvalid):
		fail(w, 400, err.Error())
	case errors.Is(err, ErrNotFound):
		fail(w, 404, "operation or target not found")
	case errors.Is(err, errConflict):
		fail(w, 409, err.Error())
	default:
		fail(w, 503, "operation unavailable; retry")
	}
}
func auditOperation(j jobs, op contract.Operation) error {
	event := contract.OperationAudit{ID: fmt.Sprintf("%020d-%s", op.UpdatedAt.UnixNano(), randomOwner()), OperationID: op.ID, Actor: op.Actor, Kind: op.Kind, At: op.UpdatedAt, Status: op.Status, Message: op.Message}
	if err := j.PutMeta(auditKind, event.ID, event); err != nil {
		return err
	}
	return j.PutMeta(auditOperationKind, event.OperationID+"/"+event.ID, event)
}
func saveOperation(j jobs, rec operationRecord) error {
	if err := j.PutMeta(operationKind, rec.Operation.ID, rec); err != nil {
		return err
	}
	return auditOperation(j, rec.Operation)
}
func completeOperation(st *state, j jobs, id, status, message string, now time.Time) error {
	var rec operationRecord
	if err := j.GetMeta(operationKind, id, &rec); err != nil {
		return err
	}
	rec.Operation.Status = status
	rec.Operation.Message = message
	rec.Operation.UpdatedAt = now
	delete(st.PendingOperations, id)
	return saveOperation(j, rec)
}
func (s *Server) validatePreview(req contract.OperationPreview) error {
	if !slices.Contains(contract.OperationKinds, req.Kind) || req.Target == "" || len(req.Target) > 256 {
		return errInvalid
	}
	if !sizingOperation(req.Kind) && req.Size != "" {
		return errInvalid
	}
	switch req.Kind {
	case contract.PinSize, contract.UndoSize, contract.AutoSize:
		if !s.cfg.sizingEnabled() {
			return ErrNotFound
		}
		if req.Limit != 0 || req.DurationSeconds != 0 || req.Generation != 0 {
			return errInvalid
		}
		id, err := strconv.ParseInt(req.Target, 10, 64)
		if err != nil || id <= 0 {
			return errInvalid
		}
		if req.Kind == contract.PinSize {
			if _, _, ok := s.cfg.shape(req.Size); !ok {
				return errInvalid
			}
		} else if req.Size != "" {
			return errInvalid
		}
	case contract.ScalePool:
		if req.Target != s.cfg.Pool {
			return ErrNotFound
		}
		if req.Limit < 1 || req.Limit > s.hardLimit() || req.DurationSeconds < 30 || req.DurationSeconds > 3600 || req.Generation != 0 {
			return errInvalid
		}
	case contract.PausePool, contract.ResumePool:
		if req.Target != s.cfg.Pool {
			return ErrNotFound
		}
		if req.Limit != 0 || req.DurationSeconds != 0 || req.Generation != 0 {
			return errInvalid
		}
	case contract.DrainRunner, contract.StopSlot:
		if req.Generation <= 0 || req.Limit != 0 || req.DurationSeconds != 0 {
			return errInvalid
		}
	case contract.CancelRun:
		id, err := strconv.ParseInt(req.Target, 10, 64)
		if err != nil || id <= 0 || req.Limit != 0 || req.DurationSeconds != 0 || req.Generation != 0 {
			return errInvalid
		}
	}
	return nil
}
func (s *Server) runForOperation(ctx context.Context, req contract.OperationPreview) (runObservation, []contract.Job, error) {
	if req.Kind != contract.CancelRun {
		return runObservation{}, nil, nil
	}
	a, ok := s.github.(githubActions)
	if !ok {
		return runObservation{}, nil, errors.New("GitHub run operations unavailable")
	}
	id, _ := strconv.ParseInt(req.Target, 10, 64)
	run, err := a.Run(ctx, id)
	if err != nil {
		return run, nil, err
	}
	if run.ID != id || run.Attempt <= 0 {
		return run, nil, ErrNotFound
	}
	if run.Status == "completed" {
		return run, nil, errConflict
	}
	jobs, err := a.RunJobs(ctx, id, run.Attempt)
	return run, jobs, err
}
func (s *Server) operationTarget(st *state, j jobs, req contract.OperationPreview, run runObservation, siblings []contract.Job) (string, []int64, error) {
	affected := []int64{}
	var parts []string
	switch req.Kind {
	case contract.PinSize, contract.UndoSize, contract.AutoSize:
		_, state, err := s.sizingTarget(j, req)
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, fmt.Sprintf("%s:%d", state.Policy.WorkloadKey, state.Revision))
		for id := range st.Active {
			job, err := j.Get(id)
			if err != nil {
				return "", nil, err
			}
			if job.Status != "queued" || job.CancelRequested {
				continue
			}
			if _, reserved := st.Requests[id]; reserved {
				continue
			}
			workload, err := workloadFor(job)
			if err != nil {
				continue
			}
			key, _ := workload.Key()
			if key == state.Policy.WorkloadKey {
				affected = append(affected, id)
				parts = append(parts, fmt.Sprint(id))
			}
		}
	case contract.ScalePool, contract.PausePool, contract.ResumePool:
		parts = append(parts, fmt.Sprint(st.Policy.Version))
		for id := range st.Active {
			job, err := j.Get(id)
			if err != nil {
				return "", nil, err
			}
			if job.Status == "queued" && !job.CancelRequested {
				affected = append(affected, id)
			}
			parts = append(parts, fmt.Sprintf("%d:%s:%t", id, job.Status, job.CancelRequested))
		}
	case contract.StopSlot:
		registration, ok := st.ContainerRegistrations[req.Target]
		if !ok {
			return "", nil, ErrNotFound
		}
		slot, ok := st.ContainerLedger.Slots[req.Target]
		if !ok || registration.Identity.Generation != uint64(req.Generation) || registration.StopOperation != "" || slot.Phase == executor.Stopping {
			return "", nil, errConflict
		}
		job, err := j.Get(registration.JobID)
		if err != nil {
			return "", nil, err
		}
		if job.Status == "completed" || job.CancelRequested || job.Execution == nil || job.Execution.SlotID != req.Target {
			return "", nil, errConflict
		}
		parts = append(parts, fmt.Sprintf("%s:%d:%s:%s:%d:%s", req.Target, req.Generation, slot.Phase, slot.RuntimeID, job.ID, job.Status))
		affected = append(affected, job.ID)
	case contract.DrainRunner:
		var w *worker
		for _, candidate := range st.Workers {
			if runnerID(candidate) == req.Target {
				w = candidate
				break
			}
		}
		if w == nil {
			return "", nil, ErrNotFound
		}
		if w.Generation != req.Generation || w.Phase == "retire" || w.Phase == "lost" || !w.AbsentAt.IsZero() || w.DrainOperation != "" {
			return "", nil, errConflict
		}
		parts = append(parts, fmt.Sprintf("%s:%d:%s:%d:%d", w.InstanceID, w.Generation, w.Phase, w.Assigned, w.Candidate))
		if w.Assigned != 0 {
			affected = append(affected, w.Assigned)
		} else if w.Candidate != 0 {
			affected = append(affected, w.Candidate)
		}
	case contract.CancelRun:
		var cancelled bool
		if err := j.GetMeta(cancelledRunKind, req.Target, &cancelled); err == nil && cancelled {
			return "", nil, errConflict
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return "", nil, err
		}
		parts = append(parts, fmt.Sprintf("%d:%d:%s", run.ID, run.Attempt, run.Status))
		for _, job := range siblings {
			affected = append(affected, job.ID)
			parts = append(parts, fmt.Sprintf("%d:%s:%s", job.ID, job.Status, job.Conclusion))
		}
	}
	sort.Strings(parts)
	sort.Slice(affected, func(i, j int) bool { return affected[i] < affected[j] })
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "|")))), affected, nil
}
func previewMessage(req contract.OperationPreview) string {
	switch req.Kind {
	case contract.PinSize:
		return "Pin the size for future allocations of this workload. Existing reservations and running workers continue."
	case contract.UndoSize:
		return "Restore the previous size for future allocations of this workload."
	case contract.AutoSize:
		return "Restore automatic sizing for future allocations; fresh evidence is required."
	case contract.ScalePool:
		return fmt.Sprintf("Temporarily set capacity limit to %d for %d seconds. Running workers continue.", req.Limit, req.DurationSeconds)
	case contract.PausePool:
		return "Stop requesting or registering new workers. Existing running jobs continue."
	case contract.ResumePool:
		return "Allow queued work to request capacity within the pool limit."
	case contract.StopSlot:
		return "Stop exactly this container slot generation and remove its workspace. Neighboring jobs keep running; automatic recovery of this job is suppressed."
	case contract.DrainRunner:
		return "Retire this worker after its current job finishes. No new registration will start."
	default:
		return "Cancel the entire GitHub run, including its sibling jobs. Automatic recovery will be suppressed."
	}
}
func (s *Server) previewOperation(ctx context.Context, actor string, req contract.OperationPreview) (contract.Operation, error) {
	var out contract.Operation
	if err := s.validatePreview(req); err != nil {
		return out, err
	}
	run, siblings, err := s.runForOperation(ctx, req)
	if err != nil {
		return out, err
	}
	now := s.now().UTC()
	err = s.store.Update(ctx, func(st *state, j jobs) error {
		if st.ObservedAt.IsZero() || now.Sub(st.ObservedAt) > 2*time.Minute {
			return errConflict
		}
		fingerprint, affected, err := s.operationTarget(st, j, req, run, siblings)
		if err != nil {
			return err
		}
		out = contract.Operation{OperationPreview: req, ID: randomOwner(), Actor: actor, Project: s.cfg.Project, InstallationID: s.cfg.InstallationID, Status: "previewed", CreatedAt: now, ExpiresAt: now.Add(2 * time.Minute), UpdatedAt: now, AffectedJobs: affected, Message: previewMessage(req), Version: st.Policy.Version}
		if sizingOperation(req.Kind) {
			decision, version, err := s.previewSizing(j, req)
			if err != nil {
				return err
			}
			out.SizingDecision = decision
			out.Version = version
		}
		return saveOperation(j, operationRecord{Operation: out, Fingerprint: fingerprint, RunAttempt: run.Attempt})
	})
	return out, err
}
func (s *Server) commitOperation(ctx context.Context, actor string, req contract.OperationCommit) (contract.Operation, error) {
	var out contract.Operation
	newCommit := false
	if !req.Confirm || req.IntentID == "" || len(req.IntentID) > 128 || req.IdempotencyKey == "" || len(req.IdempotencyKey) > 128 {
		return out, errInvalid
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(actor+"\x00"+req.IdempotencyKey)))
	// A committed intent is immutable with respect to its actor and retry key.
	// Reading its current result does not need the pool reconciliation lease.
	var persisted operationRecord
	if err := s.store.GetMeta(ctx, operationKind, req.IntentID, &persisted); err != nil {
		return out, err
	}
	if persisted.Operation.Actor != actor || persisted.Operation.Project != s.cfg.Project || persisted.Operation.InstallationID != s.cfg.InstallationID {
		return out, errDenied
	}
	if persisted.CommitKey != "" {
		if persisted.CommitKey != key {
			return out, errConflict
		}
		return persisted.Operation, nil
	}
	apply := func(ctx context.Context) error {
		var rec operationRecord
		if err := s.store.GetMeta(ctx, operationKind, req.IntentID, &rec); err != nil {
			return err
		}
		if rec.CommitKey != "" {
			if rec.CommitKey != key {
				return errConflict
			}
			out = rec.Operation
			return nil
		}
		run, siblings, err := s.runForOperation(ctx, rec.Operation.OperationPreview)
		if err != nil {
			return err
		}
		now := s.now().UTC()
		return s.store.Update(ctx, func(st *state, j jobs) error {
			newCommit = false
			if err := j.GetMeta(operationKind, req.IntentID, &rec); err != nil {
				return err
			}
			var used string
			if err := j.GetMeta(idempotencyKind, key, &used); err == nil {
				if used != req.IntentID {
					return errConflict
				}
				out = rec.Operation
				return nil
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			if !now.Before(rec.Operation.ExpiresAt) || rec.Operation.Status != "previewed" || st.ObservedAt.IsZero() || now.Sub(st.ObservedAt) > 2*time.Minute {
				return errConflict
			}
			signature, _, err := s.operationTarget(st, j, rec.Operation.OperationPreview, run, siblings)
			if err != nil {
				return errConflict
			}
			if signature != rec.Fingerprint {
				return errConflict
			}
			rec.CommitKey = key
			rec.Operation.UpdatedAt = now
			rec.Operation.Status = "succeeded"
			switch rec.Operation.Kind {
			case contract.PinSize, contract.UndoSize, contract.AutoSize:
				decision, err := s.commitSizing(j, rec.Operation.OperationPreview)
				if err != nil {
					return err
				}
				rec.Operation.SizingDecision = decision
				rec.Operation.Message = decision.Reason
			case contract.ScalePool:
				if st.Policy.ScaleOperation != "" {
					if err := completeOperation(st, j, st.Policy.ScaleOperation, "expired", "Temporary scale replaced", now); err != nil {
						return err
					}
				}
				st.Policy.Limit = rec.Operation.Limit
				st.Policy.ScaleExpiresAt = now.Add(time.Duration(rec.Operation.DurationSeconds) * time.Second)
				st.Policy.ScaleOperation = rec.Operation.ID
				st.Policy.Version++
				rec.Operation.ScaleExpiresAt = nonzeroTime(st.Policy.ScaleExpiresAt)
				rec.Operation.Message = "Temporary capacity limit applied"
			case contract.PausePool:
				st.Policy.Paused = true
				st.Policy.Version++
				rec.Operation.Message = "Pool paused"
			case contract.ResumePool:
				st.Policy.Paused = false
				st.Policy.Version++
				rec.Operation.Message = "Pool resumed"
			case contract.StopSlot:
				registration := st.ContainerRegistrations[rec.Operation.Target]
				if _, ok := st.ContainerLedger.Stop(registration.Identity, now); !ok {
					return errConflict
				}
				registration.StopOperation = rec.Operation.ID
				st.ContainerRegistrations[rec.Operation.Target] = registration
				job, err := j.Get(registration.JobID)
				if err != nil {
					return err
				}
				job.CancelRequested = true
				job.Execution.Outcome = "canceled"
				job.Events = addEvent(job.Events, "cancellation_requested", now, "controller", "Operator requested stop of this exact container slot generation")
				if err = j.Put(job); err != nil {
					return err
				}
				st.PendingOperations[rec.Operation.ID] = true
				rec.Operation.Status = "pending"
				rec.Operation.Message = "Slot stop recorded; waiting for container cleanup"
			case contract.DrainRunner:
				for _, w := range st.Workers {
					if runnerID(w) == rec.Operation.Target {
						w.DrainOperation = rec.Operation.ID
						break
					}
				}
				st.PendingOperations[rec.Operation.ID] = true
				rec.Operation.Status = "pending"
				rec.Operation.Message = "Drain requested; waiting for worker retirement"
			case contract.CancelRun:
				if err := j.PutMeta(cancelledRunKind, rec.Operation.Target, true); err != nil {
					return err
				}
				for _, id := range rec.Operation.AffectedJobs {
					job, err := j.Get(id)
					if errors.Is(err, ErrNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					job.CancelRequested = true
					job.Events = addEvent(job.Events, "cancellation_requested", now, "controller", "Operator requested cancellation of entire GitHub run")
					if err := j.Put(job); err != nil {
						return err
					}
				}
				st.PendingOperations[rec.Operation.ID] = true
				rec.Operation.Status = "pending"
				rec.Operation.Message = "Run cancellation recorded"
			}
			if err := j.PutMeta(idempotencyKind, key, req.IntentID); err != nil {
				return err
			}
			out = rec.Operation
			newCommit = true
			st.requestDispatch()
			return saveOperation(j, rec)
		})
	}
	// Reconciliation briefly owns the lease during provider calls. Retry only
	// contention; the preview fingerprint is checked again before mutation.
	var err error
	for attempt := 0; attempt < 8; attempt++ {
		err = withLease(ctx, s.store, randomOwner(), s.now(), apply)
		if !errors.Is(err, errBusy) {
			break
		}
		if attempt == 7 {
			break
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return out, ctx.Err()
		case <-timer.C:
		}
	}
	if err == nil && newCommit && s.dispatcher != nil {
		if dispatchErr := s.dispatchPending(ctx); dispatchErr != nil {
			slog.Warn("operation persisted; reconciliation dispatch failed", "error", dispatchErr)
		}
	}
	return out, err
}
func (s *Server) previewHTTP(w http.ResponseWriter, r *http.Request) {
	actor, err := s.operator(r)
	if err != nil {
		opError(w, err)
		return
	}
	var req contract.OperationPreview
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		opError(w, errInvalid)
		return
	}
	op, err := s.previewOperation(r.Context(), actor, req)
	if err != nil {
		opError(w, err)
		return
	}
	writeJSON(w, op)
}
func (s *Server) commitHTTP(w http.ResponseWriter, r *http.Request) {
	actor, err := s.operator(r)
	if err != nil {
		opError(w, err)
		return
	}
	var req contract.OperationCommit
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		opError(w, errInvalid)
		return
	}
	op, err := s.commitOperation(r.Context(), actor, req)
	if err != nil {
		opError(w, err)
		return
	}
	writeJSON(w, op)
}
func (s *Server) operationHTTP(w http.ResponseWriter, r *http.Request) {
	var rec operationRecord
	if err := s.store.GetMeta(r.Context(), operationKind, r.PathValue("id"), &rec); err != nil {
		opError(w, err)
		return
	}
	writeJSON(w, representRecoveryOperation(rec.Operation))
}
func (s *Server) auditHTTP(w http.ResponseWriter, r *http.Request) {
	limit := 25
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			opError(w, errInvalid)
			return
		}
		limit = n
	}
	q := r.URL.Query()
	f := auditFilter{operationID: q.Get("operation_id")}
	if len(f.operationID) > 128 || strings.Contains(f.operationID, "/") {
		opError(w, errInvalid)
		return
	}
	for key, dst := range map[string]*time.Time{"since": &f.since, "until": &f.until} {
		if raw := q.Get(key); raw != "" {
			t, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil || t.Before(time.Unix(0, 0)) || !time.Unix(0, t.UnixNano()).Equal(t) {
				opError(w, errInvalid)
				return
			}
			*dst = t.UTC()
		}
	}
	if !f.since.IsZero() && !f.until.IsZero() && !f.since.Before(f.until) {
		opError(w, errInvalid)
		return
	}
	var before string
	if raw := q.Get("cursor"); raw != "" {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || len(data) > 256 || !strings.HasPrefix(string(data), f.cursorPrefix()) {
			opError(w, errInvalid)
			return
		}
		before = strings.TrimPrefix(string(data), f.cursorPrefix())
		if before == "" {
			opError(w, errInvalid)
			return
		}
	}
	events, err := s.store.ListAudit(r.Context(), f, limit+1, before)
	if err != nil {
		opError(w, err)
		return
	}
	for i := range events {
		events[i] = representRecoveryAudit(events[i])
	}
	out := contract.AuditPage{ObservedAt: s.now().UTC(), Events: append([]contract.OperationAudit{}, events...)}
	if len(events) > limit {
		out.Events = out.Events[:limit]
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(f.cursorPrefix() + out.Events[len(out.Events)-1].ID))
	}
	writeJSON(w, out)
}
