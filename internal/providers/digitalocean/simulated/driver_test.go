package simulated

import (
	"context"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/fleet"
	"github.com/q32llc/spotci/internal/placement"
	"github.com/q32llc/spotci/internal/providertest"
)

func newPool(t *testing.T) (*Driver, *providertest.LeaseStore, placement.Pool, *fleet.LeasedPool) {
	t.Helper()
	d, err := New(time.Now(), time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	store := &providertest.LeaseStore{}
	pool := placement.Pool{ID: "droplets", Location: "nyc3", Provider: "digitalocean-simulated", Size: "s-2vcpu-4gb", Limit: 2}
	provider, err := fleet.NewLeasedPool(store, d, pool)
	if err != nil {
		t.Fatal(err)
	}
	return d, store, pool, provider
}
func TestPoolContract(t *testing.T) {
	d, _, _, provider := newPool(t)
	providertest.RunPoolContract(t, providertest.PoolFixture{Provider: provider, Advance: func() { d.Advance(2 * time.Second) }, Allocations: d.Allocations})
}
func TestLostCreateAndRestart(t *testing.T) {
	ctx := context.Background()
	if _, err := New(time.Now(), time.Second, false); err == nil {
		t.Fatal("standard pricing accepted without opt-in")
	}
	d, store, pool, provider := newPool(t)
	d.LoseNextCreateResponse()
	if err := provider.Resize(ctx, 1); err == nil {
		t.Fatal("lost response ignored")
	}
	if d.Allocations() != 1 {
		t.Fatal("ambiguous create did not commit fixture allocation")
	}
	restarted, err := fleet.NewLeasedPool(store, d, pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Resize(ctx, 1); err != nil {
		t.Fatal(err)
	}
	d.Advance(2 * time.Second)
	ob, err := restarted.Observe(ctx)
	if err != nil || ob.Target != 1 || len(ob.Instances) != 1 || !ob.Instances[0].Settled() || d.Allocations() != 1 {
		t.Fatalf("duplicate create on restart: %+v %v", ob, err)
	}
}
func TestCancelWhileCreating(t *testing.T) {
	ctx := context.Background()
	d, _, _, provider := newPool(t)
	if err := provider.Resize(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := provider.Resize(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := provider.Resize(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if d.Allocations() != 2 {
		t.Fatal("retiring reservation did not occupy cap")
	}
	d.Advance(2 * time.Second)
	if _, err := provider.Observe(ctx); err != nil {
		t.Fatal(err)
	}
	d.Advance(2 * time.Second)
	if _, err := provider.Observe(ctx); err != nil {
		t.Fatal(err)
	}
	d.Advance(2 * time.Second)
	ob, err := provider.Observe(ctx)
	if err != nil || ob.Target != 2 || len(ob.Instances) != 2 || d.Allocations() != 2 {
		t.Fatalf("late cancellation did not converge: %+v %v", ob, err)
	}
	for _, instance := range ob.Instances {
		if instance.Generation == 1 {
			t.Fatal("canceled generation resurrected")
		}
	}
}
