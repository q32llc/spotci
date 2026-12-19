package providertest

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/q32llc/spotci/internal/fleet"
)

// LeaseStore serializes and encodes every committed transaction, exercising
// the same persisted-record boundaries as external lease stores.
type LeaseStore struct {
	mu   sync.Mutex
	data []byte
}

func (s *LeaseStore) Update(ctx context.Context, fn func(*fleet.LeaseState) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	var next fleet.LeaseState
	if len(s.data) > 0 {
		if err := json.Unmarshal(s.data, &next); err != nil {
			return err
		}
	}
	if err := fn(&next); err != nil {
		return err
	}
	data, err := json.Marshal(next)
	if err == nil {
		s.data = data
	}
	return err
}
