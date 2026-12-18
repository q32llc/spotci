package platform

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

func getRead(t *testing.T, s *Server, path, identity string, status int, target any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("X-SpotCI-Identity", identity)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	needStatus(t, w, status)
	if target != nil {
		if err := json.Unmarshal(w.Body.Bytes(), target); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFleetQueueExplanationAndHistory(t *testing.T) {
	s, _, _, _ := fixture()
	s.cfg.Mode = "controller"
	s.cfg.Pool = "default"
	s.cfg.MCPSA = "mcp@example"
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	ctx := context.Background()
	create := func(id int64, status string) {
		t.Helper()
		err := s.observeJob(ctx, contract.Job{ID: id, RunID: 9, Attempt: 1, Repository: "team/private", InstallationID: 123, Status: status}, now.Add(-time.Minute), "test")
		if err != nil {
			t.Fatal(err)
		}
	}
	create(1, "completed")
	create(2, "in_progress")
	create(3, "queued")
	create(4, "queued")
	err := s.store.Update(ctx, func(st *state, j jobs) error {
		st.ObservedAt = now
		st.Worker = &worker{InstanceID: "11", RunnerName: "runner", Generation: 1, Assigned: 2, Phase: "registered", Seen: now}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var fleet contract.FleetSummary
	getRead(t, s, contract.FleetPath, s.cfg.APISA, 200, &fleet)
	if fleet.Queued != 2 || fleet.Running != 1 || fleet.OldestWaiting == nil || fleet.OldestWaiting.ID != 3 || len(fleet.Attention) != 1 || fleet.Attention[0].Reason != "pool_limit" {
		t.Fatalf("unexpected summary: %+v", fleet)
	}
	var exp contract.Explanation
	getRead(t, s, "/v1/jobs/3/explain", s.cfg.MCPSA, 200, &exp)
	if exp.Reason != fleet.Attention[0].Reason || exp.Job.ID != 3 || exp.Pool.ID != "default" || len(exp.Evidence) < 3 {
		t.Fatalf("unexpected explanation: %+v", exp)
	}
	var page contract.JobPage
	getRead(t, s, "/v1/jobs?repository=TEAM/private&run_id=9&attempt=1&status=queued&limit=1", s.cfg.APISA, 200, &page)
	if len(page.Jobs) != 1 || page.Jobs[0].ID != 4 || page.NextCursor == "" {
		t.Fatalf("unexpected first page: %+v", page)
	}
	cursor := page.NextCursor
	getRead(t, s, "/v1/jobs?repository=team/private&run_id=9&attempt=1&status=queued&limit=1&cursor="+cursor, s.cfg.APISA, 200, &page)
	if len(page.Jobs) != 1 || page.Jobs[0].ID != 3 {
		t.Fatalf("unexpected second page: %+v", page)
	}
	getRead(t, s, "/v1/jobs?status=completed&cursor="+cursor, s.cfg.APISA, 400, nil)
	var runner contract.Runner
	getRead(t, s, "/v1/runners/runner", s.cfg.MCPSA, 200, &runner)
	if runner.JobID != 2 || runner.Generation != 1 {
		t.Fatalf("unexpected runner: %+v", runner)
	}
	if err := s.store.Update(ctx, func(_ *state, j jobs) error {
		return j.PutWorker(worker{RunnerName: "archived", InstanceID: "10", Phase: "retire", Generation: 1, Seen: now})
	}); err != nil {
		t.Fatal(err)
	}
	var runners contract.RunnerPage
	getRead(t, s, "/v1/runners?limit=1", s.cfg.MCPSA, 200, &runners)
	if len(runners.Runners) != 1 || runners.Runners[0].ID != "runner" || runners.NextCursor == "" {
		t.Fatalf("unexpected first runner page: %+v", runners)
	}
	var archived contract.RunnerPage
	getRead(t, s, "/v1/runners?limit=1&cursor="+runners.NextCursor, s.cfg.MCPSA, 200, &archived)
	if len(archived.Runners) != 1 || archived.Runners[0].ID != "archived" || archived.Runners[0].Phase != "retired" || archived.NextCursor != "" {
		t.Fatalf("unexpected archived page: %+v", archived)
	}
	getRead(t, s, contract.FleetPath, s.cfg.WorkerSA, 403, nil)
	getRead(t, s, "/v1/jobs/3", "stranger", 403, nil)
	getRead(t, s, "/v1/jobs/3", s.cfg.MCPSA, 200, nil)
	create(2, "completed")
	getRead(t, s, "/v1/jobs/3/explain", s.cfg.MCPSA, 200, &exp)
	if exp.Reason == "pool_limit" {
		t.Fatalf("stale cap explanation: %+v", exp)
	}
	now = now.Add(3 * time.Minute)
	getRead(t, s, contract.FleetPath, s.cfg.APISA, 200, &fleet)
	if fleet.Health != "degraded" {
		t.Fatalf("stale reconciliation marked healthy: %+v", fleet)
	}
}

type failedReadStore struct{ Store }

func (failedReadStore) ListJobs(context.Context, jobFilter, int, int64) ([]contract.Job, error) {
	return nil, errors.New("storage offline")
}
func TestFleetFailureDoesNotRenderHealthyEmpty(t *testing.T) {
	s, _, _, _ := fixture()
	s.cfg.Mode = "controller"
	s.store = failedReadStore{s.store}
	getRead(t, s, contract.FleetPath, s.cfg.APISA, 503, nil)
}
