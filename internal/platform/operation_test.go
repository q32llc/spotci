package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type multiProvider struct{ fakeProvider }

func (p *multiProvider) Delete(_ context.Context, m Instance) error {
	p.deletes++
	for i, x := range p.obs.Instances {
		if x.ID == m.ID {
			p.obs.Instances = append(p.obs.Instances[:i], p.obs.Instances[i+1:]...)
			p.obs.Target--
			break
		}
	}
	return nil
}

type actionGitHub struct {
	*fakeGitHub
	runs        map[int64]runObservation
	siblings    map[int64][]contract.Job
	attemptJobs map[int64]map[int][]contract.Job
	cancelled   []int64
	reruns      []int64
	rerunError  error
}

func (g *actionGitHub) Run(_ context.Context, id int64) (runObservation, error) {
	r, ok := g.runs[id]
	if !ok {
		return r, ErrNotFound
	}
	return r, nil
}
func (g *actionGitHub) RunJobs(_ context.Context, id int64, attempt int) ([]contract.Job, error) {
	if byAttempt, ok := g.attemptJobs[id]; ok {
		jobs, ok := byAttempt[attempt]
		if !ok {
			return nil, ErrNotFound
		}
		return jobs, nil
	}
	return g.siblings[id], nil
}
func (g *actionGitHub) CancelRun(_ context.Context, id int64) error {
	g.cancelled = append(g.cancelled, id)
	return nil
}
func (g *actionGitHub) RerunJob(_ context.Context, id int64) error {
	g.reruns = append(g.reruns, id)
	return g.rerunError
}

