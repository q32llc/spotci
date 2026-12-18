package platform

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type executionEvidence struct {
	started, finished time.Time
	runnerID          int64
	runnerName        string
}

// GitHub may report a new metadata ID for a completed previous-attempt row.
// Only a complete lifecycle and a runner identity establish an execution.
func observedExecution(job contract.Job) (executionEvidence, bool) {
	e := executionEvidence{runnerID: job.RunnerID, runnerName: job.RunnerName}
	if job.Status != "completed" || (e.runnerID <= 0 && e.runnerName == "") {
		return e, false
	}
	for _, event := range job.Events {
		switch event.Kind {
		case "running":
			if !e.started.IsZero() && !e.started.Equal(event.At) {
				return e, false
			}
			e.started = event.At
		case "finished":
			if !e.finished.IsZero() && !e.finished.Equal(event.At) {
				return e, false
			}
			e.finished = event.At
		}
	}
	return e, !e.started.IsZero() && !e.finished.IsZero() && !e.finished.Before(e.started)
}

func sameExecution(a, b executionEvidence) bool {
	return a.started.Equal(b.started) && a.finished.Equal(b.finished) &&
		a.runnerID == b.runnerID && a.runnerName == b.runnerName
}

func terminalTimestamp(job contract.Job) time.Time {
	if job.Status != "completed" {
		return time.Time{}
	}
	var at time.Time
	for _, event := range job.Events {
		if event.Kind == "finished" {
			if !at.IsZero() && !at.Equal(event.At) {
				return time.Time{}
			}
			at = event.At
		}
	}
	return at
}

func emptyAttribution() *contract.RecoveryAttribution {
	return &contract.RecoveryAttribution{
		Status: "complete", AttemptJobIDs: []int64{}, ExecutedJobIDs: []int64{},
		CarriedForwardJobIDs: []int64{}, UnresolvedJobIDs: []int64{},
	}
}

// attributeRetry uses GitHub's exact prior and retry attempt listings. A
// fresh row with a runner and a start after every prior job finished proves
// execution in the next attempt. A matching complete lifecycle, runner,
// logical job name and conclusion proves a carried-forward result. Missing
// data or ambiguous timestamps are reported without a guessed attribution.
func attributeRetry(rec recoveryCandidate, prior, retry []contract.Job) *contract.RecoveryAttribution {
	out := emptyAttribution()
	priorComplete := len(prior) > 0
	originalPresent := false
	var lastFinished time.Time
	priorByName := map[string][]contract.Job{}
	seen := map[int64]bool{}
	for _, job := range prior {
		if job.ID <= 0 || seen[job.ID] || job.RunID != rec.RunID || job.Attempt != rec.Attempt {
			priorComplete = false
			continue
		}
		seen[job.ID] = true
		originalPresent = originalPresent || job.ID == rec.JobID
		priorByName[job.Name] = append(priorByName[job.Name], job)
		finished := terminalTimestamp(job)
		if finished.IsZero() {
			priorComplete = false
		} else if finished.After(lastFinished) {
			lastFinished = finished
		}
	}
	priorComplete = priorComplete && originalPresent

	seen = map[int64]bool{}
	for _, job := range retry {
		if job.ID <= 0 || seen[job.ID] {
			out.Status = "partial"
			continue
		}
		seen[job.ID] = true
		out.AttemptJobIDs = append(out.AttemptJobIDs, job.ID)
		e, complete := observedExecution(job)
		if job.RunID != rec.RunID || job.Attempt != rec.Attempt+1 || !complete {
			out.UnresolvedJobIDs = append(out.UnresolvedJobIDs, job.ID)
			continue
		}
		identical := 0
		if job.Name != "" && job.Conclusion != "" {
			for _, old := range priorByName[job.Name] {
				oldEvidence, ok := observedExecution(old)
				if ok && old.Conclusion == job.Conclusion && sameExecution(oldEvidence, e) {
					identical++
				}
			}
		}
		switch {
		case identical == 1:
			out.CarriedForwardJobIDs = append(out.CarriedForwardJobIDs, job.ID)
		case identical == 0 && priorComplete && e.started.After(lastFinished):
			out.ExecutedJobIDs = append(out.ExecutedJobIDs, job.ID)
		default:
			out.UnresolvedJobIDs = append(out.UnresolvedJobIDs, job.ID)
		}
	}
	for _, ids := range [][]int64{out.AttemptJobIDs, out.ExecutedJobIDs, out.CarriedForwardJobIDs, out.UnresolvedJobIDs} {
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	}
	if len(out.UnresolvedJobIDs) > 0 || len(out.AttemptJobIDs) == 0 {
		out.Status = "partial"
	}
	return out
}

func attributionMessage(attempt int, attribution *contract.RecoveryAttribution) string {
	return fmt.Sprintf("GitHub retry attempt %d observed. Executed again: %s. Carried-forward results: %s. Execution unconfirmed: %s.",
		attempt, attributionIDs(attribution.ExecutedJobIDs), attributionIDs(attribution.CarriedForwardJobIDs),
		attributionIDs(attribution.UnresolvedJobIDs))
}

func attributionIDs(ids []int64) string {
	if len(ids) == 0 {
		return "none observed"
	}
	values := make([]string, len(ids))
	for i, id := range ids {
		values[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(values, ", ")
}

// Records produced before execution attribution retain their original metadata
// IDs, while explicitly marking execution as unknown in the read contract.
func historicalAttribution(ids []int64) *contract.RecoveryAttribution {
	out := emptyAttribution()
	out.Status = "unclassified"
	out.AttemptJobIDs = append(out.AttemptJobIDs, ids...)
	out.UnresolvedJobIDs = append(out.UnresolvedJobIDs, ids...)
	return out
}

const historicalRecoveryMessage = "Historical GitHub retry metadata recorded; execution attribution unavailable."

func representRecovery(job contract.Job) contract.Job {
	if job.Recovery == nil || job.Recovery.Status != "observed" || job.Recovery.Attribution != nil {
		return job
	}
	recovery := *job.Recovery
	recovery.Attribution = historicalAttribution(recovery.RerunJobIDs)
	recovery.Message = historicalRecoveryMessage
	job.Recovery = &recovery
	job.Events = append([]contract.Event(nil), job.Events...)
	for i, event := range job.Events {
		if event.Kind == "recovery_observed" {
			job.Events[i].Detail = historicalRecoveryMessage
		}
	}
	return job
}

func representRecoveryOperation(op contract.Operation) contract.Operation {
	if op.Kind != "recover_job" || op.Status != "succeeded" || op.RecoveryAttribution != nil {
		return op
	}
	original, _ := strconv.ParseInt(op.Target, 10, 64)
	var metadata []int64
	for i, id := range op.AffectedJobs {
		if i == 0 && id == original {
			continue
		}
		metadata = append(metadata, id)
	}
	op.RecoveryAttribution = historicalAttribution(metadata)
	op.AffectedJobs = []int64{}
	if original > 0 {
		op.AffectedJobs = append(op.AffectedJobs, original)
	}
	op.Message = historicalRecoveryMessage
	return op
}

func representRecoveryAudit(event contract.OperationAudit) contract.OperationAudit {
	if event.Kind == "recover_job" && event.Status == "succeeded" &&
		strings.HasPrefix(event.Message, "GitHub attempt ") && strings.Contains(event.Message, " ran jobs ") {
		event.Message = historicalRecoveryMessage
	}
	return event
}
