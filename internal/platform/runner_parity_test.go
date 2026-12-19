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
	"github.com/q32llc/spotci/internal/executor"
	"github.com/q32llc/spotci/internal/fleet"
)

func TestRunnerParityVMAndLogicalSlots(t *testing.T) {
	now := time.Now()
	cfg := Config{RunnerGroupID: 42, Containers: ContainerConfig{Enabled: true, RunnerGroupID: 43}}
	identity := executor.Identity{HostID: "host", JobKey: "job", Generation: 4}
	st := state{
		Workers: map[string]*worker{
			"instance": {InstanceID: "instance", Name: "native", RunnerName: "vm", RunnerID: 10, Generation: 2, Phase: "registered"},
			"boot":     {InstanceID: "boot", Name: "boot", Generation: 1, Phase: "boot"},
			"retire":   {InstanceID: "retire", Name: "retire", RunnerName: "retiring", RunnerID: 11, Generation: 1, Phase: "retire"},
		},
		ContainerRegistrations: map[string]containerRegistration{
			identity.Key(): {Identity: identity, RunnerID: 20, RunnerName: "slot", Registered: true},
		},
		Requests: map[int64]time.Time{4: now},
	}
	vm := &Observation{Target: 3, Instances: []Instance{
		{ID: "instance", Name: "native", Generation: 2},
		{ID: "boot", Name: "boot", Action: fleet.ActionPending},
		{ID: "unclaimed", Name: "unclaimed", Action: fleet.ActionPending},
	}}
	hosts := &Observation{Target: 1, Instances: []Instance{{ID: "host"}}}
	busy := true
	idle := false
	groups := map[int64][]githubRunner{
		42: {{ID: 10, Name: "vm", Status: "online", Busy: &busy}},
		43: {{ID: 20, Name: "slot", Status: "offline", Busy: &idle}},
	}
	p, complete := compareRunnerParity(cfg, st, vm, hosts, groups, now)
	if !complete || p.IssueCount != 0 || *p.PhysicalWorkers != 3 || *p.ContainerHosts != 1 ||
		p.LogicalSlots != 1 || p.PendingRegistrations != 1 || p.RetiringRegistrations != 1 ||
		p.PendingVMRequests != 1 || *p.UnclaimedWorkers != 1 || *p.PendingPhysical != 2 ||
		*p.Groups[0].ExactMatches != 1 || *p.Groups[0].Busy != 1 || *p.Groups[1].Offline != 1 {
		t.Fatalf("unexpected observation: %+v, complete=%v", p, complete)
	}
}

func TestRunnerParityDrift(t *testing.T) {
	cfg := Config{RunnerGroupID: 42}
	st := state{Workers: map[string]*worker{
		"a": {InstanceID: "a", Name: "a", RunnerName: "expected", RunnerID: 101, Generation: 1, Phase: "registered"},
		"b": {InstanceID: "b", Name: "b", RunnerName: "missing", RunnerID: 102, Generation: 1, Phase: "registered"},
		"c": {InstanceID: "c", Name: "c", RunnerName: "expected", RunnerID: 101, Generation: 1, Phase: "registered"},
	}}
	vm := &Observation{Instances: []Instance{{ID: "a", Name: "a", Generation: 2}, {ID: "c", Name: "c"}}}
	groups := map[int64][]githubRunner{42: {
		{ID: 101, Name: "other"},
		{ID: 103, Name: "expected"},
		{ID: 104, Name: "expected"},
	}}
	p, complete := compareRunnerParity(cfg, st, vm, nil, groups, time.Now())
	kinds := map[string]int{}
	for _, issue := range p.Issues {
		kinds[issue.Kind]++
	}
	for _, kind := range []string{"worker_absent", "worker_identity_mismatch", "runner_identity_mismatch", "runner_missing", "duplicate_durable_registration", "duplicate_github_name", "untracked_github_runner"} {
		if kinds[kind] == 0 {
			t.Errorf("missing %s in %+v", kind, p.Issues)
		}
	}
	if !complete || *p.Groups[0].ExactMatches != 0 || p.Groups[0].Offline != nil || p.Groups[0].Busy != nil {
		t.Fatalf("unexpected observation %+v complete=%v", p, complete)
	}
}

