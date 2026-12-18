package platform

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

// Retry fixtures mirror GitHub's all-attempt metadata listing: three copied
// successful rows get new IDs while retaining their original execution facts.
func retryFixtureJobs() ([]contract.Job, []contract.Job) {
	at := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	job := func(id int64, attempt int, name, conclusion string, runner int64, start, end time.Time) contract.Job {
		return (githubJob{ID: id, RunID: 10, Attempt: attempt, Name: name, Status: "completed",
			Conclusion: conclusion, RunnerID: runner, RunnerName: "fixture", StartedAt: start, CompletedAt: end}).contract(123, "team/private")
	}
	prior := []contract.Job{
		job(1, 1, "Recoverable", "failure", 1, at, at.Add(time.Minute)),
		job(2, 1, "Dependent", "skipped", 0, time.Time{}, at.Add(time.Minute)),
		job(3, 1, "Hold", "success", 3, at, at.Add(30*time.Second)),
		job(4, 1, "Sibling", "success", 4, at, at.Add(45*time.Second)),
		job(5, 1, "Gate", "success", 5, at.Add(30*time.Second), at.Add(50*time.Second)),
	}
	retry := []contract.Job{
		job(101, 2, "Recoverable", "success", 11, at.Add(2*time.Minute), at.Add(3*time.Minute)),
		job(102, 2, "Dependent", "success", 12, at.Add(3*time.Minute), at.Add(4*time.Minute)),
	}
	for i, old := range prior[2:] {
		old.ID = int64(103 + i)
		old.Attempt = 2
		retry = append(retry, old)
	}
	return prior, retry
}

func TestRetryAttributionUsesExecutionEvidence(t *testing.T) {
	rec := recoveryCandidate{JobID: 1, RunID: 10, Attempt: 1}
	prior, retry := retryFixtureJobs()
	got := attributeRetry(rec, prior, retry)
	if got.Status != "complete" || !reflect.DeepEqual(got.AttemptJobIDs, []int64{101, 102, 103, 104, 105}) ||
		!reflect.DeepEqual(got.ExecutedJobIDs, []int64{101, 102}) || !reflect.DeepEqual(got.CarriedForwardJobIDs, []int64{103, 104, 105}) ||
		len(got.UnresolvedJobIDs) != 0 {
		t.Fatalf("incorrect actual execution attribution: %+v", got)
	}

	// Exact-looking copied timestamps with a changed runner do not prove a
	// fresh execution, and absent timestamps cannot prove execution either.
	retry[2].RunnerID = 99
	retry[1].Events = nil
	got = attributeRetry(rec, prior, retry)
	if got.Status != "partial" || !reflect.DeepEqual(got.ExecutedJobIDs, []int64{101}) ||
		!reflect.DeepEqual(got.CarriedForwardJobIDs, []int64{104, 105}) || !reflect.DeepEqual(got.UnresolvedJobIDs, []int64{102, 103}) {
		t.Fatalf("ambiguous evidence asserted execution: %+v", got)
	}
}

func TestRetryAttributionRequiresAuthoritativeOriginalBoundary(t *testing.T) {
	rec := recoveryCandidate{JobID: 1, RunID: 10, Attempt: 1}
	prior, retry := retryFixtureJobs()
	unknown := attributeRetry(rec, nil, retry)
	if unknown.Status != "partial" || len(unknown.ExecutedJobIDs)+len(unknown.CarriedForwardJobIDs) != 0 ||
		!reflect.DeepEqual(unknown.UnresolvedJobIDs, unknown.AttemptJobIDs) {
		t.Fatalf("missing prior evidence asserted execution: %+v", unknown)
	}
	prior[1].Events = nil // skipped job's completion time is missing
	partial := attributeRetry(rec, prior, retry)
	if partial.Status != "partial" || len(partial.ExecutedJobIDs) != 0 ||
		!reflect.DeepEqual(partial.CarriedForwardJobIDs, []int64{103, 104, 105}) ||
		!reflect.DeepEqual(partial.UnresolvedJobIDs, []int64{101, 102}) {
		t.Fatalf("incomplete original attempt asserted execution: %+v", partial)
	}

	prior, retry = retryFixtureJobs()
	// GitHub timestamps have finite resolution. Equal to the last prior
	// completion is not evidence of a subsequent execution.
	retry[0].Events[0].At = terminalTimestamp(prior[0])
	partial = attributeRetry(rec, prior, retry)
	if !reflect.DeepEqual(partial.UnresolvedJobIDs, []int64{101}) || !reflect.DeepEqual(partial.ExecutedJobIDs, []int64{102}) {
		t.Fatalf("ambiguous boundary asserted execution: %+v", partial)
	}
}

