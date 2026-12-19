package platform

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/identity"
)

type fakeProvider struct {
	obs     Observation
	resizes []int
	deletes int
}

func (p *fakeProvider) Observe(context.Context) (Observation, error) { return p.obs, nil }
func (p *fakeProvider) Resize(_ context.Context, n int) error {
	p.resizes = append(p.resizes, n)
	p.obs.Target = n
	if n == 0 {
		p.obs.Instances = nil
	}
	return nil
}
func (p *fakeProvider) Delete(_ context.Context, _ Instance) error {
	p.deletes++
	p.obs.Target = 0
	p.obs.Instances = nil
	return nil
}

type fakeGitHub struct {
	jobs              map[int64]contract.Job
	registered        []string
	removed           []string
	removedReferences []RunnerReference
	foundReferences   []RunnerReference
	removeErr         error
	failRegistration  bool
}

func (g *fakeGitHub) Register(_ context.Context, name string) (Registration, error) {
	g.registered = append(g.registered, name)
	if g.failRegistration {
		return Registration{}, errors.New("ambiguous registration")
	}
	return Registration{ID: 7, Name: name, JIT: "private-jit-config"}, nil
}
func (g *fakeGitHub) Remove(_ context.Context, runner RunnerReference) error {
	g.removed = append(g.removed, runner.Name)
	g.removedReferences = append(g.removedReferences, runner)
	return g.removeErr
}
func (g *fakeGitHub) FindRunner(_ context.Context, runner RunnerReference) (int64, error) {
	g.foundReferences = append(g.foundReferences, runner)
	for _, name := range g.registered {
		if name == runner.Name {
			return 7, nil
		}
	}
	return 0, nil
}
func (g *fakeGitHub) Job(_ context.Context, id int64) (contract.Job, error) {
	job, ok := g.jobs[id]
	if !ok {
		return job, errors.New("not observed")
	}
	return job, nil
}

type fakeDispatcher struct {
	calls int
	err   error
}

func (d *fakeDispatcher) Dispatch(context.Context) error { d.calls++; return d.err }
func fixture() (*Server, *fakeProvider, *fakeGitHub, *fakeDispatcher) {
	p := &fakeProvider{}
	g := &fakeGitHub{jobs: map[int64]contract.Job{}}
	d := &fakeDispatcher{}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cfg := Config{Mode: "webhook", Project: "project", Org: "team", Repository: "team/private", InstallationID: 123, RunnerGroupID: 42, ControllerURL: "https://controller.example", TaskSA: "tasks@example", WorkerSA: "worker@example", APISA: "api@example"}
	s := &Server{cfg: cfg, store: NewMemoryStore(), provider: p, github: g, dispatcher: d, webhookSecret: []byte("test-secret"), now: func() time.Time { now = now.Add(time.Second); return now }, verify: func(r *http.Request, _ string) (identity.Claims, error) {
		return identity.Claims{Principal: r.Header.Get("X-SpotCI-Identity"), Account: "project", InstanceID: "11", InstanceName: "vm-11"}, nil
	}}
	return s, p, g, d
}
func signedHook(t *testing.T, s *Server, status string, installation int, repo string, private bool, runner string, signatureValid bool) *httptest.ResponseRecorder {
	t.Helper()
	job := map[string]any{"id": 101, "run_id": 42, "run_attempt": 1, "head_sha": "abcdef", "name": "smoke", "status": status, "html_url": "https://github.com/team/private/actions/runs/42/job/101", "labels": []string{"self-hosted", "spotci"}, "runner_name": runner}
	if runner != "" {
		job["runner_id"] = 7
	}
	if status == "completed" {
		job["conclusion"] = "success"
	}
	body, err := json.Marshal(map[string]any{"action": status, "installation": map[string]any{"id": installation}, "repository": map[string]any{"full_name": repo, "private": private}, "workflow_job": job})
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, s.webhookSecret)
	mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !signatureValid {
		sig = "sha256=bad"
	}
	r := httptest.NewRequest(http.MethodPost, contract.WebhookPath, bytes.NewReader(body))
	r.Header.Set("X-GitHub-Event", "workflow_job")
	r.Header.Set("X-GitHub-Delivery", "delivery-id")
	r.Header.Set("X-Hub-Signature-256", sig)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}
