package fleet

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/q32llc/spotci/internal/placement"
)

// LeaseState is the durable part of an individual-machine pool. Synthetic slot
// IDs identify capacity reservations only; the controller remains the authority
// for associating actual GitHub jobs with workers.
type LeaseState struct {
	Pool     placement.Pool
	Target   int
	NextSlot int64
	Ledger   placement.Ledger
}

// LeaseStore serializes updates and persists successful callbacks atomically.
// Each store belongs to a physical pool. No provider calls run in a callback.
type LeaseStore interface {
	Update(context.Context, func(*LeaseState) error) error
}

// LeasedPool adapts individual create/observe/retire operations to a managed
// pool target. It reuses the placement ledger for reservation identity and
// monotonic generations while leaving job scheduling to the controller.
type LeasedPool struct {
	store  LeaseStore
	driver placement.Provider
	pool   placement.Pool
	config placement.Config
}

func NewLeasedPool(store LeaseStore, driver placement.Provider, pool placement.Pool) (*LeasedPool, error) {
	if store == nil || driver == nil {
		return nil, errors.New("lease store and provider are required")
	}
	cfg := placement.Config{Pools: []placement.Pool{pool}, AggregateLimit: pool.Limit}
	if _, err := placement.New(cfg); err != nil {
		return nil, err
	}
	return &LeasedPool{store: store, driver: driver, pool: pool, config: cfg}, nil
}

func (p *LeasedPool) update(ctx context.Context, fn func(*LeaseState) error) error {
	return p.store.Update(ctx, func(s *LeaseState) error {
		if s.Ledger.Version == 0 {
			ledger, err := placement.New(p.config)
			if err != nil {
				return err
			}
			*s = LeaseState{Pool: p.pool, Ledger: ledger}
		}
		if s.Pool != p.pool {
			return errors.New("lease store belongs to a different physical pool")
		}
		return fn(s)
	})
}

func (p *LeasedPool) Resize(ctx context.Context, target int) error {
	if target < 0 || target > p.pool.Limit {
		return fmt.Errorf("capacity outside configured pool limit: %d", target)
	}
	if err := p.update(ctx, func(s *LeaseState) error {
		active := 0
		var pending []placement.Lease
		for _, lease := range s.Ledger.Leases {
			if lease.Phase == placement.Retiring {
				continue
			}
			active++
			if lease.Phase == placement.Provisioning {
				pending = append(pending, lease)
			}
		}
		remove := max(0, active-target)
		if remove > len(pending) {
			return errors.New("retire identified workers before reducing pool target")
		}
		sort.Slice(pending, func(i, j int) bool { return pending[i].Request.Generation > pending[j].Request.Generation })
		for _, lease := range pending[:remove] {
			if _, err := s.Ledger.Cancel(lease.Request.JobKey, time.Now()); err != nil {
				return err
			}
		}
		if target > s.Target && s.Target == 0 {
			delete(s.Ledger.Health, p.pool.ID)
		}
		s.Target = target
		return nil
	}); err != nil {
		return err
	}
	return p.advance(ctx)
}

func (p *LeasedPool) Delete(ctx context.Context, instance Instance) error {
	if instance.ID == "" || instance.Generation <= 0 {
		return errors.New("worker identity required for retirement")
	}
	if err := p.update(ctx, func(s *LeaseState) error {
		for _, lease := range s.Ledger.Leases {
			if lease.InstanceID != instance.ID || int64(lease.Request.Generation) != instance.Generation {
				continue
			}
			if lease.Phase == placement.Retiring {
				return nil
			}
			if s.Target <= 0 {
				return errors.New("worker retirement would decrement below zero")
			}
			if _, err := s.Ledger.Cancel(lease.Request.JobKey, time.Now()); err != nil {
				return err
			}
			s.Target--
			return nil
		}
		return nil // A replay of an already retired generation is harmless.
	}); err != nil {
		return err
	}
	return p.advance(ctx)
}

// reserve persists request identity before a provider sees Ensure. Retiring
// leases hold slots even if their desired capacity has been removed.
func (p *LeasedPool) reserve(s *LeaseState) error {
	for len(s.Ledger.Leases) < s.Target {
		if health, exists := s.Ledger.Health[p.pool.ID]; exists && !health.Available {
			break
		}
		if s.NextSlot == int64(^uint64(0)>>1) {
			return errors.New("lease slot sequence exhausted")
		}
		s.NextSlot++
		job := placement.Job{ID: s.NextSlot, Attempt: 1, Size: p.pool.Size}
		now := time.Now()
		if err := s.Ledger.Enqueue(p.config, job, now); err != nil {
			return err
		}
		decision, err := s.Ledger.Reserve(p.config, job.Key(), now)
		if err != nil {
			return err
		}
		if decision.Request == nil {
			delete(s.Ledger.Jobs, job.Key())
			return fmt.Errorf("unable to reserve worker slot: %s", decision.Reason)
		}
	}
	return nil
}

func (p *LeasedPool) advance(ctx context.Context) error {
	var leases []placement.Lease
	if err := p.update(ctx, func(s *LeaseState) error {
		if err := p.reserve(s); err != nil {
			return err
		}
		for _, lease := range s.Ledger.Leases {
			leases = append(leases, lease)
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(leases, func(i, j int) bool { return leases[i].Request.Generation < leases[j].Request.Generation })
	for _, lease := range leases {
		var obs placement.Observation
		var err error
		switch lease.Phase {
		case placement.Provisioning:
			obs, err = p.driver.Ensure(ctx, lease.Request)
		case placement.Retiring:
			obs, err = p.driver.Retire(ctx, lease.Request)
		default:
			obs, err = p.driver.Poll(ctx, lease.Request)
		}
		if err != nil {
			return err
		}
		if obs.Request != lease.Request {
			return errors.New("provider returned another lease identity")
		}
		if err = p.update(ctx, func(s *LeaseState) error {
			_, err := s.Ledger.Resolve(p.config, obs)
			if err != nil {
				return err
			}
			if _, exists := s.Ledger.Leases[lease.Request.ID]; !exists {
				// Synthetic records have no job history. Generations and slot IDs are
				// never reused, so late observations cannot recreate retired reservations.
				delete(s.Ledger.Jobs, lease.Request.JobKey)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (p *LeasedPool) Observe(ctx context.Context) (Observation, error) {
	if err := p.advance(ctx); err != nil {
		return Observation{}, err
	}
	var out Observation
	err := p.update(ctx, func(s *LeaseState) error {
		out.Target = s.Target
		for _, lease := range s.Ledger.Leases {
			action := ActionPending
			switch lease.Phase {
			case placement.Ready:
				action = ActionSettled
			case placement.Retiring:
				action = ActionRetiring
			}
			out.Instances = append(out.Instances, Instance{
				ID: lease.InstanceID, Name: lease.InstanceID, Generation: int64(lease.Request.Generation),
				URL: lease.NativeURL, Action: action, Location: p.pool.Location,
			})
		}
		if health, exists := s.Ledger.Health[p.pool.ID]; exists && !health.Available {
			for i := len(out.Instances); i < s.Target; i++ {
				out.Instances = append(out.Instances, Instance{Action: ActionPending, Location: p.pool.Location, CapacityExhausted: true})
			}
		}
		sort.Slice(out.Instances, func(i, j int) bool { return out.Instances[i].Generation < out.Instances[j].Generation })
		return nil
	})
	return out, err
}

var _ Provider = (*LeasedPool)(nil)
