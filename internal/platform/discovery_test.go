package platform

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type discoveryFixture struct {
	*fakeGitHub
	private       bool
	metadataCalls int
	pages         []int
	runs          map[string][]discoveredRun
	more          bool
	observations  map[int64][]contract.Job
	failures      map[int64]error
	beforeJobs    func()
}

func (g *discoveryFixture) PrivateRepository(context.Context) (bool, error) {
	g.metadataCalls++
	return g.private, nil
}
func (g *discoveryFixture) ActiveRuns(_ context.Context, status string, page int) ([]discoveredRun, bool, error) {
	g.pages = append(g.pages, page)
	return g.runs[status], g.more, nil
}
func (g *discoveryFixture) RunJobs(_ context.Context, runID int64, _ int) ([]contract.Job, error) {
	if g.beforeJobs != nil {
		g.beforeJobs()
	}
	return g.observations[runID], g.failures[runID]
}

func discoveryJob(id int64, status string) contract.Job {
	return contract.Job{ID: id, RunID: 42, Attempt: 1, InstallationID: 123, Repository: "team/private", Labels: []string{"spotci", "self-hosted"}, Status: status}
}

func newDiscoveryFixture() (*Server, *fakeProvider, *discoveryFixture, *time.Time) {
	s, p, g, _ := fixture()
	now := s.now()
	s.now = func() time.Time { return now }
	reader := &discoveryFixture{fakeGitHub: g, private: true, runs: map[string][]discoveredRun{"queued": {{ID: 42, Attempt: 1}}}, observations: map[int64][]contract.Job{42: {discoveryJob(101, "queued")}}}
	s.github = reader
	return s, p, reader, &now
}

func TestDemandDiscoveryRecoversMissedWebhookAndResumesPaginationAfterRestart(t *testing.T) {
	s, p, g, now := newDiscoveryFixture()
	g.more = true
	ctx := context.Background()
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if p.obs.Target != 1 {
		t.Fatalf("discovered queued demand did not provision capacity: %d", p.obs.Target)
	}
	// A replacement controller uses the same durable store and a new API client.
	restarted := *s
	client := *g
	client.metadataCalls = 0
	client.pages = nil
	restarted.github = &client
	if err := restarted.discoverDemand(ctx); err != nil {
		t.Fatal(err)
	}
	if client.metadataCalls != 0 {
		t.Fatal("restart repeated an already reserved discovery scan")
	}
	*now = now.Add(discoveryInterval)
	if err := restarted.discoverDemand(ctx); err != nil {
		t.Fatal(err)
	}
	if len(client.pages) != 2 || client.pages[0] != 2 || client.pages[1] != 2 {
		t.Fatalf("durable pagination was not resumed: %v", client.pages)
	}
}

