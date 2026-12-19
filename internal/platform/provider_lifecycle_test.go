package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/fleet"
	"github.com/q32llc/spotci/internal/identity"
	"github.com/q32llc/spotci/internal/placement"
	"github.com/q32llc/spotci/internal/providers/digitalocean/simulated"
	"github.com/q32llc/spotci/internal/providertest"
)

// delayedFleet models a provider that accepts an absolute resize but loses the
// response. Inventory arrives later and termination remains visible for a poll.
type delayedFleet struct {
	obs                Observation
	resizes, deletes   int
	loseResizeResponse bool
}

func (p *delayedFleet) Observe(context.Context) (Observation, error) { return p.obs, nil }
func (p *delayedFleet) Resize(_ context.Context, desired int) error {
	p.resizes++
	p.obs.Target = desired
	if p.loseResizeResponse {
		p.loseResizeResponse = false
		return errors.New("resize response lost")
	}
	return nil
}
func (p *delayedFleet) Delete(_ context.Context, instance Instance) error {
	p.deletes++
	p.obs.Target--
	p.obs.Instances = []Instance{instance}
	p.obs.Instances[0].Action = fleet.ActionRetiring
	return nil
}

func alternateControllers(t *testing.T, provider Provider) (*Server, *Server, *fakeGitHub) {
	return alternateControllersWithFactory(t, "sim-compute", func(location, pool string) (Provider, error) {
		if location != "region-a" || pool != "test" {
			t.Fatalf("unexpected pool %s/%s", location, pool)
		}
		return provider, nil
	}, func(r *http.Request, _ string) (identity.Claims, error) {
		return identity.Claims{Principal: r.Header.Get("X-SpotCI-Identity"), Account: "opaque-account", InstanceID: "opaque-7d9", InstanceName: "worker-alias"}, nil
	})
}

