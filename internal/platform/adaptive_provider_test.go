package platform

import (
	"context"
	"testing"
)

type sizeGroup struct {
	target    int
	instances []Instance
	deleted   string
}

func (p *sizeGroup) Observe(context.Context) (Observation, error) {
	return Observation{Target: p.target, Instances: append([]Instance(nil), p.instances...)}, nil
}
func (p *sizeGroup) Resize(_ context.Context, n int) error       { p.target = n; return nil }
func (p *sizeGroup) Delete(_ context.Context, in Instance) error { p.deleted = in.ID; return nil }

func TestSizeProviderPreservesGroupsAndCap(t *testing.T) {
	ctx := context.Background()
	small := &sizeGroup{target: 1, instances: []Instance{{ID: "a"}}}
	large := &sizeGroup{}
	p, err := NewAdaptiveProvider(func(location, pool string) (Provider, error) {
		if location != "region" {
			t.Fatalf("unexpected location %q", location)
		}
		return map[string]Provider{"pool-small": small, "pool-large": large}[pool], nil
	}, "region", map[string]string{"small": "pool-small", "large": "pool-large"}, "small", 2)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.ResizePlan(ctx, map[string]int{"small": 1, "large": 2}); err == nil {
		t.Fatal("aggregate cap bypass")
	}
	if err = p.ResizePlan(ctx, map[string]int{"small": 1, "large": 1}); err != nil {
		t.Fatal(err)
	}
	large.instances = []Instance{{ID: "b"}}
	ob, err := p.Observe(ctx)
	if err != nil || ob.Target != 2 || ob.TargetBySize["large"] != 1 || len(ob.Instances) != 2 {
		t.Fatalf("bad aggregate: %#v %v", ob, err)
	}
	for _, instance := range ob.Instances {
		if instance.ID == "b" {
			if err := p.Delete(ctx, instance); err != nil {
				t.Fatal(err)
			}
		}
	}
	if large.deleted != "b" || small.deleted != "" {
		t.Fatal("wrong size group deleted")
	}
	if err = p.ResizePlan(ctx, map[string]int{"small": 0, "large": 2}); err == nil {
		t.Fatal("expanded before the previous worker retired")
	}
	small.instances = nil
	if err = p.ResizePlan(ctx, map[string]int{"small": 0, "large": 2}); err != nil {
		t.Fatal(err)
	}
	if large.target != 2 || small.target != 0 {
		t.Fatal("size group targets not applied")
	}
}
