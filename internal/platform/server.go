package platform

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/identity"
)

type Server struct {
	cfg               Config
	store             Store
	provider          Provider
	containerProvider Provider
	github            GitHub
	dispatcher        Dispatcher
	webhookSecret     []byte
	verify            identity.Verifier
	now               func() time.Time
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+contract.HealthPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	if s.cfg.Mode == "webhook" {
		mux.HandleFunc("POST "+contract.WebhookPath, s.webhook)
	} else {
		mux.HandleFunc("POST "+contract.ReconcilePath, s.reconcileHTTP)
		mux.HandleFunc("POST "+contract.WorkerPath, s.workerHTTP)
		mux.HandleFunc("POST "+contract.ContainerWorkerPath, s.containerHTTP)
		mux.HandleFunc("GET "+contract.JobsPath+"{id}", s.jobHTTP)
		mux.HandleFunc("GET "+contract.FleetPath, s.readHandler(s.fleetHTTP))
		mux.HandleFunc("GET /v1/doctor", s.readHandler(s.fleetHTTP))
		mux.HandleFunc("GET /v1/whoami", s.whoamiHTTP)
		mux.HandleFunc("GET "+contract.JobListPath, s.readHandler(s.jobsHTTP))
		mux.HandleFunc("GET "+contract.JobsPath+"{id}/explain", s.readHandler(s.explainHTTP))
		mux.HandleFunc("GET "+contract.JobsPath+"{id}/sizing", s.readHandler(s.sizingHTTP))
		mux.HandleFunc("GET "+contract.RunnersPath, s.readHandler(s.runnersHTTP))
		mux.HandleFunc("GET "+contract.RunnersPath+"/{id}", s.readHandler(s.runnersHTTP))
		mux.HandleFunc("GET "+contract.PoolsPath, s.readHandler(s.poolsHTTP))
		mux.HandleFunc("GET "+contract.PoolsPath+"/{id}", s.readHandler(s.poolsHTTP))
		mux.HandleFunc("POST "+contract.OperationPreviewPath, s.previewHTTP)
		mux.HandleFunc("POST "+contract.OperationCommitPath, s.commitHTTP)
		mux.HandleFunc("GET "+contract.OperationsPath+"{id}", s.readHandler(s.operationHTTP))
		mux.HandleFunc("GET "+contract.AuditPath, s.readHandler(s.auditHTTP))
	}
	return mux
}
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, msg string) { http.Error(w, msg, status) }
func (s *Server) reconcileHTTP(w http.ResponseWriter, r *http.Request) {
	if _, err := s.authorize(r, s.cfg.TaskSA); err != nil {
		fail(w, 403, "identity denied")
		return
	}
	if err := s.Reconcile(r.Context()); err != nil {
		if !errors.Is(err, errBusy) {
			slog.Warn("reconcile failed", "error", err)
		}
		fail(w, 503, "retry reconcile")
		return
	}
	w.WriteHeader(204)
}
func (s *Server) workerHTTP(w http.ResponseWriter, r *http.Request) {
	id, err := s.authorize(r, s.cfg.WorkerSA)
	if err != nil {
		fail(w, 403, "identity denied")
		return
	}
	var event contract.WorkerEvent
	if err = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&event); err != nil {
		fail(w, 400, "invalid worker event")
		return
	}
	if id.Account != s.cfg.Project || id.InstanceID == "" || id.InstanceID != event.InstanceID || id.InstanceName != event.InstanceName || event.Generation <= 0 {
		fail(w, 403, "worker identity mismatch")
		return
	}
	result, err := s.Worker(r.Context(), event)
	if err != nil {
		if !errors.Is(err, errBusy) {
			slog.Warn("worker request failed", "error", err)
		}
		fail(w, 503, "retry worker event")
		return
	}
	writeJSON(w, result)
}
func (s *Server) jobHTTP(w http.ResponseWriter, r *http.Request) {
	if err := s.authorizeRead(r); err != nil {
		fail(w, 403, "identity denied")
		return
	}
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
	if job.Execution == nil {
		job.Execution = initialExecution(job.Labels)
	}
	job.Outcome = jobOutcome(job)
	if err := s.currentSizing(r.Context(), &job); err != nil {
		fail(w, 503, "sizing unavailable")
		return
	}
	writeJSON(w, representRecovery(job))
}

func randomOwner() string {
	return rand.Text()
}
