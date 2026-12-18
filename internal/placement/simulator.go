package placement

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Simulator deliberately varies native ID format, delayed capacity and loss
// delivery. It is deterministic and does not perform any cloud operations.
type Simulator struct {
	mu         sync.Mutex
	now        time.Time
	delay      time.Duration
	opaque     bool
	available  map[string]bool
	operations map[string]*simOperation
	next       int
}

type simOperation struct {
	request     Request
	observation Observation
	due         time.Time
	retiring    bool
}

func NewSimulator(now time.Time, delay time.Duration, opaque bool) *Simulator {
	return &Simulator{now: now.UTC(), delay: delay, opaque: opaque, available: map[string]bool{}, operations: map[string]*simOperation{}}
}

func (s *Simulator) Advance(delta time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if delta > 0 {
		s.now = s.now.Add(delta)
	}
}

func (s *Simulator) SetAvailable(pool string, available bool) PoolHealth {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.available[pool] = available
	reason := "simulated capacity available"
	if !available {
		reason = "simulated capacity exhausted"
	}
	return PoolHealth{Available: available, ObservedAt: s.now, Reason: reason}
}

func (s *Simulator) Ensure(ctx context.Context, request Request) (Observation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	if operation, exists := s.operations[request.ID]; exists {
		return s.observe(operation, request)
	}
	status := Pending
	if available, configured := s.available[request.Pool.ID]; configured && !available {
		status = Exhausted
	}
	observation := Observation{Request: request, Status: status, ObservedAt: s.now}
	operation := &simOperation{request: request, observation: observation, due: s.now.Add(s.delay)}
	s.operations[request.ID] = operation
	return s.observe(operation, request)
}

func (s *Simulator) observe(operation *simOperation, request Request) (Observation, error) {
	if operation.request != request {
		return Observation{}, errors.New("provider request identity mismatch")
	}
	if !s.now.Before(operation.due) {
		switch {
		case operation.retiring && operation.observation.Status != Gone && operation.observation.Status != Lost:
			operation.observation.Status = Gone
			operation.observation.ObservedAt = s.now
		case operation.observation.Status == Pending:
			s.next++
			native := fmt.Sprintf("%d", 100000+s.next)
			if s.opaque {
				native = fmt.Sprintf("zone:%s/worker-%08x@opaque", request.Pool.Location, s.next)
			}
			operation.observation.Status = Ready
			operation.observation.InstanceID = native
			operation.observation.NativeURL = "https://simulator.invalid/instance/" + native
			operation.observation.ObservedAt = s.now
		}
	}
	return operation.observation, nil
}

func (s *Simulator) Poll(ctx context.Context, request Request) (Observation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	operation, ok := s.operations[request.ID]
	if !ok {
		return Observation{}, errors.New("unknown provider operation")
	}
	return s.observe(operation, request)
}

func (s *Simulator) Retire(ctx context.Context, request Request) (Observation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	operation, ok := s.operations[request.ID]
	if !ok {
		// A canceled request that never reached Ensure is tombstoned, so a
		// late outbox delivery cannot provision it after retirement.
		observation := Observation{Request: request, Status: Gone, ObservedAt: s.now}
		s.operations[request.ID] = &simOperation{request: request, observation: observation, retiring: true, due: s.now}
		return observation, nil
	}
	observation, err := s.observe(operation, request)
	if err != nil {
		return Observation{}, err
	}
	if observation.Status == Gone || observation.Status == Lost || observation.Status == Exhausted {
		return observation, nil
	}
	if !operation.retiring {
		operation.retiring = true
		operation.due = s.now.Add(s.delay)
	}
	return s.observe(operation, request)
}

// Lose can be repeated to deliver the same authoritative loss notification.
func (s *Simulator) Lose(request Request) (Observation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	operation, ok := s.operations[request.ID]
	if !ok || operation.request != request {
		return Observation{}, errors.New("unknown provider operation")
	}
	if operation.observation.Status == Gone || operation.observation.Status == Exhausted {
		return operation.observation, nil
	}
	if operation.observation.Status != Lost {
		operation.observation.Status = Lost
		operation.observation.ObservedAt = s.now
	}
	return operation.observation, nil
}

// Allocations is useful to assert isolated simulator capacity on teardown.
func (s *Simulator) Allocations() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, operation := range s.operations {
		if operation.observation.Status == Pending || operation.observation.Status == Ready {
			count++
		}
	}
	return count
}
