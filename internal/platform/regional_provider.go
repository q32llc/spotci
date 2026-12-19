package platform

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/q32llc/spotci/internal/fleet"

	"github.com/q32llc/spotci/internal/placement"
)

// RegionalProvider reuses the bounded shape-group provider with physical group
// IDs as its keys. The scheduler sees region and machine shape as independent
// placement properties. All groups share the installation capacity ceiling.
type RegionalProvider struct {
	aggregate *SizeProvider
	config    placement.Config
	pools     map[string]placement.Pool
}

func NewRegionalProvider(factory fleet.PoolFactory, cfg Config) (*RegionalProvider, error) {
	if factory == nil {
		return nil, errors.New("pool factory is required")
	}
	config := cfg.placementConfig()
	groups := map[string]Provider{}
	names := map[string]string{}
	for _, pool := range config.Pools {
		provider, err := factory(pool.Location, pool.ID)
		if err != nil {
			return nil, fmt.Errorf("construct pool %q: %w", pool.ID, err)
		}
		groups[pool.ID] = provider
		names[pool.ID] = pool.ID
	}
	return newRegionalProvider(groups, names, cfg.SizePools[cfg.DefaultSize], config)
}

func newRegionalProvider(groups map[string]Provider, names map[string]string, defaultPool string, config placement.Config) (*RegionalProvider, error) {
	if _, err := placement.New(config); err != nil {
		return nil, err
	}
	aggregate, err := newSizeProvider(groups, names, defaultPool, config.AggregateLimit)
	if err != nil {
		return nil, err
	}
	aggregate.allowFailedPlaceholders = true
	pools := map[string]placement.Pool{}
	for _, pool := range config.Pools {
		if groups[pool.ID] == nil {
			return nil, errors.New("placement pool has no provider")
		}
		pools[pool.ID] = pool
	}
	return &RegionalProvider{aggregate: aggregate, config: config, pools: pools}, nil
}

func (p *RegionalProvider) Observe(ctx context.Context) (Observation, error) {
	out, err := p.aggregate.Observe(ctx)
	if err != nil {
		return Observation{}, err
	}
	out.TargetByPool = out.TargetBySize
	out.TargetBySize = map[string]int{}
	out.ExhaustedPools = map[string]bool{}
	for name, n := range out.TargetByPool {
		pool, ok := p.pools[name]
		if !ok {
			return Observation{}, errors.New("unrecognized regional group")
		}
		out.TargetBySize[pool.Size] += n
	}
	for i := range out.Instances {
		instance := &out.Instances[i]
		pool, ok := p.pools[instance.PoolName]
		if !ok {
			return Observation{}, errors.New("unrecognized regional instance")
		}
		instance.MachineType, instance.Location = pool.Size, pool.Location
		if instance.CapacityExhausted {
			out.ExhaustedPools[pool.ID] = true
		}
	}
	return out, nil
}

func (p *RegionalProvider) ResizePools(ctx context.Context, targets map[string]int) error {
	locationCounts := map[string]int{}
	for id, target := range targets {
		pool, ok := p.pools[id]
		if !ok || target < 0 || target > pool.Limit {
			return fmt.Errorf("invalid target for pool %q", id)
		}
		locationCounts[pool.Location] += target
	}
	for loc, count := range locationCounts {
		if limit := p.config.LocationLimits[loc]; limit > 0 && count > limit {
			return errors.New("regional capacity outside configured limit")
		}
	}
	return p.aggregate.ResizePlan(ctx, targets)
}
func (p *RegionalProvider) ResizePlan(ctx context.Context, targets map[string]int) error {
	return p.ResizePools(ctx, targets)
}

func (p *RegionalProvider) Resize(ctx context.Context, n int) error {
	if n != 0 {
		return errors.New("regional allocation requires an explicit pool plan")
	}
	return p.ResizePools(ctx, map[string]int{})
}
func (p *RegionalProvider) Delete(ctx context.Context, instance Instance) error {
	pool, ok := p.pools[instance.PoolName]
	if !ok || instance.Location != pool.Location || instance.MachineType != pool.Size {
		return errors.New("worker does not belong to a configured regional pool")
	}
	instance.MachineType = instance.PoolName // aggregate's private key is a physical group ID
	return p.aggregate.Delete(ctx, instance)
}

func (c Config) placementConfig() placement.Config {
	hard := c.MaxCapacity
	if hard < 1 {
		hard = 2
	}
	result := placement.Config{AggregateLimit: hard, LocationLimits: map[string]int{}}
	add := func(region string, pools map[string]string, limit int) {
		if limit == 0 {
			limit = hard
		}
		result.LocationLimits[region] = limit
		sizes := make([]string, 0, len(pools))
		for size := range pools {
			sizes = append(sizes, size)
		}
		sort.Strings(sizes)
		for _, size := range sizes {
			result.Pools = append(result.Pools, placement.Pool{ID: pools[size], Location: region, Provider: c.workerProvider(), Size: size, Limit: hard})
		}
	}
	add(c.Region, c.SizePools, c.PrimaryRegionLimit)
	if c.SecondaryRegion != "" {
		add(c.SecondaryRegion, c.SecondarySizePools, c.SecondaryRegionLimit)
	}
	return result
}
func (c Config) regionalEnabled() bool { return c.SecondaryRegion != "" }
func (c Config) regionalPool(id string) (placement.Pool, bool) {
	for _, pool := range c.placementConfig().Pools {
		if pool.ID == id {
			return pool, true
		}
	}
	return placement.Pool{}, false
}
func validateRegionalConfig(c Config) error {
	if !c.regionalEnabled() {
		if len(c.SecondarySizePools) > 0 || c.SecondaryRegionLimit != 0 || c.PrimaryRegionLimit != 0 {
			return errors.New("regional settings require an enabled second region")
		}
		return nil
	}
	if c.SecondaryRegion == c.Region || len(c.SizePools) == 0 || len(c.SecondarySizePools) != len(c.SizePools) {
		return errors.New("secondary region requires a distinct location and matching configured machine sizes")
	}
	for size := range c.SizePools {
		if c.SecondarySizePools[size] == "" {
			return errors.New("secondary region must support every configured worker size")
		}
	}
	_, err := placement.New(c.placementConfig())
	return err
}
