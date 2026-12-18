package platform

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type regionalGitHub struct {
	*actionGitHub
	locations map[string]string
}

func (g *regionalGitHub) RegisterInLocation(ctx context.Context, name, location string) (Registration, error) {
	g.locations[name] = location
	return g.Register(ctx, name)
}
func regionalFixture(t *testing.T) (*Server, *fakeProvider, *fakeProvider, *regionalGitHub, *time.Time) {
	t.Helper()
	s, _, github, _, now := operationFixture()
	*now = time.Now().UTC()
	s.cfg.Region = "us-central1"
	s.cfg.SecondaryRegion = "us-east1"
	s.cfg.DefaultSize = "e2-standard-2"
	s.cfg.SizePools = map[string]string{s.cfg.DefaultSize: "default"}
	s.cfg.SecondarySizePools = map[string]string{s.cfg.DefaultSize: "secondary"}
	s.cfg.PrimaryRegionLimit, s.cfg.SecondaryRegionLimit = 1, 1
	s.cfg.MaxCapacity = 2
	first, second := &fakeProvider{}, &fakeProvider{}
	provider, err := newRegionalProvider(map[string]Provider{"default": first, "secondary": second}, map[string]string{"default": "default", "secondary": "secondary"}, "default", s.cfg.placementConfig())
	if err != nil {
		t.Fatal(err)
	}
	s.provider = provider
	g := &regionalGitHub{actionGitHub: github, locations: map[string]string{}}
	s.github = g
	if err := s.store.Update(context.Background(), func(st *state, _ jobs) error {
		st.Policy.Limit = 2
		st.Policy.ScaleExpiresAt = now.Add(time.Hour)
		st.ObservedAt = *now
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return s, first, second, g, now
}
func observeRegional(t *testing.T, s *Server, g *regionalGitHub, id int64, status, runner string, restricted bool) {
	t.Helper()
	job := contract.Job{ID: id, RunID: id, Attempt: 1, InstallationID: s.cfg.InstallationID, Repository: s.cfg.Repository, Name: "build", WorkflowID: 1, SHA: "revision", Status: status, RunnerName: runner}
	if status == "completed" {
		job.Conclusion = "success"
		job.Events = []contract.Event{{Kind: "finished", At: s.now()}}
	}
	if status == "in_progress" {
		job.Events = []contract.Event{{Kind: "running", At: s.now()}}
	}
	if status == "queued" {
		job.Events = []contract.Event{{Kind: "queued", At: s.now()}}
	}
	if restricted {
		job.Placement = &contract.JobPlacement{AllowedLocations: []string{"primary"}}
	}
	g.jobs[id] = job
	if err := s.observeJob(context.Background(), job, s.now(), "test"); err != nil {
		t.Fatal(err)
	}
}
func regionalJob(t *testing.T, s *Server, id int64) contract.Job {
	t.Helper()
	job, err := s.store.GetJob(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return job
}
func regionalBoot(t *testing.T, s *Server, p *fakeProvider, id string) string {
	t.Helper()
	name := "vm-" + id
	p.obs.Instances = []Instance{{ID: id, Name: name}}
	if _, err := s.Worker(context.Background(), contract.WorkerEvent{Kind: "boot", InstanceID: id, InstanceName: name, Generation: 1}); err != nil {
		t.Fatal(err)
	}
	result, err := s.Worker(context.Background(), contract.WorkerEvent{Kind: "claim", InstanceID: id, InstanceName: name, Generation: 1})
	if err != nil || result.Action != "run" {
		t.Fatalf("claim %+v %v", result, err)
	}
	return result.RunnerName
}
func regionalFinish(t *testing.T, s *Server, g *regionalGitHub, id int64, instance, runner string, restricted bool) {
	t.Helper()
	observeRegional(t, s, g, id, "completed", runner, restricted)
	if _, err := s.Worker(context.Background(), contract.WorkerEvent{Kind: "exit", InstanceID: instance, InstanceName: "vm-" + instance, Generation: 1}); err != nil {
		t.Fatal(err)
	}
	reconcileOK(t, s)
	reconcileOK(t, s)
}
func TestC6RealSchedulerRegionalCapAndRestrictions(t *testing.T) {
	s, first, second, g, _ := regionalFixture(t)
	observeRegional(t, s, g, 1, "queued", "", true)
	reconcileOK(t, s)
	if first.obs.Target != 1 || second.obs.Target != 0 {
		t.Fatal("primary reservation not observed")
	}
	runner1 := regionalBoot(t, s, first, "11")
	if g.locations[runner1] != s.cfg.Region {
		t.Fatal("runner was not region-bound")
	}
	observeRegional(t, s, g, 1, "in_progress", runner1, true)
	if p := regionalJob(t, s, 1).Placement; p.ActualLocation != s.cfg.Region {
		t.Fatalf("primary assignment %+v", p)
	}
	observeRegional(t, s, g, 2, "queued", "", false)
	observeRegional(t, s, g, 3, "queued", "", true)
	reconcileOK(t, s)
	if first.obs.Target != 1 || second.obs.Target != 1 {
		t.Fatal("alternate allocation exceeded or missed cap")
	}
	if p := regionalJob(t, s, 2).Placement; p.RequestedLocation != s.cfg.SecondaryRegion || p.Rule != "regional_failover" {
		t.Fatalf("secondary placement %+v", p)
	}
	runner2 := regionalBoot(t, s, second, "22")
	if g.locations[runner2] != s.cfg.SecondaryRegion {
		t.Fatal("alternate runner label not bound")
	}
	observeRegional(t, s, g, 2, "in_progress", runner2, false)
	if p := regionalJob(t, s, 2).Placement; p.ActualLocation != s.cfg.SecondaryRegion {
		t.Fatalf("secondary assignment %+v", p)
	}
	regionalFinish(t, s, g, 2, "22", runner2, false)
	reconcileOK(t, s)
	restricted := regionalJob(t, s, 3)
	if restricted.Status != "queued" || restricted.Placement.Rule != "allowed_locations_unavailable" || second.obs.Target != 0 {
		t.Fatalf("restricted job escaped primary %+v", restricted)
	}
	regionalFinish(t, s, g, 1, "11", runner1, true)
	reconcileOK(t, s)
	if first.obs.Target != 1 || second.obs.Target != 0 {
		t.Fatal("preferred capacity not restored")
	}
	runner3 := regionalBoot(t, s, first, "33")
	observeRegional(t, s, g, 3, "in_progress", runner3, true)
	if p := regionalJob(t, s, 3).Placement; p.ActualLocation != s.cfg.Region {
		t.Fatalf("restricted placement %+v", p)
	}
	regionalFinish(t, s, g, 3, "33", runner3, true)
	if first.obs.Target+second.obs.Target != 0 {
		t.Fatal("idle workers remained")
	}
	var pool contract.Pool
	getRead(t, s, "/v1/pools/default", s.cfg.APISA, 200, &pool)
	if len(pool.Locations) != 2 || pool.Locations[0].Location != s.cfg.Region || pool.Locations[1].Location != s.cfg.SecondaryRegion {
		t.Fatalf("regional API %+v", pool)
	}
}

func TestC6AuthoritativeExhaustionWaitsForConfirmedCancellation(t *testing.T) {
	s, first, second, g, now := regionalFixture(t)
	observeRegional(t, s, g, 1, "queued", "", false)
	reconcileOK(t, s)
	initial := regionalJob(t, s, 1).Placement.Generation
	first.obs.Instances = []Instance{{Name: "scheduled", Action: "CREATING"}}
	reconcileOK(t, s)
	if second.obs.Target != 0 {
		t.Fatal("ambiguous delay triggered failover")
	}
	first.obs.Instances[0].CapacityExhausted = true
	reconcileOK(t, s)
	if first.obs.Target != 0 || second.obs.Target != 0 {
		t.Fatal("alternate capacity issued before primary cancellation observed")
	}
	reconcileOK(t, s)
	value := regionalJob(t, s, 1)
	if second.obs.Target != 1 || value.Placement.Generation <= initial || value.Placement.Rule != "regional_failover" {
		t.Fatalf("failover not observed %+v", value)
	}
	*now = now.Add(3 * time.Minute)
	// A late primary boot after canceled capacity must not receive a JIT config.
	first.obs.Instances = []Instance{{ID: "late", Name: "vm-late"}}
	response, err := s.Worker(context.Background(), contract.WorkerEvent{Kind: "boot", InstanceID: "late", InstanceName: "vm-late", Generation: 1})
	if err != nil || response.Action != "retire" {
		t.Fatalf("late instance accepted: %+v %v", response, err)
	}
}

func TestC6GCPRecognizesCapacityErrorOnlyForUnprovisionedInstance(t *testing.T) {
	gcp := &GCP{project: "project", region: "us-central1", pool: "pool"}
	gcp.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.String() {
		case gcp.group():
			body = `{"targetSize":4}`
		case gcp.group() + "/listManagedInstances":
			body = `{"managedInstances":[{"name":"delayed","currentAction":"CREATING"},{"name":"exhausted","currentAction":"CREATING","lastAttempt":{"errors":{"errors":[{"code":"ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"}]}}},{"name":"running","id":"123","currentAction":"NONE","lastAttempt":{"errors":{"errors":[{"code":"ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"}]}}},{"name":"quota","currentAction":"CREATING","lastAttempt":{"errors":{"errors":[{"code":"QUOTA_EXCEEDED"}]}}}]}`
		default:
			t.Fatalf("unexpected provider request %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	ob, err := gcp.Observe(context.Background())
	if err != nil || len(ob.Instances) != 4 || ob.Instances[0].CapacityExhausted || !ob.Instances[1].CapacityExhausted || ob.Instances[2].CapacityExhausted || ob.Instances[3].CapacityExhausted {
		t.Fatalf("capacity classification %+v %v", ob, err)
	}
	raw, _ := json.Marshal(ob)
	if !strings.Contains(string(raw), "us-central1") {
		t.Fatal("location missing from provider observations")
	}
}

type delayedRegionalGroup struct{ sizeGroup }

func (p *delayedRegionalGroup) Resize(_ context.Context, _ int) error { return nil }

func TestC6RegionalProviderRejectsUnconfirmedCapacityReduction(t *testing.T) {
	ctx := context.Background()
	first := &delayedRegionalGroup{sizeGroup: sizeGroup{target: 1}}
	second := &sizeGroup{}
	cfg := Config{Region: "primary-region", SecondaryRegion: "secondary-region", DefaultSize: "e2-standard-2", SizePools: map[string]string{"e2-standard-2": "one"}, SecondarySizePools: map[string]string{"e2-standard-2": "two"}, MaxCapacity: 1}
	provider, err := newRegionalProvider(map[string]Provider{"one": first, "two": second}, map[string]string{"one": "one", "two": "two"}, "one", cfg.placementConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err = provider.ResizePools(ctx, map[string]int{"one": 0, "two": 1}); err == nil || second.target != 0 {
		t.Fatal("alternate capacity increased before the old target was confirmed reduced")
	}
	first.target = 0
	if err = provider.ResizePools(ctx, map[string]int{"one": 0, "two": 1}); err != nil || second.target != 1 {
		t.Fatalf("confirmed reduction did not allow relocation: %v", err)
	}
}