func TestDemandDiscoveryAdmissionAndTerminalRace(t *testing.T) {
	s, _, g, _ := newDiscoveryFixture()
	ctx := context.Background()
	terminal := discoveryJob(101, "completed")
	terminal.Conclusion = "success"
	g.beforeJobs = func() {
		if err := s.observeJob(ctx, terminal, s.now(), "github webhook"); err != nil {
			t.Fatal(err)
		}
	}
	external := discoveryJob(102, "in_progress")
	external.RunnerID, external.RunnerName = 90, "runner-external"
	wrongRepo := discoveryJob(103, "queued")
	wrongRepo.Repository = "team/other"
	wrongInstallation := discoveryJob(104, "queued")
	wrongInstallation.InstallationID = 222
	wrongLabel := discoveryJob(105, "queued")
	wrongLabel.Labels = []string{"spotci"}
	g.observations[42] = append(g.observations[42], external, wrongRepo, wrongInstallation, wrongLabel)
	// Even a coincidental runner name match cannot associate the wrong numeric ID.
	if err := s.store.Update(ctx, func(st *state, _ jobs) error {
		st.Workers["11"] = &worker{InstanceID: "11", Name: "vm-11", RunnerID: 91, RunnerName: "runner-external", Generation: 1, Phase: "registered"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.discoverDemand(ctx); err != nil {
		t.Fatal(err)
	}
	job, err := s.store.GetJob(ctx, 101)
	if err != nil || job.Status != "completed" || job.Conclusion != "success" {
		t.Fatalf("stale listing revived terminal job: %+v, %v", job, err)
	}
	job, err = s.store.GetJob(ctx, 102)
	if err != nil || job.InstanceID != "" || job.Generation != 0 {
		t.Fatalf("external runner assigned to managed worker: %+v, %v", job, err)
	}
	for _, id := range []int64{103, 104, 105} {
		if _, err := s.store.GetJob(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unadmitted job %d was persisted: %v", id, err)
		}
	}
}

func TestDemandDiscoveryPreservesPartialProgressAndBackoff(t *testing.T) {
	for _, status := range []int{403, 429} {
		s, _, g, now := newDiscoveryFixture()
		ctx := context.Background()
		known := discoveryJob(100, "queued")
		if err := s.observeJob(ctx, known, s.now(), "github webhook"); err != nil {
			t.Fatal(err)
		}
		g.runs["queued"] = append(g.runs["queued"], discoveredRun{ID: 43, Attempt: 1}, discoveredRun{ID: 44, Attempt: 1})
		remaining := discoveryJob(104, "queued")
		remaining.RunID = 44
		g.observations[44] = []contract.Job{remaining}
		g.failures = map[int64]error{43: &httpError{Status: status}}
		if err := s.discoverDemand(ctx); err != nil {
			t.Fatal(err)
		}
		for _, id := range []int64{100, 101} {
			if got, err := s.store.GetJob(ctx, id); err != nil || got.Status != "queued" {
				t.Fatalf("partial scan lost demand %d: %v %v", id, got.Status, err)
			}
		}
		*now = now.Add(discoveryInterval)
		if err := s.discoverDemand(ctx); err != nil {
			t.Fatal(err)
		}
		if g.metadataCalls != 1 {
			t.Fatalf("HTTP %d did not back off", status)
		}
		*now = now.Add(discoveryCooldown)
		g.failures = nil
		g.private = false
		g.pages = nil
		if err := s.discoverDemand(ctx); err != nil {
			t.Fatal(err)
		}
		if len(g.pages) != 0 {
			t.Fatal("unverified private repository was scanned")
		}
		*now = now.Add(discoveryInterval)
		g.private = true
		if err := s.discoverDemand(ctx); err != nil {
			t.Fatal(err)
		}
		if got, err := s.store.GetJob(ctx, 104); err != nil || got.Status != "queued" {
			t.Fatalf("partial page did not resume after cooldown: %v %v", got.Status, err)
		}
	}
}

func TestDemandDiscoveryGitHubListingIsScopedAndPaginated(t *testing.T) {
	cfg := Config{Repository: "team/private", InstallationID: 123}
	calls := 0
	app := &GitHubApp{cfg: cfg, token: "fixture", expires: time.Now().Add(time.Hour), http: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.Host != "api.github.com" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatalf("unexpected request %v", r.URL)
		}
		var body string
		switch r.URL.Path {
		case "/repos/team/private":
			body = `{"full_name":"Team/Private","private":true}`
		case "/repos/team/private/actions/runs":
			if r.URL.Query().Get("status") != "queued" || r.URL.Query().Get("page") != "2" || r.URL.Query().Get("per_page") != "5" {
				t.Fatalf("unbounded or incorrect run query %s", r.URL)
			}
			body = `{"total_count":12,"workflow_runs":[{"id":42,"run_attempt":1}]}`
		default:
			t.Fatalf("unexpected route %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	ctx := context.Background()
	if private, err := app.PrivateRepository(ctx); err != nil || !private {
		t.Fatalf("private metadata invalid: %v %v", private, err)
	}
	if runs, more, err := app.ActiveRuns(ctx, "queued", 2); err != nil || !more || len(runs) != 1 || runs[0].ID != 42 {
		t.Fatalf("run page invalid: %+v %v %v", runs, more, err)
	}
	if calls != 2 {
		t.Fatalf("unexpected request count %d", calls)
	}
}
