package platform

import (
	"context"
	"errors"
	"testing"

	"github.com/q32llc/spotci/internal/contract"
)

type refreshFixture struct {
	*discoveryFixture
	calls   []int64
	errors  map[int64]error
	failAll error
}

func (g *refreshFixture) Job(ctx context.Context, id int64) (contract.Job, error) {
	g.calls = append(g.calls, id)
	if g.failAll != nil {
		return contract.Job{}, g.failAll
	}
	if err := g.errors[id]; err != nil {
		return contract.Job{}, err
	}
	return g.fakeGitHub.Job(ctx, id)
}

func TestKnownJobRefreshBoundedPriorityAndFairRestart(t *testing.T) {
	s, _, discovery, _ := newDiscoveryFixture()
	g := &refreshFixture{discoveryFixture: discovery, errors: map[int64]error{1: errors.New("transient job failure")}}
	s.github = g
	ctx := context.Background()
	for id := int64(1); id <= 45; id++ {
		job := discoveryJob(id, "queued")
		if id < 15 {
			job.InstanceID = "assigned"
		}
		if id == 15 {
			job.RunnerName = "name-only"
		}
		g.jobs[id] = job
		if err := s.observeJob(ctx, job, s.now(), "github webhook"); err != nil {
			t.Fatal(err)
		}
	}
	v, err := s.snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.refreshKnownJobs(ctx, v); err != nil {
		t.Fatal(err)
	}
	if len(g.calls) != knownJobRefreshLimit || g.calls[0] != 1 || g.calls[2] != 16 {
		t.Fatalf("wrong priority/budget: %v", g.calls)
	}
	seen := map[int64]bool{}
	for _, id := range g.calls {
		seen[id] = true
	}
	// Recreate the controller and reader, and verify both cursor classes
	// resume from the last attempted ID instead of repeating the initial page.
	restarted := *s
	restartedReader := *g
	restartedReader.calls = nil
	restarted.github = &restartedReader
	for i := 0; i < 4; i++ {
		if err := restarted.refreshKnownJobs(ctx, v); err != nil {
			t.Fatal(err)
		}
		for _, id := range restartedReader.calls {
			seen[id] = true
		}
		if i == 0 && restartedReader.calls[0] != 15 {
			t.Fatalf("priority cursor did not resume: %v", restartedReader.calls)
		}
		restartedReader.calls = nil
	}
	if len(seen) != 45 {
		t.Fatalf("backlog starvation: saw %d of 45 jobs", len(seen))
	}
	job, err := s.store.GetJob(ctx, 1)
	if err != nil || job.Status != "queued" {
		t.Fatalf("transient failure removed demand: %v %v", job.Status, err)
	}
}

func TestKnownJobRefreshAndDiscoveryShareCooldown(t *testing.T) {
	s, _, discovery, now := newDiscoveryFixture()
	g := &refreshFixture{discoveryFixture: discovery, failAll: &httpError{Status: 429}}
	s.github = g
	ctx := context.Background()
	for _, id := range []int64{101, 102} {
		if err := s.observeJob(ctx, discoveryJob(id, "queued"), s.now(), "github webhook"); err != nil {
			t.Fatal(err)
		}
	}
	v, err := s.snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.refreshKnownJobs(ctx, v); err != nil {
		t.Fatal(err)
	}
	if len(g.calls) != 1 {
		t.Fatalf("rate limit failed to stop refresh: %v", g.calls)
	}
	if err := s.discoverDemand(ctx); err != nil {
		t.Fatal(err)
	}
	if discovery.metadataCalls != 0 {
		t.Fatal("discovery ignored job-refresh cooldown")
	}
	if err := s.refreshKnownJobs(ctx, v); err != nil {
		t.Fatal(err)
	}
	if len(g.calls) != 1 {
		t.Fatal("refresh ignored durable cooldown")
	}
	*now = now.Add(discoveryCooldown)
	g.failAll = nil
	discovery.failures = map[int64]error{42: &httpError{Status: 403}}
	if err := s.discoverDemand(ctx); err != nil {
		t.Fatal(err)
	}
	if discovery.metadataCalls != 1 {
		t.Fatal("discovery did not resume after cooldown")
	}
	if err := s.refreshKnownJobs(ctx, v); err != nil {
		t.Fatal(err)
	}
	if len(g.calls) != 1 {
		t.Fatal("refresh ignored discovery cooldown")
	}
}
