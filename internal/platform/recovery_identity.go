package platform

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

func (rec recoveryCandidate) ownsJob(job contract.Job) bool {
	return rec.JobID == job.ID && rec.RunID == job.RunID && rec.Attempt == job.Attempt &&
		rec.WorkerID != "" && rec.WorkerID == job.InstanceID && rec.Generation > 0 && rec.Generation == job.Generation &&
		runnerMatches(job, rec.RunnerID, rec.RunnerName)
}

// A legacy waiting recovery may predate the recorded numeric identity. Only
// an authoritative GitHub observation and the retired worker record can
// upgrade that candidate. No new retry is issued from a name-only history.
func (s *Server) confirmRecoveryIdentity(ctx context.Context, rec recoveryCandidate, job contract.Job, now time.Time) (recoveryCandidate, bool, error) {
	if rec.ownsJob(job) {
		return rec, true, nil
	}
	fresh, err := s.github.Job(ctx, job.ID)
	if err != nil {
		slog.Warn("GitHub recovery runner identity unavailable", "job", job.ID, "error", err)
		return rec, false, nil
	}
	if fresh.ID != job.ID || fresh.RunID != rec.RunID || fresh.Attempt != rec.Attempt ||
		!strings.EqualFold(fresh.Repository, job.Repository) || fresh.InstallationID != job.InstallationID {
		return rec, false, nil
	}
	if err := s.observeJob(ctx, fresh, now, "github API"); err != nil {
		return rec, false, err
	}
	job, err = s.store.GetJob(ctx, rec.JobID)
	if err != nil {
		return rec, false, err
	}
	if rec.RunnerID > 0 {
		return rec, rec.ownsJob(job), nil
	}
	if !job.RunnerIdentityObserved || job.RunnerIdentityConflict || job.RunnerName == "" || rec.WorkerID == "" {
		return rec, false, nil
	}
	archived, err := s.store.ReadWorker(ctx, job.RunnerName)
	if errors.Is(err, ErrNotFound) {
		return rec, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	if archived.InstanceID != rec.WorkerID || !workerOwnsJob(&archived, job) {
		return rec, false, nil
	}
	rec.RunnerID, rec.RunnerName, rec.Generation = archived.RunnerID, archived.RunnerName, archived.Generation
	return rec, rec.ownsJob(job), nil
}
