package platform

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/q32llc/spotci/internal/fleet"

	"golang.org/x/sync/errgroup"
)

// SizeProvider aggregates zero-idle, immutable machine-size groups under the
// same capacity ceiling. Workers already running keep their machine type.
type SizeProvider struct {
	groups                  map[string]Provider
	poolNames               map[string]string
	defaultSize             string
	hardLimit               int
	allowFailedPlaceholders bool
}

func newSizeProvider(groups map[string]Provider, poolNames map[string]string, defaultSize string, hardLimit int) (*SizeProvider, error) {
	if groups[defaultSize] == nil || hardLimit < 1 {
		return nil, errors.New("invalid adaptive pool configuration")
	}
	for size, p := range groups {
		if p == nil || poolNames[size] == "" {
			return nil, errors.New("invalid adaptive size group")
		}
	}
	return &SizeProvider{groups: groups, poolNames: poolNames, defaultSize: defaultSize, hardLimit: hardLimit}, nil
}

func NewAdaptiveProvider(factory fleet.PoolFactory, location string, pools map[string]string, defaultSize string, hardLimit int) (*SizeProvider, error) {
	if factory == nil {
		return nil, errors.New("pool factory is required")
	}
	groups := make(map[string]Provider, len(pools))
	for size, pool := range pools {
		provider, err := factory(location, pool)
		if err != nil {
			return nil, fmt.Errorf("construct pool %q: %w", pool, err)
		}
		groups[size] = provider
	}
	return newSizeProvider(groups, pools, defaultSize, hardLimit)
}

func (p *SizeProvider) shapes() []string {
	keys := make([]string, 0, len(p.groups))
	for key := range p.groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (p *SizeProvider) Observe(ctx context.Context) (Observation, error) {
	shapes := p.shapes()
	observed := make([]Observation, len(shapes))
	g, ctx := errgroup.WithContext(ctx)
	for i, size := range shapes {
		g.Go(func() error { ob, err := p.groups[size].Observe(ctx); observed[i] = ob; return err })
	}
	if err := g.Wait(); err != nil {
		return Observation{}, err
	}
	out := Observation{TargetBySize: map[string]int{}}
	for i, group := range observed {
		size := shapes[i]
		out.Target += group.Target
		out.TargetBySize[size] = group.Target
		for _, instance := range group.Instances {
			instance.PoolName = p.poolNames[size]
			instance.MachineType = size
			out.Instances = append(out.Instances, instance)
		}
	}
	return out, nil
}

// ResizePlan takes the complete desired target by shape. Reduce first so
// an increase cannot transiently exceed the installation-wide hard cap.
func (p *SizeProvider) ResizePlan(ctx context.Context, targets map[string]int) error {
	var total int
	for size, target := range targets {
		if p.groups[size] == nil || target < 0 || target > p.hardLimit {
			return fmt.Errorf("invalid target for size %q", size)
		}
		total += target
	}
	if total > p.hardLimit {
		return errors.New("aggregate capacity outside configured limit")
	}
	var reductions, increases []struct {
		size   string
		target int
	}
	for _, size := range p.shapes() {
		ob, err := p.groups[size].Observe(ctx)
		if err != nil {
			return err
		}
		target := targets[size]
		if target < ob.Target {
			for _, instance := range ob.Instances {
				if !p.allowFailedPlaceholders || instance.ID != "" || !instance.CapacityExhausted {
					return errors.New("cannot resize down a nonempty worker group; delete an identified idle worker first")
				}
			}
			reductions = append(reductions, struct {
				size   string
				target int
			}{size, target})
		} else if target > ob.Target {
			increases = append(increases, struct {
				size   string
				target int
			}{size, target})
		}
	}
	// Require confirmed capacity reductions before increasing another group.
	for _, change := range reductions {
		if err := p.groups[change.size].Resize(ctx, change.target); err != nil {
			return err
		}
	}
	if len(increases) > 0 {
		ob, err := p.Observe(ctx)
		if err != nil {
			return err
		}
		for group, target := range ob.TargetBySize {
			if target > targets[group] {
				return errors.New("worker target reduction still in progress")
			}
		}
		counts := map[string]int{}
		for _, instance := range ob.Instances {
			counts[instance.MachineType]++
		}
		for size, count := range counts {
			if count > targets[size] {
				return errors.New("worker retirement still in progress")
			}
		}
	}
	for _, change := range increases {
		if err := p.groups[change.size].Resize(ctx, change.target); err != nil {
			return err
		}
	}
	return nil
}

func (p *SizeProvider) Resize(ctx context.Context, n int) error {
	// Existing single-size callers keep working until they supply a shape plan.
	if n > 0 {
		ob, err := p.Observe(ctx)
		if err != nil {
			return err
		}
		for _, instance := range ob.Instances {
			if instance.MachineType != p.defaultSize {
				return errors.New("shape-specific capacity plan required")
			}
		}
	}
	return p.ResizePlan(ctx, map[string]int{p.defaultSize: n})
}

func (p *SizeProvider) Delete(ctx context.Context, instance Instance) error {
	for size, pool := range p.poolNames {
		if pool == instance.PoolName && size == instance.MachineType {
			return p.groups[size].Delete(ctx, instance)
		}
	}
	return errors.New("worker does not belong to a configured size group")
}