func alternateControllersWithFactory(t *testing.T, workerProvider string, factory fleet.PoolFactory, verifier identity.Verifier) (*Server, *Server, *fakeGitHub) {
	t.Helper()
	cfg := Config{Mode: "webhook", RuntimeProvider: "sim-runtime", WorkerProvider: workerProvider,
		Project: "opaque-account", Region: "region-a", Pool: "test", Org: "team", Repository: "team/private",
		InstallationID: 123, ControllerURL: "https://controller.example", TaskSA: "tasks",
		WorkerSA: "worker", APISA: "api", MaxCapacity: 2}
	cfg.WebhookSecretFile = filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(cfg.WebhookSecretFile, []byte("test-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	github := &fakeGitHub{jobs: map[int64]contract.Job{}}
	deps := Dependencies{
		Store:       NewMemoryStore(),
		Dispatcher:  &fakeDispatcher{},
		GitHub:      github,
		PoolFactory: factory,
		Identity:    verifier,
	}
	webhook, err := NewServerWithDependencies(cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Mode = "controller"
	controller, err := NewServerWithDependencies(cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	webhook.now, controller.now = clock, clock
	return webhook, controller, github
}

func reconcileRoute(t *testing.T, s *Server, status int) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, contract.ReconcilePath, nil)
	r.Header.Set("X-SpotCI-Identity", s.cfg.TaskSA)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	needStatus(t, w, status)
}

func alternateWorker(t *testing.T, s *Server, kind string, generation int64, status int) contract.WorkerResponse {
	return providerWorker(t, s, kind, "opaque-7d9", "worker-alias", generation, status)
}

func providerWorker(t *testing.T, s *Server, kind, id, name string, generation int64, status int) contract.WorkerResponse {
	t.Helper()
	body, _ := json.Marshal(contract.WorkerEvent{Kind: kind, InstanceID: id, InstanceName: name, Generation: generation})
	r := httptest.NewRequest(http.MethodPost, contract.WorkerPath, bytes.NewReader(body))
	r.Header.Set("X-SpotCI-Identity", s.cfg.WorkerSA)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	needStatus(t, w, status)
	var result contract.WorkerResponse
	if status == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func TestProductionProviderLifecycle(t *testing.T) {
	provider := &delayedFleet{loseResizeResponse: true}
	webhook, controller, github := alternateControllers(t, provider)
	needStatus(t, signedHook(t, webhook, "queued", 123, "team/private", true, "", true), 202)
	reconcileRoute(t, controller, 503)
	reconcileRoute(t, controller, 204)
	if provider.resizes != 1 || provider.obs.Target != 1 {
		t.Fatalf("ambiguous response caused excess allocation: %+v", provider)
	}
	alternateWorker(t, controller, "boot", 7, 503)
	provider.obs.Instances = []Instance{{ID: "opaque-7d9", Name: "worker-alias", Generation: 7, Action: fleet.ActionSettled}}
	if response := alternateWorker(t, controller, "boot", 6, 200); response.Action != "retire" {
		t.Fatal("stale generation enrolled")
	}
	if response := alternateWorker(t, controller, "boot", 7, 200); response.Action != "wait" {
		t.Fatalf("boot %+v", response)
	}
	if response := alternateWorker(t, controller, "claim", 6, 200); response.Action != "retire" {
		t.Fatal("stale generation claimed")
	}
	claim := alternateWorker(t, controller, "claim", 7, 200)
	if claim.Action != "run" || claim.JIT == "" {
		t.Fatalf("claim %+v", claim)
	}
	needStatus(t, signedHook(t, webhook, "in_progress", 123, "team/private", true, claim.RunnerName, true), 202)
	needStatus(t, signedHook(t, webhook, "completed", 123, "team/private", true, claim.RunnerName, true), 202)
	// Repeated completion and loss observations must never revive demand.
	needStatus(t, signedHook(t, webhook, "completed", 123, "team/private", true, claim.RunnerName, true), 202)
	reconcileRoute(t, controller, 204)
	reconcileRoute(t, controller, 204)
	if provider.deletes != 1 || provider.obs.Target != 0 {
		t.Fatalf("retirement was not idempotent: %+v", provider)
	}
	provider.obs.Instances = nil
	reconcileRoute(t, controller, 204)
	reconcileRoute(t, controller, 204)
	job, err := controller.store.GetJob(context.Background(), 101)
	if err != nil || job.Status != "completed" || job.InstanceID != "opaque-7d9" || job.Generation != 7 || len(github.registered) != 1 || len(github.removed) != 1 {
		t.Fatalf("job=%+v registrations=%v removals=%v err=%v", job, github.registered, github.removed, err)
	}
}

func TestProductionProviderCancellationDuringCreate(t *testing.T) {
	provider := &delayedFleet{}
	webhook, controller, github := alternateControllers(t, provider)
	needStatus(t, signedHook(t, webhook, "queued", 123, "team/private", true, "", true), 202)
	reconcileRoute(t, controller, 204)
	needStatus(t, signedHook(t, webhook, "completed", 123, "team/private", true, "", true), 202)
	reconcileRoute(t, controller, 204)
	if provider.obs.Target != 0 {
		t.Fatal("canceled job retained desired capacity")
	}
	provider.obs.Instances = []Instance{{ID: "opaque-7d9", Name: "worker-alias", Generation: 7, Action: fleet.ActionSettled}}
	if response := alternateWorker(t, controller, "boot", 7, 200); response.Action != "retire" {
		t.Fatal("late canceled worker admitted")
	}
	if len(github.registered) != 0 {
		t.Fatal("late worker was registered")
	}
}

func TestFailedPlaceholderCancellation(t *testing.T) {
	for _, failed := range []bool{true, false} {
		t.Run(fmt.Sprintf("exhausted=%t", failed), func(t *testing.T) {
			provider := &delayedFleet{}
			webhook, controller, _ := alternateControllers(t, provider)
			needStatus(t, signedHook(t, webhook, "queued", 123, "team/private", true, "", true), 202)
			reconcileRoute(t, controller, 204)
			provider.obs.Instances = []Instance{{Action: fleet.ActionPending, CapacityExhausted: failed}}
			needStatus(t, signedHook(t, webhook, "completed", 123, "team/private", true, "", true), 202)
			reconcileRoute(t, controller, 204)
			expected := 1
			if failed {
				expected = 0
			}
			if provider.obs.Target != expected || provider.deletes != 0 {
				t.Fatalf("wrong action for unallocated capacity: %+v", provider)
			}
		})
	}
}

func TestDigitalOceanShapedProviderThroughProduction(t *testing.T) {
	ctx := context.Background()
	driver, err := simulated.New(time.Now(), time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	store := &providertest.LeaseStore{}
	var worker Instance
	factory := func(location, pool string) (Provider, error) {
		return fleet.NewLeasedPool(store, driver, placement.Pool{ID: pool, Location: location, Provider: "digitalocean-simulated", Size: "s-2vcpu-4gb", Limit: 2})
	}
	webhook, controller, github := alternateControllersWithFactory(t, "digitalocean-simulated", factory, func(r *http.Request, _ string) (identity.Claims, error) {
		return identity.Claims{Principal: r.Header.Get("X-SpotCI-Identity"), Account: "opaque-account", InstanceID: worker.ID, InstanceName: worker.Name}, nil
	})
	driver.LoseNextCreateResponse()
	needStatus(t, signedHook(t, webhook, "queued", 123, "team/private", true, "", true), 202)
	reconcileRoute(t, controller, 503)
	reconcileRoute(t, controller, 204)
	if driver.Allocations() != 1 {
		t.Fatal("ambiguous Droplet create exceeded target")
	}
	driver.Advance(2 * time.Second)
	ob, err := controller.provider.Observe(ctx)
	if err != nil || len(ob.Instances) != 1 || !ob.Instances[0].Settled() {
		t.Fatalf("Droplet inventory %v %v", ob, err)
	}
	worker = ob.Instances[0]
	if response := providerWorker(t, controller, "boot", worker.ID, worker.Name, worker.Generation+1, 200); response.Action != "retire" {
		t.Fatal("stale Droplet generation admitted")
	}
	if response := providerWorker(t, controller, "boot", worker.ID, worker.Name, worker.Generation, 200); response.Action != "wait" {
		t.Fatalf("boot %+v", response)
	}
	claim := providerWorker(t, controller, "claim", worker.ID, worker.Name, worker.Generation, 200)
	if claim.Action != "run" || claim.JIT == "" {
		t.Fatalf("claim %+v", claim)
	}
	needStatus(t, signedHook(t, webhook, "in_progress", 123, "team/private", true, claim.RunnerName, true), 202)
	needStatus(t, signedHook(t, webhook, "completed", 123, "team/private", true, claim.RunnerName, true), 202)
	reconcileRoute(t, controller, 204)
	driver.Advance(2 * time.Second)
	reconcileRoute(t, controller, 204)
	reconcileRoute(t, controller, 204)
	ob, err = controller.provider.Observe(ctx)
	if err != nil || ob.Target != 0 || len(ob.Instances) != 0 || driver.Allocations() != 0 || len(github.registered) != 1 || len(github.removed) != 1 {
		t.Fatalf("Droplet lifecycle failed: %+v %v", ob, err)
	}
}