func operationFixture() (*Server, *multiProvider, *actionGitHub, *fakeDispatcher, *time.Time) {
	s, _, fake, d := fixture()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	p := &multiProvider{}
	g := &actionGitHub{fakeGitHub: fake, runs: map[int64]runObservation{}, siblings: map[int64][]contract.Job{}}
	s.provider = p
	s.github = g
	s.cfg.Mode = "controller"
	s.cfg.Pool = "default"
	s.cfg.MaxCapacity = 2
	s.cfg.OperatorEmail = "operator@example"
	s.now = func() time.Time { return now }
	return s, p, g, d, &now
}
func postOperation(t *testing.T, s *Server, path, actor, scope string, input any, status int) contract.Operation {
	t.Helper()
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	r.Header.Set("X-SpotCI-Identity", s.cfg.APISA)
	r.Header.Set(contract.ActorHeader, actor)
	r.Header.Set(contract.ScopeHeader, scope)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	needStatus(t, w, status)
	var out contract.Operation
	if status == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out
}
func preview(t *testing.T, s *Server, req contract.OperationPreview) contract.Operation {
	t.Helper()
	return postOperation(t, s, contract.OperationPreviewPath, s.cfg.OperatorEmail, contract.WriteScope, req, 200)
}
func commit(t *testing.T, s *Server, op contract.Operation, key string) contract.Operation {
	t.Helper()
	return postOperation(t, s, contract.OperationCommitPath, s.cfg.OperatorEmail, contract.WriteScope, contract.OperationCommit{IntentID: op.ID, IdempotencyKey: key, Confirm: true}, 200)
}
func observe(t *testing.T, s *Server, g *actionGitHub, id, runID int64, attempt int, status, conclusion, runner string) {
	t.Helper()
	j := contract.Job{ID: id, InstallationID: s.cfg.InstallationID, Repository: s.cfg.Repository, RunID: runID, Attempt: attempt, Name: "job", Status: status, Conclusion: conclusion, RunnerName: runner}
	if runner != "" {
		j.RunnerID = 7
	}
	g.jobs[id] = j
	if err := s.observeJob(context.Background(), j, s.now(), "test"); err != nil {
		t.Fatal(err)
	}
}
func reconcileOK(t *testing.T, s *Server) {
	t.Helper()
	if err := s.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func bootWorker(t *testing.T, s *Server, p *multiProvider, id string) string {
	t.Helper()
	name := "vm-" + id
	p.obs.Instances = append(p.obs.Instances, Instance{ID: id, Name: name, Action: "NONE"})
	boot, err := s.Worker(context.Background(), contract.WorkerEvent{InstanceID: id, InstanceName: name, Generation: 1, Kind: "boot"})
	if err != nil || boot.Action != "wait" {
		t.Fatalf("boot %s: %+v %v", id, boot, err)
	}
	claim, err := s.Worker(context.Background(), contract.WorkerEvent{InstanceID: id, InstanceName: name, Generation: 1, Kind: "claim"})
	if err != nil || claim.Action != "run" {
		t.Fatalf("claim %s: %+v %v", id, claim, err)
	}
	return claim.RunnerName
}

func TestC3ScaleDrainExpiryAndReplay(t *testing.T) {
	s, p, g, d, now := operationFixture()
	observe(t, s, g, 1, 10, 1, "queued", "", "")
	observe(t, s, g, 2, 20, 1, "queued", "", "")
	reconcileOK(t, s)
	if p.obs.Target != 1 {
		t.Fatal(p.obs)
	}
	r1 := bootWorker(t, s, p, "11")
	observe(t, s, g, 1, 10, 1, "in_progress", "", r1)
	req := contract.OperationPreview{Kind: contract.ScalePool, Target: s.cfg.Pool, Limit: 2, DurationSeconds: 60}
	postOperation(t, s, contract.OperationPreviewPath, "viewer@example", contract.WriteScope, req, 403)
	postOperation(t, s, contract.OperationPreviewPath, s.cfg.OperatorEmail, "spotci.read", req, 403)
	op := preview(t, s, req)
	postOperation(t, s, contract.OperationCommitPath, s.cfg.OperatorEmail, contract.WriteScope, contract.OperationCommit{IntentID: op.ID, IdempotencyKey: "scale"}, 400)
	before := d.calls
	first := commit(t, s, op, "scale")
	// A confirmation replay remains available even while reconciliation holds
	// the provider lease, so an agent can recover from a lost response.
	if err := s.store.Update(context.Background(), func(st *state, _ jobs) error {
		st.Lease, st.LeaseUntil = "reconciler", now.Add(time.Minute)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	second := commit(t, s, op, "scale")
	if err := s.store.Update(context.Background(), func(st *state, _ jobs) error {
		st.Lease, st.LeaseUntil = "", time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if first.Status != "succeeded" || first.ID != second.ID || d.calls != before+1 {
		t.Fatalf("commit replay: %+v %+v dispatch=%d", first, second, d.calls-before)
	}
	postOperation(t, s, contract.OperationCommitPath, s.cfg.OperatorEmail, contract.WriteScope, contract.OperationCommit{IntentID: op.ID, IdempotencyKey: "different", Confirm: true}, 409)
	reconcileOK(t, s)
	if p.obs.Target != 2 {
		t.Fatalf("scale did not reach cap: %+v", p.obs)
	}
	r2 := bootWorker(t, s, p, "12")
	observe(t, s, g, 2, 20, 1, "in_progress", "", r2)
	*now = now.Add(61 * time.Second)
	reconcileOK(t, s)
	var pool contract.Pool
	getRead(t, s, "/v1/pools/default", s.cfg.APISA, 200, &pool)
	if pool.Limit != 1 || pool.WorkerCount != 2 || p.obs.Target != 2 {
		t.Fatalf("expiry preempted live work: %+v", pool)
	}
	var expired contract.Operation
	getRead(t, s, "/v1/operations/"+op.ID, s.cfg.APISA, 200, &expired)
	if expired.Status != "expired" {
		t.Fatalf("missing expiry audit: %+v", expired)
	}
	observe(t, s, g, 2, 20, 1, "completed", "success", r2)
	reconcileOK(t, s)
	reconcileOK(t, s)
	if p.obs.Target != 1 || len(p.obs.Instances) != 1 || p.obs.Instances[0].ID != "11" {
		t.Fatalf("wrong worker removed: %+v", p.obs)
	}
	postOperation(t, s, contract.OperationPreviewPath, s.cfg.OperatorEmail, contract.WriteScope, contract.OperationPreview{Kind: contract.DrainRunner, Target: r1, Generation: 2}, 409)
	drain := preview(t, s, contract.OperationPreview{Kind: contract.DrainRunner, Target: r1, Generation: 1})
	if op := commit(t, s, drain, "drain"); op.Status != "pending" {
		t.Fatal(op)
	}
	reconcileOK(t, s)
	if p.obs.Target != 1 {
		t.Fatal("drain preempted running job")
	}
	observe(t, s, g, 1, 10, 1, "completed", "success", r1)
	reconcileOK(t, s)
	reconcileOK(t, s)
	var retired contract.Operation
	getRead(t, s, "/v1/operations/"+drain.ID, s.cfg.APISA, 200, &retired)
	if retired.Status != "succeeded" || p.obs.Target != 0 {
		t.Fatalf("drain not observed: %+v %+v", retired, p.obs)
	}
	var audit contract.AuditPage
	getRead(t, s, "/v1/audit?limit=100", s.cfg.APISA, 200, &audit)
	scaleSucceeded := 0
	for _, event := range audit.Events {
		if event.OperationID == op.ID && event.Status == "succeeded" {
			scaleSucceeded++
		}
	}
	if scaleSucceeded != 1 {
		t.Fatalf("idempotency generated %d succeeded audits", scaleSucceeded)
	}
	var scoped contract.AuditPage
	path := "/v1/audit?operation_id=" + op.ID + "&limit=1"
	getRead(t, s, path, s.cfg.APISA, 200, &scoped)
	if len(scoped.Events) != 1 || scoped.Events[0].OperationID != op.ID || scoped.NextCursor == "" {
		t.Fatal(scoped)
	}
	cursor := scoped.NextCursor
	getRead(t, s, path+"&cursor="+url.QueryEscape(cursor), s.cfg.APISA, 200, &scoped)
	if len(scoped.Events) != 1 || scoped.Events[0].OperationID != op.ID {
		t.Fatal(scoped)
	}
	getRead(t, s, "/v1/audit?operation_id="+drain.ID+"&cursor="+url.QueryEscape(cursor), s.cfg.APISA, 400, nil)
	getRead(t, s, "/v1/audit?operation_id="+op.ID+"&since="+url.QueryEscape(now.Add(time.Hour).Format(time.RFC3339)), s.cfg.APISA, 200, &scoped)
	if len(scoped.Events) != 0 {
		t.Fatal(scoped)
	}

}
func TestC3PauseResumeAndStaleIntent(t *testing.T) {
	s, p, g, _, now := operationFixture()
	reconcileOK(t, s)
	pause := preview(t, s, contract.OperationPreview{Kind: contract.PausePool, Target: s.cfg.Pool})
	observe(t, s, g, 1, 10, 1, "queued", "", "")
	postOperation(t, s, contract.OperationCommitPath, s.cfg.OperatorEmail, contract.WriteScope, contract.OperationCommit{IntentID: pause.ID, IdempotencyKey: "stale", Confirm: true}, 409)
	pause = preview(t, s, contract.OperationPreview{Kind: contract.PausePool, Target: s.cfg.Pool})
	commit(t, s, pause, "pause")
	reconcileOK(t, s)
	if p.obs.Target != 0 {
		t.Fatal("paused pool requested capacity")
	}
	resume := preview(t, s, contract.OperationPreview{Kind: contract.ResumePool, Target: s.cfg.Pool})
	*now = now.Add(3 * time.Minute)
	postOperation(t, s, contract.OperationCommitPath, s.cfg.OperatorEmail, contract.WriteScope, contract.OperationCommit{IntentID: resume.ID, IdempotencyKey: "expired", Confirm: true}, 409)
	reconcileOK(t, s)
	resume = preview(t, s, contract.OperationPreview{Kind: contract.ResumePool, Target: s.cfg.Pool})
	commit(t, s, resume, "resume")
	reconcileOK(t, s)
	if p.obs.Target != 1 {
		t.Fatal("resumed pool failed to admit queued work")
	}
}
func TestC3CancellationSuppressesDemandAndRecovery(t *testing.T) {
	s, p, g, _, _ := operationFixture()
	reconcileOK(t, s)
	observe(t, s, g, 1, 10, 1, "queued", "", "")
	g.runs[10] = runObservation{ID: 10, Attempt: 1, Status: "in_progress"}
	g.siblings[10] = []contract.Job{{ID: 1, RunID: 10, Status: "queued"}, {ID: 99, RunID: 10, Status: "in_progress"}}
	cancel := preview(t, s, contract.OperationPreview{Kind: contract.CancelRun, Target: "10"})
	if !reflect.DeepEqual(cancel.AffectedJobs, []int64{1, 99}) {
		t.Fatalf("incomplete siblings: %+v", cancel)
	}
	commit(t, s, cancel, "cancel")
	observe(t, s, g, 2, 10, 1, "queued", "", "") // delayed sibling after durable intent
	reconcileOK(t, s)
	reconcileOK(t, s)
	if p.obs.Target != 0 || !reflect.DeepEqual(g.cancelled, []int64{10}) {
		t.Fatalf("cancellation not single-shot or demand revived: %v %+v", g.cancelled, p.obs)
	}
	g.runs[10] = runObservation{ID: 10, Attempt: 1, Status: "completed", Conclusion: "cancelled"}
	observe(t, s, g, 1, 10, 1, "completed", "cancelled", "")
	observe(t, s, g, 2, 10, 1, "completed", "cancelled", "")
	reconcileOK(t, s)
	var op contract.Operation
	getRead(t, s, "/v1/operations/"+cancel.ID, s.cfg.APISA, 200, &op)
	if op.Status != "succeeded" {
		t.Fatal(op)
	}
	if err := s.store.Update(context.Background(), func(st *state, _ jobs) error {
		st.Recoveries[1] = recoveryCandidate{JobID: 1, RunID: 10, Attempt: 1, DetectedAt: s.now(), Status: "waiting"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reconcileOK(t, s)
	if len(g.reruns) != 0 {
		t.Fatal("canceled run recovered")
	}
}
func TestC3ConfirmedWorkerLossRerunsOnlyJobAndObservedDependents(t *testing.T) {
	s, p, g, _, now := operationFixture()
	observe(t, s, g, 1, 10, 1, "queued", "", "")
	reconcileOK(t, s)
	runner := bootWorker(t, s, p, "11")
	observe(t, s, g, 1, 10, 1, "in_progress", "", runner)
	g.runs[10] = runObservation{ID: 10, Attempt: 1, Status: "in_progress"}
	p.obs = Observation{} // real provider confirms that the instance disappeared
	reconcileOK(t, s)
	if len(g.reruns) != 0 {
		t.Fatal("first absence dispatched retry")
	}
	*now = now.Add(10 * time.Second)
	observe(t, s, g, 1, 10, 1, "completed", "failure", runner)
	g.runs[10] = runObservation{ID: 10, Attempt: 1, Status: "completed", Conclusion: "failure"}
	g.rerunError = errors.New("simulated ambiguous retry response")
	reconcileOK(t, s)
	reconcileOK(t, s)
	if !reflect.DeepEqual(g.reruns, []int64{1}) {
		t.Fatalf("rerun job calls: %v", g.reruns)
	}
	g.runs[10] = runObservation{ID: 10, Attempt: 2, Status: "completed", Conclusion: "success"}
	prior, retry := retryFixtureJobs()
	g.attemptJobs = map[int64]map[int][]contract.Job{10: {1: prior, 2: retry}}
	reconcileOK(t, s)
	reconcileOK(t, s)
	var job contract.Job
	getRead(t, s, "/v1/jobs/1", s.cfg.APISA, 200, &job)
	if job.Outcome != "infrastructure_loss" || job.Recovery == nil || job.Recovery.Status != "observed" || job.Recovery.RetryAttempt != 2 || !reflect.DeepEqual(job.Recovery.RerunJobIDs, []int64{101, 102, 103, 104, 105}) ||
		job.Recovery.Attribution == nil || !reflect.DeepEqual(job.Recovery.Attribution.ExecutedJobIDs, []int64{101, 102}) ||
		!reflect.DeepEqual(job.Recovery.Attribution.CarriedForwardJobIDs, []int64{103, 104, 105}) {
		t.Fatalf("missing exact recovery evidence: %+v", job)
	}
	if len(g.reruns) != 1 {
		t.Fatal("ambiguous result dispatched a second retry")
	}
	var recoveryOp contract.Operation
	getRead(t, s, "/v1/operations/recovery-1", s.cfg.APISA, 200, &recoveryOp)
	if recoveryOp.Status != "succeeded" || recoveryOp.Actor != "system" || recoveryOp.Project != s.cfg.Project || !reflect.DeepEqual(recoveryOp.AffectedJobs, []int64{1, 101, 102}) || recoveryOp.RecoveryAttribution == nil || recoveryOp.RecoveryAttribution.Status != "complete" {
		t.Fatal(recoveryOp)
	}
	// The same workflow cannot obtain a second automatic retry after attempt 2.
	observe(t, s, g, 101, 10, 2, "completed", "failure", "")
	g.runs[10] = runObservation{ID: 10, Attempt: 2, Status: "completed", Conclusion: "failure"}
	if err := s.store.Update(context.Background(), func(st *state, _ jobs) error {
		st.Recoveries[101] = recoveryCandidate{JobID: 101, RunID: 10, Attempt: 2, DetectedAt: s.now(), Status: "waiting"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reconcileOK(t, s)
	if len(g.reruns) != 1 {
		t.Fatal("bounded retry policy allowed second rerun")
	}

}

func TestC3WorkerShutdownAndNormalFailureAreDifferent(t *testing.T) {
	s, p, g, _, _ := operationFixture()
	observe(t, s, g, 1, 10, 1, "queued", "", "")
	reconcileOK(t, s)
	runner := bootWorker(t, s, p, "11")
	observe(t, s, g, 1, 10, 1, "in_progress", "", runner)
	response, err := s.Worker(context.Background(), contract.WorkerEvent{InstanceID: "11", InstanceName: "vm-11", Generation: 1, Kind: "interrupted"})
	if err != nil || response.Action != "retire" {
		t.Fatalf("shutdown response: %+v %v", response, err)
	}
	job, err := s.store.GetJob(context.Background(), 1)
	if err != nil || jobOutcome(job) != "infrastructure_loss" || job.Recovery == nil || job.Recovery.Status != "waiting" {
		t.Fatalf("shutdown evidence: %+v %v", job, err)
	}
	observe(t, s, g, 1, 10, 1, "completed", "failure", runner)
	g.runs[10] = runObservation{ID: 10, Attempt: 1, Status: "completed", Conclusion: "failure"}
	// A retry cannot start until the instance is absent and registration removed.
	reconcileOK(t, s)
	if len(g.reruns) != 0 {
		t.Fatal("retry before worker retirement")
	}
	reconcileOK(t, s)
	if len(g.reruns) != 1 {
		t.Fatal("shutdown interruption did not recover")
	}
	// A normal runner exit with failed GitHub result remains a workload failure.
	observe(t, s, g, 2, 20, 1, "queued", "", "")
	reconcileOK(t, s)
	runner = bootWorker(t, s, p, "12")
	observe(t, s, g, 2, 20, 1, "in_progress", "", runner)
	_, err = s.Worker(context.Background(), contract.WorkerEvent{InstanceID: "12", InstanceName: "vm-12", Generation: 1, Kind: "exit"})
	if err != nil {
		t.Fatal(err)
	}
	observe(t, s, g, 2, 20, 1, "completed", "failure", runner)
	g.runs[20] = runObservation{ID: 20, Attempt: 1, Status: "completed", Conclusion: "failure"}
	reconcileOK(t, s)
	reconcileOK(t, s)
	job, err = s.store.GetJob(context.Background(), 2)
	if err != nil || jobOutcome(job) != "job_failure" || job.Recovery != nil || len(g.reruns) != 1 {
		t.Fatalf("normal failure recovered: %+v %v", job, err)
	}
}
