// Package simulated implements individually allocated, numeric-ID Droplet
// semantics for the third-provider portability exercise. It never contacts
// DigitalOcean or launches billable infrastructure.
package simulated

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/q32llc/spotci/internal/placement"
)

type Driver struct {
	mu                 sync.Mutex
	machines           *placement.Simulator
	loseCreateResponse bool
}

func New(now time.Time, delay time.Duration, allowStandardPricing bool) (*Driver, error) {
	if !allowStandardPricing {
		return nil, errors.New("DigitalOcean simulation requires explicit standard-priced capacity selection")
	}
	return &Driver{machines: placement.NewSimulator(now, delay, false)}, nil
}
func (d *Driver) LoseNextCreateResponse() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loseCreateResponse = true
}
func (d *Driver) Advance(delta time.Duration) { d.machines.Advance(delta) }
func (d *Driver) Allocations() int            { return d.machines.Allocations() }
func (d *Driver) Ensure(ctx context.Context, request placement.Request) (placement.Observation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if request.Pool.Provider != "digitalocean-simulated" {
		return placement.Observation{}, errors.New("incompatible simulated Droplet pool")
	}
	obs, err := d.machines.Ensure(ctx, request)
	if err == nil && d.loseCreateResponse {
		d.loseCreateResponse = false
		return placement.Observation{}, errors.New("Droplet create response lost")
	}
	return obs, err
}
func (d *Driver) Poll(ctx context.Context, request placement.Request) (placement.Observation, error) {
	return d.machines.Poll(ctx, request)
}
func (d *Driver) Retire(ctx context.Context, request placement.Request) (placement.Observation, error) {
	return d.machines.Retire(ctx, request)
}

var _ placement.Provider = (*Driver)(nil)
