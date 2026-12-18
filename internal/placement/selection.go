package placement

import (
	"errors"
	"strings"
)

// Choice is the provider-independent decision to reserve a physical pool.
// Occupancy includes all pending, ready, running, retiring and speculative
// allocations. Callers must persist the chosen pool before requesting capacity.
type Choice struct {
	Rule   string
	Reason string
	Pool   *Pool
}

func Select(config Config, job Job, occupancy map[string]int, health map[string]PoolHealth) (Choice, error) {
	if err := config.validate(); err != nil {
		return Choice{}, err
	}
	total := 0
	byLocation := map[string]int{}
	for pool, count := range occupancy {
		if physical, ok := config.pool(pool); !ok || count < 0 {
			return Choice{}, errors.New("invalid placement occupancy")
		} else {
			byLocation[physical.Location] += count
		}
		total += count
	}
	if total >= config.AggregateLimit {
		return Choice{Rule: "aggregate_limit", Reason: "Aggregate worker capacity is occupied"}, nil
	}
	pools := orderedPools(config, job)
	blocked := []string{}
	for i, pool := range pools {
		if status, exists := health[pool.ID]; exists && !status.Available {
			blocked = append(blocked, pool.Location+" unavailable")
			continue
		}
		if occupancy[pool.ID] >= pool.Limit || (config.LocationLimits[pool.Location] > 0 && byLocation[pool.Location] >= config.LocationLimits[pool.Location]) {
			blocked = append(blocked, pool.Location+" at capacity")
			continue
		}
		rule, reason := "preferred_location", "Selected the first permitted location with available capacity"
		if status, exists := health[pool.ID]; exists && status.Recovered && i == 0 {
			rule, reason = "preferred_location_recovered", "Preferred location recovered from capacity exhaustion"
		}
		if i > 0 {
			rule, reason = "regional_failover", strings.Join(blocked, "; ")
		}
		return Choice{Rule: rule, Reason: reason, Pool: &pool}, nil
	}
	reason := "No capacity in permitted locations"
	if len(blocked) > 0 {
		reason = strings.Join(blocked, "; ")
	}
	return Choice{Rule: "allowed_locations_unavailable", Reason: reason}, nil
}
