package fleet

import "context"

type Instance struct {
	ID                string
	Generation        int64
	Name              string
	URL               string
	Action            string
	PoolName          string
	MachineType       string
	Location          string
	CapacityExhausted bool
}
type Observation struct {
	Target         int
	Instances      []Instance
	TargetBySize   map[string]int
	TargetByPool   map[string]int
	ExhaustedPools map[string]bool
}
type Provider interface {
	Observe(context.Context) (Observation, error)
	Resize(context.Context, int) error
	Delete(context.Context, Instance) error
}
type Dispatcher interface{ Dispatch(context.Context) error }

// PoolFactory creates a provider scoped to a physical runner pool.
type PoolFactory func(location, pool string) (Provider, error)

const (
	ActionSettled  = "settled"
	ActionPending  = "pending"
	ActionRetiring = "retiring"
)

// Settled reports whether an observation allows a worker to take work.
// NONE and empty are accepted for historical GCP and test observations.
func (i Instance) Settled() bool {
	return i.Action == ActionSettled || i.Action == "NONE" || i.Action == ""
}

func (i Instance) EffectiveGeneration() int64 {
	if i.Generation == 0 {
		return 1
	}
	return i.Generation
}