func TestHistoricalRecoveryReadDoesNotAssertExecutions(t *testing.T) {
	s, _, g, _, _ := operationFixture()
	observe(t, s, g, 1, 10, 1, "completed", "failure", "")
	oldMessage := "GitHub attempt 2 ran jobs 101, 102, 103"
	err := s.store.Update(context.Background(), func(st *state, j jobs) error {
		job, err := j.Get(1)
		if err != nil {
			return err
		}
		job.Recovery = &contract.Recovery{Status: "observed", RetryAttempt: 2,
			RerunJobIDs: []int64{101, 102, 103}, ObservedAt: s.now(), Message: oldMessage}
		job.Events = append(job.Events, contract.Event{Kind: "recovery_observed", At: s.now(), Detail: oldMessage})
		if err := j.Put(job); err != nil {
			return err
		}
		op := contract.Operation{OperationPreview: contract.OperationPreview{Kind: "recover_job", Target: "1"},
			ID: "recovery-1", Actor: "system", Project: s.cfg.Project, Status: "succeeded",
			UpdatedAt: s.now(), AffectedJobs: []int64{1, 101, 102, 103}, Message: oldMessage}
		return saveOperation(j, operationRecord{Operation: op})
	})
	if err != nil {
		t.Fatal(err)
	}
	var job contract.Job
	getRead(t, s, "/v1/jobs/1", s.cfg.APISA, 200, &job)
	if job.Recovery.Attribution == nil || job.Recovery.Attribution.Status != "unclassified" ||
		!reflect.DeepEqual(job.Recovery.RerunJobIDs, []int64{101, 102, 103}) ||
		!reflect.DeepEqual(job.Recovery.Attribution.UnresolvedJobIDs, job.Recovery.RerunJobIDs) ||
		len(job.Recovery.Attribution.ExecutedJobIDs) != 0 || strings.Contains(job.Recovery.Message, " ran jobs ") {
		t.Fatalf("historical metadata misrepresented: %+v", job.Recovery)
	}
	var explanation contract.Explanation
	getRead(t, s, "/v1/jobs/1/explain", s.cfg.APISA, 200, &explanation)
	if explanation.Job.Recovery.Attribution == nil || explanation.Job.Recovery.Attribution.Status != "unclassified" {
		t.Fatalf("historical explanation lacks attribution: %+v", explanation.Job.Recovery)
	}
	for _, event := range explanation.Evidence {
		if event.Kind == "recovery_observed" && strings.Contains(event.Detail, " ran jobs ") {
			t.Fatal("historical explanation asserted execution")
		}
	}
	var op contract.Operation
	getRead(t, s, "/v1/operations/recovery-1", s.cfg.APISA, 200, &op)
	if op.RecoveryAttribution == nil || op.RecoveryAttribution.Status != "unclassified" ||
		!reflect.DeepEqual(op.AffectedJobs, []int64{1}) ||
		!reflect.DeepEqual(op.RecoveryAttribution.AttemptJobIDs, job.Recovery.RerunJobIDs) {
		t.Fatalf("historical operation asserted execution: %+v", op)
	}
	var audits contract.AuditPage
	getRead(t, s, "/v1/audit?operation_id=recovery-1", s.cfg.APISA, 200, &audits)
	if len(audits.Events) != 1 || audits.Events[0].Message != historicalRecoveryMessage {
		t.Fatalf("historical audit asserted execution: %+v", audits)
	}
	stored, err := s.store.GetJob(context.Background(), 1)
	if err != nil || stored.Recovery.Attribution != nil || stored.Recovery.Message != oldMessage {
		t.Fatal("historical persisted evidence was modified")
	}
}

func TestRunJobsRejectsIncompleteAndMismatchedAttemptListings(t *testing.T) {
	valid := githubJob{ID: 101, RunID: 10, Attempt: 2}
	for _, item := range []struct {
		name      string
		total     int
		jobs      []githubJob
		wantError bool
	}{
		{"valid", 1, []githubJob{valid}, false},
		{"incomplete", 2, []githubJob{valid}, true},
		{"duplicate", 2, []githubJob{valid, valid}, true},
		{"wrong attempt", 1, []githubJob{{ID: 101, RunID: 10, Attempt: 1}}, true},
	} {
		t.Run(item.name, func(t *testing.T) {
			app := &GitHubApp{cfg: Config{InstallationID: 123, Repository: "team/private"}, token: "fixture", expires: time.Now().Add(time.Hour)}
			app.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/repos/team/private/actions/runs/10/attempts/2/jobs" {
					t.Fatalf("wrong attempt request: %s", req.URL.Path)
				}
				body, err := json.Marshal(map[string]any{"total_count": item.total, "jobs": item.jobs})
				if err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			})}
			jobs, err := app.RunJobs(context.Background(), 10, 2)
			if (err != nil) != item.wantError || !item.wantError && len(jobs) != 1 {
				t.Fatalf("listing validation: jobs=%v err=%v", jobs, err)
			}
		})
	}
}
