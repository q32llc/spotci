package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/executor"
)

type fixtureRoutedGitHub struct {
	*fakeGitHub
	containerNames []string
	deny           bool
}

func (g *fixtureRoutedGitHub) VerifyContainerRoute(_ context.Context, job contract.Job, route ContainerRoute, _ ContainerConfig) error {
	if g.deny || job.SHA != route.Approval.Variant {
		return errors.New("fixture route denied")
	}
	return nil
}
func (g *fixtureRoutedGitHub) RegisterContainer(_ context.Context, name string, _ contract.Job, _ ContainerRoute, _ ContainerConfig) (Registration, error) {
	g.containerNames = append(g.containerNames, name)
	return Registration{ID: int64(len(g.containerNames) + 100), Name: name, JIT: "fixture-only-jit"}, nil
}
func (g *fixtureRoutedGitHub) RegisterVMRoute(ctx context.Context, name, label string) (Registration, error) {
	return g.Register(ctx, name)
}
func containerFixture(t *testing.T) (*Server, *fakeProvider, *fixtureRoutedGitHub, ContainerRoute) {
	t.Helper()
	s, _, g, _ := fixture()
	s.cfg.Mode = "controller"
	s.cfg.RunnerGroupID = 7
	route := ContainerRoute{Approval: executor.Approval{Repository: s.cfg.Repository, Workflow: ".github/workflows/caller.yml", Job: "unit", Variant: strings.Repeat("a", 40), Image: "ghcr.io/example/runner@sha256:" + strings.Repeat("b", 64), Limits: executor.Resources{CPUMillis: 500, MemoryMiB: 256, PIDs: 64, WorkspaceMiB: 64}}, RoutePrefix: "spotci-container-unit", WorkflowRef: s.cfg.Repository + "/.github/workflows/shared.yml@" + strings.Repeat("c", 40)}
	s.cfg.Containers = ContainerConfig{Enabled: true, ServiceAccount: "container@example", RunnerGroupID: 8, MaxSlots: 2, Routes: []ContainerRoute{route}, ManagedPool: &ManagedContainerPool{Name: "shared", Region: "region", MachineType: "e2-standard-2", Host: ContainerHostConfig{Host: executor.Host{MaxSlots: 2, CPUMillis: 1000, MemoryMiB: 512, WorkspaceMiB: 128}, HourlyCostMicros: 10000}}}
	provider := &fakeProvider{}
	s.containerProvider = provider
	routed := &fixtureRoutedGitHub{fakeGitHub: g}
	s.github = routed
	return s, provider, routed, route
}
func TestContainerControllerManagedLifecycleAndIsolation(t *testing.T) {
	ctx := context.Background()
	s, provider, github, route := containerFixture(t)
	for i := int64(1); i <= 2; i++ {
		job := contract.Job{ID: i, InstallationID: s.cfg.InstallationID, Repository: s.cfg.Repository, RunID: 100 + i, Attempt: 1, Name: "unit", SHA: route.Approval.Variant, Status: "queued"}
		job.Labels = []string{"self-hosted", routeLabel(route, job)}
		if err := s.observeJob(ctx, job, s.now(), "github"); err != nil {
			t.Fatal(err)
		}
		github.jobs[job.ID] = job
	}
	if err := s.resolveExecutionChoices(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileContainerHost(ctx); err != nil || provider.obs.Target != 1 {
		t.Fatalf("host did not scale from zero: %v", err)
	}
	provider.obs.Instances = []Instance{{ID: "11", Name: "vm-11", Action: "NONE"}}
	host, ok := s.containerHost(ctx, "11", "vm-11")
	if !ok {
		t.Fatal("managed host identity rejected")
	}
	if _, ok := s.containerHost(ctx, "12", "vm-12"); ok {
		t.Fatal("unapproved metadata identity accepted")
	}
	first, err := s.containerEvent(ctx, host, contract.ContainerEvent{Kind: "poll"})
	if err != nil || first.Action != "run" {
		t.Fatalf("first assignment %+v %v", first, err)
	}
	second, err := s.containerEvent(ctx, host, contract.ContainerEvent{Kind: "poll", KnownSlots: []contract.ContainerIdentity{first.Assignment.Identity}})
	if err != nil || second.Action != "run" {
		t.Fatalf("second assignment %+v %v", second, err)
	}
	known := []contract.ContainerIdentity{first.Assignment.Identity, second.Assignment.Identity}
	third, err := s.containerEvent(ctx, host, contract.ContainerEvent{Kind: "poll", KnownSlots: known})
	if err != nil || third.Action != "wait" || third.JIT != "" {
		t.Fatal("duplicate registration or capacity cap bypass")
	}
	for i, response := range []contract.ContainerResponse{first, second} {
		runtime := fmt.Sprintf("runtime-%d", i+1)
		identity := response.Assignment.Identity
		if _, err = s.containerEvent(ctx, host, contract.ContainerEvent{Kind: "started", Identity: &identity, RuntimeID: runtime}); err != nil {
			t.Fatal(err)
		}
		job := github.jobs[int64(i+1)]
		job.Status = "in_progress"
		job.RunnerName = response.RunnerName
		job.RunnerID = int64(i + 101)
		if err = s.observeJob(ctx, job, s.now(), "github"); err != nil {
			t.Fatal(err)
		}
	}
	wrong := first.Assignment.Identity
	wrong.Generation++
	if response, _ := s.containerEvent(ctx, host, contract.ContainerEvent{Kind: "heartbeat", Identity: &wrong, RuntimeID: "runtime-1"}); response.Action != "stop" {
		t.Fatal("wrong generation was authorized")
	}
	for i, response := range []contract.ContainerResponse{first, second} {
		identity := response.Assignment.Identity
		runtime := fmt.Sprintf("runtime-%d", i+1)
		job := github.jobs[int64(i+1)]
		job.Status = "completed"
		job.Conclusion = "success"
		job.RunnerName = response.RunnerName
		job.RunnerID = int64(i + 101)
		if err = s.observeJob(ctx, job, s.now(), "github"); err != nil {
			t.Fatal(err)
		}
		metrics := contract.ContainerMetrics{DurationMillis: 2000, CPUTimeMillis: int64(i+1) * 100, PeakMemoryMiB: 100, Outcome: "success", MeasuredAt: s.now()}
		if _, err = s.containerEvent(ctx, host, contract.ContainerEvent{Kind: "complete", Identity: &identity, RuntimeID: runtime, Metrics: &metrics}); err != nil {
			t.Fatal(err)
		}
		if _, err = s.containerEvent(ctx, host, contract.ContainerEvent{Kind: "released", Identity: &identity, RuntimeID: runtime}); err != nil {
			t.Fatal(err)
		}
		stored, err := s.store.GetJob(ctx, job.ID)
		if err != nil || stored.Execution.CPUTimeMillis != metrics.CPUTimeMillis || stored.Execution.Mode != executor.Container {
			t.Fatal("metrics were attributed incorrectly")
		}
		if i == 0 {
			if err = s.reconcileContainerHost(ctx); err != nil || provider.obs.Target != 1 {
				t.Fatal("host retired while neighbor occupied")
			}
		}
	}
	if err = s.reconcileContainerHost(ctx); err != nil || provider.obs.Target != 0 || provider.deletes != 1 {
		t.Fatalf("idle host not retired: %v", err)
	}
	if len(github.containerNames) != 2 || len(github.removed) != 2 {
		t.Fatal("runner registration leaked")
	}
	view, _ := s.snapshot(ctx)
	if view.queued() != 0 {
		t.Fatal("completed container workload requeued")
	}
}

func TestVerifiedRestrictedGitHubGroupAndWorkflow(t *testing.T) {
	s, _, _, route := containerFixture(t)
	cfg := s.cfg
	var bad bool
	app := &GitHubApp{cfg: cfg, token: "fixture-token", expires: time.Now().Add(time.Hour)}
	app.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		var value any
		switch {
		case strings.HasSuffix(req.URL.Path, "/runner-groups/8"):
			workflows := []string{route.WorkflowRef}
			if bad {
				workflows = append(workflows, "unapproved@main")
			}
			value = map[string]any{"id": 8, "visibility": "selected", "allows_public_repositories": false, "restricted_to_workflows": true, "selected_workflows": workflows}
		case strings.HasSuffix(req.URL.Path, "/runner-groups/8/repositories"):
			value = map[string]any{"total_count": 1, "repositories": []map[string]any{{"full_name": cfg.Repository, "private": true}}}
		case strings.HasSuffix(req.URL.Path, "/actions/runs/101"):
			value = map[string]any{"id": 101, "run_attempt": 1, "head_sha": route.Approval.Variant, "path": route.Approval.Workflow + "@main", "event": "push", "head_repository": map[string]any{"full_name": cfg.Repository, "private": true}, "referenced_workflows": []map[string]any{{"path": route.WorkflowRef, "sha": strings.Repeat("c", 40)}}}
		default:
			t.Fatalf("unexpected request %s", req.URL.Path)
		}
		raw, _ := json.Marshal(value)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header)}, nil
	})}
	job := contract.Job{ID: 1, RunID: 101, Attempt: 1, Repository: cfg.Repository, SHA: route.Approval.Variant, Name: "unit"}
	job.Labels = []string{routeLabel(route, job)}
	if err := app.VerifyContainerRoute(context.Background(), job, route, cfg.Containers); err != nil {
		t.Fatal(err)
	}
	bad = true
	if err := app.VerifyContainerRoute(context.Background(), job, route, cfg.Containers); err == nil {
		t.Fatal("unapproved workflow group accepted")
	}
}