func needStatus(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("status %d, want %d: %s", w.Code, want, w.Body.String())
	}
}
func workerRequest(t *testing.T, s *Server, event, instance string, generation int64) contract.WorkerResponse {
	t.Helper()
	body, _ := json.Marshal(contract.WorkerEvent{InstanceID: instance, InstanceName: "vm-11", Generation: generation, Kind: event})
	r := httptest.NewRequest(http.MethodPost, contract.WorkerPath, bytes.NewReader(body))
	r.Header.Set("X-SpotCI-Identity", s.cfg.WorkerSA)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	needStatus(t, w, 200)
	var response contract.WorkerResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response
}
func TestDisposableLifecycleAndLostDispatch(t *testing.T) {
	ctx := context.Background()
	s, p, g, d := fixture()
	d.err = errors.New("queue down")
	needStatus(t, signedHook(t, s, "queued", 123, "team/private", true, "", true), 202)
	needStatus(t, signedHook(t, s, "queued", 123, "team/private", true, "", true), 202)
	if d.calls != 2 {
		t.Fatal("dispatch not attempted")
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.resizes) != 1 || p.obs.Target != 1 {
		t.Fatalf("duplicate capacity: %v", p.resizes)
	}
	p.obs.Instances = []Instance{{ID: "11", Name: "vm-11", URL: "https://instance/vm-11", Action: "NONE"}}
	s.cfg.Mode = "controller"
	if got := workerRequest(t, s, "boot", "11", 1); got.Action != "wait" {
		t.Fatalf("boot: %+v", got)
	}
	claim := workerRequest(t, s, "claim", "11", 1)
	if claim.Action != "run" || claim.JIT == "" {
		t.Fatal("claim missing JIT")
	}
	s.cfg.Mode = "webhook"
	needStatus(t, signedHook(t, s, "in_progress", 123, "team/private", true, claim.RunnerName, true), 202)
	needStatus(t, signedHook(t, s, "completed", 123, "team/private", true, claim.RunnerName, true), 202)
	// Delayed queued event cannot restart completed work.
	needStatus(t, signedHook(t, s, "queued", 123, "team/private", true, "", true), 202)
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if p.obs.Target != 0 || len(p.obs.Instances) != 0 || p.deletes != 1 || len(g.removed) != 1 || len(g.registered) != 1 {
		t.Fatalf("unexpected final capacity/registrations: %+v %+v", p, g)
	}
	if got := g.removedReferences[0]; got.ID != 7 || got.GroupID != 42 {
		t.Fatalf("worker cleanup lost its immutable GitHub runner identity: %+v", got)
	}
	job, err := s.store.GetJob(ctx, 101)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "completed" || job.Conclusion != "success" || job.InstanceID != "11" || job.Generation != 1 {
		t.Fatalf("bad job: %+v", job)
	}
	for _, kind := range []string{"queued", "capacity_requested", "booting", "registered", "running", "finished", "retired"} {
		count := 0
		for _, event := range job.Events {
			if event.Kind == kind {
				count++
			}
		}
		if count != 1 {
			t.Errorf("event %s count %d", kind, count)
		}
	}
	s.cfg.Mode = "controller"
	r := httptest.NewRequest(http.MethodGet, contract.JobsPath+"101", nil)
	r.Header.Set("X-SpotCI-Identity", s.cfg.APISA)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	needStatus(t, w, 200)
	if bytes.Contains(w.Body.Bytes(), []byte(claim.JIT)) {
		t.Fatal("JIT leaked via job API")
	}
}
func TestAdmissionAndRouteIdentities(t *testing.T) {
	s, p, _, d := fixture()
	needStatus(t, signedHook(t, s, "queued", 999, "team/private", true, "", true), 403)
	needStatus(t, signedHook(t, s, "queued", 123, "team/private", true, "", false), 401)
	needStatus(t, signedHook(t, s, "queued", 123, "team/public", false, "", true), 204)
	needStatus(t, signedHook(t, s, "queued", 123, "team/other", true, "", true), 204)
	if d.calls != 0 || p.obs.Target != 0 {
		t.Fatal("unadmitted demand dispatched")
	}
	if _, err := s.store.GetJob(context.Background(), 101); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, test := range []struct {
		mode, path, method, token string
		want                      int
	}{{"webhook", contract.ReconcilePath, "POST", s.cfg.TaskSA, 404}, {"controller", contract.WebhookPath, "POST", "", 404}, {"controller", contract.ReconcilePath, "POST", s.cfg.WorkerSA, 403}, {"controller", contract.JobsPath + "101", "GET", s.cfg.WorkerSA, 403}, {"controller", contract.WorkerPath, "POST", s.cfg.APISA, 403}} {
		t.Run(fmt.Sprint(test.path, "/", test.token), func(t *testing.T) {
			s.cfg.Mode = test.mode
			r := httptest.NewRequest(test.method, test.path, nil)
			r.Header.Set("X-SpotCI-Identity", test.token)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			needStatus(t, w, test.want)
		})
	}
	s.cfg.Mode = "controller"
	r := httptest.NewRequest(http.MethodPost, contract.WorkerPath, bytes.NewReader([]byte(`{"instance_id":"99","instance_name":"vm-11","generation":1,"kind":"claim"}`)))
	r.Header.Set("X-SpotCI-Identity", s.cfg.WorkerSA)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	needStatus(t, w, 403)
}
func TestAmbiguousClaimCannotRegisterTwice(t *testing.T) {
	ctx := context.Background()
	s, p, g, _ := fixture()
	needStatus(t, signedHook(t, s, "queued", 123, "team/private", true, "", true), 202)
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	p.obs.Instances = []Instance{{ID: "11", Name: "vm-11", Action: "NONE"}}
	s.cfg.Mode = "controller"
	workerRequest(t, s, "boot", "11", 1)
	g.failRegistration = true
	if got := workerRequest(t, s, "claim", "11", 1); got.Action != "retire" || got.JIT != "" {
		t.Fatal("ambiguous claim was not retired")
	}
	if got := workerRequest(t, s, "claim", "11", 1); got.Action != "retire" {
		t.Fatal("second claim accepted")
	}
	if len(g.registered) != 1 {
		t.Fatal("duplicate registration")
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(g.removed) != 1 || g.removed[0] != g.registered[0] {
		t.Fatal("ambiguous registration not cleaned up")
	}
	if got := g.removedReferences[0]; got.ID != 7 || got.GroupID != 42 ||
		len(g.foundReferences) != 1 || g.foundReferences[0].ID != 0 || g.foundReferences[0].GroupID != 42 {
		t.Fatalf("ambiguous cleanup did not preserve its intended runner group: %+v", got)
	}
}

func TestBusyRunnerCleanupPreservesExactRegistrationUntilRetry(t *testing.T) {
	ctx := context.Background()
	s, _, g, _ := fixture()
	// A worker persisted by an older release has no runner-group field.
	if err := s.store.Update(ctx, func(st *state, _ jobs) error {
		st.Workers["11"] = &worker{InstanceID: "11", Name: "vm-11", Generation: 1,
			RunnerName: "spotci-11-1", RunnerID: 77, Phase: "retire", Seen: s.now()}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	g.removeErr = &httpError{Status: http.StatusUnprocessableEntity}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := s.snapshot(ctx)
	if err != nil || view.Workers["11"] == nil || len(g.removedReferences) != 1 {
		t.Fatal("busy runner cleanup lost its durable retry identity")
	}
	want := RunnerReference{ID: 77, Name: "spotci-11-1", GroupID: s.cfg.RunnerGroupID}
	if g.removedReferences[0] != want {
		t.Fatalf("legacy cleanup ref changed: %+v", g.removedReferences[0])
	}
	g.removeErr = nil
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	view, err = s.snapshot(ctx)
	if err != nil || view.Workers["11"] != nil || len(g.removedReferences) != 2 || g.removedReferences[1] != want {
		t.Fatal("retry failed to clean the same recorded runner")
	}
}

func TestAmbiguousRunnerCleanupPersistsResolvedIDBeforeBusyDelete(t *testing.T) {
	ctx := context.Background()
	s, _, g, _ := fixture()
	w := &worker{InstanceID: "11", Name: "vm-11", Generation: 1, RunnerName: "spotci-11-1",
		RunnerGroupID: 99, Phase: "retire", Seen: s.now()}
	if err := s.store.Update(ctx, func(st *state, _ jobs) error {
		st.Workers[w.InstanceID] = w
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	g.registered = []string{w.RunnerName}
	g.removeErr = &httpError{Status: http.StatusUnprocessableEntity}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := s.snapshot(ctx)
	if err != nil || view.Workers["11"] == nil || view.Workers["11"].RunnerID != 7 {
		t.Fatal("resolved runner ID was not durably recorded before failed DELETE")
	}
	if len(g.foundReferences) != 1 || g.foundReferences[0].GroupID != 99 || g.foundReferences[0].ID != 0 {
		t.Fatalf("ambiguous cleanup used current group instead of registration group: %+v", g.foundReferences)
	}
	g.removeErr = nil
	// The old name is no longer present in listing. The immutable ID remains
	// the cleanup target; retry should not ask FindRunner again.
	g.registered = nil
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	view, err = s.snapshot(ctx)
	if err != nil || view.Workers["11"] != nil || len(g.foundReferences) != 1 || len(g.removedReferences) != 2 ||
		g.removedReferences[0].ID != 7 || g.removedReferences[1] != g.removedReferences[0] {
		t.Fatalf("ambiguous cleanup did not retry the persisted ID: %+v", g.removedReferences)
	}
}

func TestLateAssignmentAfterRetirementCorrelatesWorker(t *testing.T) {
	ctx := context.Background()
	s, p, _, _ := fixture()
	needStatus(t, signedHook(t, s, "queued", 123, "team/private", true, "", true), 202)
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	p.obs.Instances = []Instance{{ID: "11", Name: "vm-11", Action: "NONE"}}
	s.cfg.Mode = "controller"
	workerRequest(t, s, "boot", "11", 1)
	claim := workerRequest(t, s, "claim", "11", 1)
	if claim.Action != "run" {
		t.Fatal("worker was not registered")
	}
	workerRequest(t, s, "exit", "11", 1)
	for i := 0; i < 2; i++ {
		if err := s.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if p.obs.Target != 0 {
		t.Fatal("worker has not retired")
	}
	s.cfg.Mode = "webhook"
	needStatus(t, signedHook(t, s, "in_progress", 123, "team/private", true, claim.RunnerName, true), 202)
	needStatus(t, signedHook(t, s, "completed", 123, "team/private", true, claim.RunnerName, true), 202)
	job, err := s.store.GetJob(ctx, 101)
	if err != nil {
		t.Fatal(err)
	}
	if job.InstanceID != "11" || job.Generation != 1 || job.RunnerID != 7 || job.Conclusion != "success" {
		t.Fatalf("late assignment lost real VM identity: %+v", job)
	}
}

func TestJobRefreshPreservesObservedAttempt(t *testing.T) {
	s, _, _, _ := fixture()
	ctx := context.Background()
	needStatus(t, signedHook(t, s, "queued", 123, "team/private", true, "", true), 202)
	job := contract.Job{ID: 101, InstallationID: 123, Repository: "team/private", RunID: 42, Attempt: 0, Status: "in_progress"}
	if err := s.observeJob(ctx, job, s.now(), "github API"); err != nil {
		t.Fatal(err)
	}
	observed, err := s.store.GetJob(ctx, 101)
	if err != nil || observed.Attempt != 1 {
		t.Fatalf("attempt lost: %+v, %v", observed, err)
	}
}

func TestCompletedObservationRecoversReportedRunningTime(t *testing.T) {
	s, _, _, _ := fixture()
	ctx := context.Background()
	queuedAt := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	startedAt := queuedAt.Add(30 * time.Second)
	completedAt := startedAt.Add(5 * time.Second)
	base := githubJob{ID: 101, RunID: 42, Attempt: 1, Status: "queued", CreatedAt: queuedAt}
	if err := s.observeJob(ctx, base.contract(123, "team/private"), queuedAt.Add(time.Second), "github webhook"); err != nil {
		t.Fatal(err)
	}
	base.Status, base.Conclusion, base.RunnerID, base.RunnerName = "completed", "success", 7, "runner"
	base.StartedAt, base.CompletedAt = startedAt, completedAt
	if err := s.observeJob(ctx, base.contract(123, "team/private"), completedAt.Add(time.Minute), "github webhook"); err != nil {
		t.Fatal(err)
	}
	if err := s.observeJob(ctx, base.contract(123, "team/private"), completedAt.Add(2*time.Minute), "github API"); err != nil {
		t.Fatal(err)
	}
	job, err := s.store.GetJob(ctx, 101)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "completed" || job.Conclusion != "success" {
		t.Fatalf("wrong conclusion: %+v", job)
	}
	if len(job.Events) != 3 {
		t.Fatalf("expected 3 authoritative stages: %+v", job.Events)
	}
	for i, want := range []struct {
		kind string
		at   time.Time
	}{{"queued", queuedAt}, {"running", startedAt}, {"finished", completedAt}} {
		got := job.Events[i]
		if got.Kind != want.kind || !got.At.Equal(want.at) || !strings.HasSuffix(got.Source, reportedTimeSuffix) {
			t.Errorf("event %d: got %+v want %+v", i, got, want)
		}
	}
}

func TestLateInProgressAddsEvidenceWithoutRevivingJob(t *testing.T) {
	s, p, _, _ := fixture()
	ctx := context.Background()
	queuedAt := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	startedAt, completedAt := queuedAt.Add(time.Minute), queuedAt.Add(2*time.Minute)
	base := githubJob{ID: 101, RunID: 42, Attempt: 1, Status: "queued"}
	if err := s.observeJob(ctx, base.contract(123, "team/private"), queuedAt, "github webhook"); err != nil {
		t.Fatal(err)
	}
	base.Status, base.Conclusion, base.CompletedAt = "completed", "success", completedAt
	if err := s.observeJob(ctx, base.contract(123, "team/private"), completedAt.Add(time.Second), "github webhook"); err != nil {
		t.Fatal(err)
	}
	// Completion without an observed start does not manufacture running evidence.
	job, err := s.store.GetJob(ctx, 101)
	if err != nil {
		t.Fatal(err)
	}
	if len(job.Events) != 2 {
		t.Fatalf("premature running evidence: %+v", job.Events)
	}
	base.Status, base.Conclusion, base.RunnerID, base.RunnerName, base.StartedAt = "in_progress", "", 7, "runner", startedAt
	for i := 0; i < 2; i++ {
		if err := s.observeJob(ctx, base.contract(123, "team/private"), completedAt.Add(time.Minute), "github webhook"); err != nil {
			t.Fatal(err)
		}
	}
	job, err = s.store.GetJob(ctx, 101)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "completed" || job.Conclusion != "success" || job.RunnerID != 7 || len(job.Events) != 3 || job.Events[1].Kind != "running" || !job.Events[1].At.Equal(startedAt) {
		t.Fatalf("wrong late observation: %+v", job)
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if p.obs.Target != 0 || len(p.resizes) != 0 {
		t.Fatal("late in-progress revived terminal demand")
	}
}
