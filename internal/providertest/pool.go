// Package providertest provides common behavior tests for managed groups and
// individually allocated worker fleets. All fixtures run without credentials.
package providertest

import (
	"context"
	"testing"

	"github.com/q32llc/spotci/internal/fleet"
)

type PoolFixture struct {
	Provider    fleet.Provider
	Advance     func()
	Allocations func() int
}

// RunPoolContract applies the same target, identity, capacity and targeted
// retirement assertions to every compute driver.
func RunPoolContract(t *testing.T, f PoolFixture) {
	t.Helper()
	ctx := context.Background()
	if err := f.Provider.Resize(ctx, 3); err == nil {
		t.Fatal("hard capacity limit bypass")
	}
	if err := f.Provider.Resize(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if err := f.Provider.Resize(ctx, 2); err != nil {
		t.Fatal(err)
	}
	ob, err := f.Provider.Observe(ctx)
	if err != nil || ob.Target != 2 {
		t.Fatalf("target not visible: %+v %v", ob, err)
	}
	f.Advance()
	ob, err = f.Provider.Observe(ctx)
	if err != nil || ob.Target != 2 || len(ob.Instances) != 2 {
		t.Fatalf("inventory not converged: %+v %v", ob, err)
	}
	first, second := ob.Instances[0], ob.Instances[1]
	if first.ID == "" || second.ID == "" || first.ID == second.ID || !first.Settled() || !second.Settled() {
		t.Fatalf("invalid worker identities: %+v", ob)
	}
	if f.Allocations() != 2 {
		t.Fatal("duplicate capacity on resize replay")
	}
	if err := f.Provider.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := f.Provider.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	f.Advance()
	ob, err = f.Provider.Observe(ctx)
	if err != nil || ob.Target != 1 || len(ob.Instances) != 1 || ob.Instances[0].ID != second.ID {
		t.Fatalf("targeted retirement did not preserve neighbor: %+v %v", ob, err)
	}
	if err := f.Provider.Delete(ctx, second); err != nil {
		t.Fatal(err)
	}
	f.Advance()
	ob, err = f.Provider.Observe(ctx)
	if err != nil || ob.Target != 0 || len(ob.Instances) != 0 || f.Allocations() != 0 {
		t.Fatalf("pool did not return to zero: %+v %v", ob, err)
	}
}