func TestRunnerParityIncompleteSources(t *testing.T) {
	cfg := Config{RunnerGroupID: 42}
	st := state{Workers: map[string]*worker{
		"a": {InstanceID: "a", Name: "a", RunnerID: 1, RunnerName: "runner", Generation: 1, Phase: "registered"},
	}}
	groups := map[int64][]githubRunner{42: {{ID: 1, Name: "runner"}}}
	for _, tc := range []struct {
		name       string
		vm         *Observation
		wantStatus string
		wantIssue  string
	}{
		{"provider unavailable", nil, "unavailable", ""},
		{"unidentified placeholder", &Observation{Instances: []Instance{{Name: "a", Action: fleet.ActionPending}}}, "partial", ""},
		{"duplicate identity", &Observation{Instances: []Instance{{ID: "a", Name: "a"}, {ID: "a", Name: "different"}}}, "partial", "duplicate_provider_identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, complete := compareRunnerParity(cfg, st, tc.vm, nil, groups, time.Now())
			if complete || p.VMInventory != tc.wantStatus || *p.Groups[0].ExactMatches != 1 {
				t.Fatalf("unexpected observation %+v complete=%v", p, complete)
			}
			if tc.wantIssue == "" && p.IssueCount != 0 || tc.wantIssue != "" && (p.IssueCount != 1 || p.Issues[0].Kind != tc.wantIssue) {
				t.Fatalf("unexpected issues %+v", p.Issues)
			}
		})
	}
	p, complete := compareRunnerParity(cfg, st, &Observation{Instances: []Instance{{ID: "a", Name: "a"}}}, nil, nil, time.Now())
	if complete || p.IssueCount != 0 || p.Groups[0].Actual != nil {
		t.Fatalf("unavailable group falsely reported drift: %+v", p)
	}
	st.Workers["a"].RunnerGroupID = 99
	p, complete = compareRunnerParity(cfg, st, &Observation{Instances: []Instance{{ID: "a", Name: "a"}}}, nil, groups, time.Now())
	if complete || len(p.Groups) != 2 || p.Groups[1].Inventory != "outside_configured_scope" {
		t.Fatalf("historical group lost: %+v", p)
	}
}

type parityGitHub struct {
	*fakeGitHub
	runners []githubRunner
	err     error
	calls   int
}

func (g *parityGitHub) RunnerGroupRunners(_ context.Context, _ int64) ([]githubRunner, error) {
	g.calls++
	return g.runners, g.err
}

func TestRunnerParityScheduledAndLastCompletePreserved(t *testing.T) {
	s, provider, github, _ := fixture()
	reader := &parityGitHub{fakeGitHub: github}
	s.github = reader
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	reconcile := func() {
		t.Helper()
		if err := s.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	read := func() contract.RunnerParity {
		t.Helper()
		w := httptest.NewRecorder()
		s.fleetHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/doctor", nil))
		var out contract.FleetSummary
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.RunnerParity
	}

	reconcile()
	if p := read(); reader.calls != 1 || p.Status != "aligned" || p.LastComplete == nil {
		t.Fatalf("initial parity: %+v, calls=%d", p, reader.calls)
	}
	now = now.Add(time.Minute)
	reconcile()
	if reader.calls != 1 {
		t.Fatal("parity read repeated before interval")
	}
	now = now.Add(2 * time.Minute)
	reader.err = errors.New("inventory unavailable")
	reconcile()
	p := read()
	if reader.calls != 2 || p.Status != "partial" || p.LastComplete == nil || p.Current == nil ||
		p.Current.Groups[0].Actual != nil || *p.LastCompleteAgeSeconds != 180 {
		t.Fatalf("partial observation lost complete evidence: %+v", p)
	}
	now = now.Add(parityStaleAfter + time.Second)
	if p := read(); p.Status != "stale" || p.LastComplete == nil {
		t.Fatalf("stale status: %+v", p)
	}
	reader.err = &httpError{Status: http.StatusForbidden}
	reconcile()
	now = now.Add(parityInterval)
	reader.err = nil
	reconcile()
	if reader.calls != 3 || len(github.removedReferences) > 0 || provider.deletes > 0 {
		t.Fatalf("cooldown or read-only invariant violated: calls=%d removes=%v deletes=%d", reader.calls, github.removedReferences, provider.deletes)
	}
}

func TestRunnerGroupInventoryStatusAndBound(t *testing.T) {
	calls := 0
	app := cleanupApp(t, func(req *http.Request) (int, any) {
		calls++
		if req.Method != http.MethodGet || req.URL.Path != "/orgs/team/actions/runner-groups/42/runners" {
			t.Fatalf("unexpected inventory request: %s %s", req.Method, req.URL)
		}
		return http.StatusOK, map[string]any{"total_count": 2, "runners": []map[string]any{
			{"id": 1, "name": "offline", "status": "offline", "busy": false},
			{"id": 2, "name": "unknown"},
		}}
	})
	runners, err := app.RunnerGroupRunners(context.Background(), 42)
	if err != nil || calls != 1 || len(runners) != 2 || runners[0].Status != "offline" ||
		runners[0].Busy == nil || *runners[0].Busy || runners[1].Busy != nil {
		t.Fatalf("unexpected inventory: %v, %v", runners, err)
	}
	app = cleanupApp(t, func(req *http.Request) (int, any) {
		return http.StatusOK, map[string]any{"total_count": 1001, "runners": []map[string]any{}}
	})
	if runners, err := app.RunnerGroupRunners(context.Background(), 42); err == nil || runners != nil {
		t.Fatalf("partial oversized inventory accepted: %v, %v", runners, err)
	}
}
