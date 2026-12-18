package placement

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func configFor(provider string) Config {
	return Config{AggregateLimit: 2, Pools: []Pool{{ID: "primary", Location: "west", Provider: provider, Size: "general", Limit: 1}, {ID: "secondary", Location: "east", Provider: provider, Size: "general", Limit: 2}, {ID: "large-secondary", Location: "east", Provider: provider, Size: "large", Limit: 1}}}
}
func enqueue(t *testing.T, l *Ledger, c Config, j Job, now time.Time) {
	t.Helper()
	if err := l.Enqueue(c, j, now); err != nil {
		t.Fatal(err)
	}
}
func reserve(t *testing.T, l *Ledger, c Config, j Job, now time.Time) Decision {
	t.Helper()
	d, err := l.Reserve(c, j.Key(), now)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func resolve(t *testing.T, l *Ledger, c Config, o Observation, want bool) {
	t.Helper()
	applied, err := l.Resolve(c, o)
	if err != nil || applied != want {
		t.Fatalf("resolve %+v applied=%v want=%v err=%v", o, applied, want, err)
	}
}
func ensure(t *testing.T, s *Simulator, r Request) Observation {
	t.Helper()
	o, err := s.Ensure(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return o
}
func poll(t *testing.T, s *Simulator, r Request) Observation {
	t.Helper()
	o, err := s.Poll(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return o
}
func retire(t *testing.T, s *Simulator, r Request) Observation {
	t.Helper()
	o, err := s.Retire(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return o
}
func loss(t *testing.T, s *Simulator, r Request) Observation {
	t.Helper()
	o, err := s.Lose(r)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestRegionalLifecycleAcrossProviders(t *testing.T) {
	for _, provider := range []struct {
		name   string
		opaque bool
	}{{"numeric", false}, {"alternate", true}} {
		t.Run(provider.name, func(t *testing.T) {
			ctx := context.Background()
			_ = ctx
			now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
			delay := 30 * time.Second
			simulator := NewSimulator(now, delay, provider.opaque)
			config := configFor(provider.name)
			ledger, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			flexible := Job{ID: 1, Attempt: 1, Size: "general", AllowedLocations: []string{"west", "east"}, PreferredLocations: []string{"west"}}
			restricted := Job{ID: 2, Attempt: 1, Size: "general", AllowedLocations: []string{"west"}}
			enqueue(t, &ledger, config, flexible, now)
			enqueue(t, &ledger, config, restricted, now)
			simulator.SetAvailable("primary", false) // scheduler learns only from definitive provider rejection
			first := reserve(t, &ledger, config, flexible, now)
			if first.Request == nil || first.Request.Pool.Location != "west" {
				t.Fatal("preferred location not selected")
			}
			exhausted := ensure(t, simulator, *first.Request)
			if exhausted.Status != Exhausted {
				t.Fatal("expected exhaustion")
			}
			resolve(t, &ledger, config, exhausted, true)
			fallback := reserve(t, &ledger, config, flexible, now)
			if fallback.Rule != "regional_failover" || fallback.Request.Pool.Location != "east" || fallback.Request.Generation == first.Request.Generation {
				t.Fatalf("fallback %+v", fallback)
			}
			blocked := reserve(t, &ledger, config, restricted, now)
			if blocked.Request != nil || blocked.Rule != "allowed_locations_unavailable" {
				t.Fatalf("restricted job escaped %+v", blocked)
			}
			pending := ensure(t, simulator, *fallback.Request)
			if pending.Status != Pending {
				t.Fatal("provider must model delayed capacity")
			}
			resolve(t, &ledger, config, pending, true)
			duplicate := reserve(t, &ledger, config, flexible, now)
			if !duplicate.Replay || *duplicate.Request != *fallback.Request {
				t.Fatal("pending placement duplicated")
			}
			resolve(t, &ledger, config, exhausted, false) // old generation rejected
			simulator.Advance(delay)
			now = now.Add(delay)
			ready := poll(t, simulator, *fallback.Request)
			if ready.Status != Ready || ready.InstanceID == "" {
				t.Fatal("worker did not materialize")
			}
			if strings.Contains(ready.InstanceID, ":") != provider.opaque {
				t.Fatal("provider ID format did not vary")
			}
			resolve(t, &ledger, config, ready, true)
			granted, _ := ledger.Claim(*fallback.Request, ready.InstanceID, now)
			if !granted {
				t.Fatal("ready lease not claimable")
			}
			granted, _ = ledger.Claim(*fallback.Request, ready.InstanceID, now)
			if granted {
				t.Fatal("job granted twice")
			}
			// Duplicate provider loss for an unrelated/native ID cannot interrupt a job.
			wrong := ready
			wrong.Status = Lost
			wrong.InstanceID = "other"
			resolve(t, &ledger, config, wrong, false)
			done, _ := ledger.Complete(*fallback.Request, ready.InstanceID, now)
			if !done {
				t.Fatal("completion failed")
			}
			retiring := retire(t, simulator, *fallback.Request)
			if retiring.Status == Gone {
				t.Fatal("retiring worker disappeared too early")
			}
			if ledger.occupancy("") != 1 {
				t.Fatal("retiring lease released capacity early")
			}
			simulator.Advance(delay)
			now = now.Add(delay)
			resolve(t, &ledger, config, poll(t, simulator, *fallback.Request), true)
			if ledger.occupancy("") != 0 || ledger.Jobs[flexible.Key()].Status != Completed {
				t.Fatal("job not completed and retired")
			}
			health := simulator.SetAvailable("primary", true)
			if err := ledger.SetPoolHealth(config, "primary", health); err != nil {
				t.Fatal(err)
			}
			recovered := reserve(t, &ledger, config, restricted, now)
			if recovered.Request == nil || recovered.Request.Pool.Location != "west" || recovered.Rule != "preferred_location_recovered" {
				t.Fatalf("recovery %+v", recovered)
			}
			resolve(t, &ledger, config, ensure(t, simulator, *recovered.Request), true)
			simulator.Advance(delay)
			now = now.Add(delay)
			ready = poll(t, simulator, *recovered.Request)
			resolve(t, &ledger, config, ready, true)
			granted, _ = ledger.Claim(*recovered.Request, ready.InstanceID, now)
			if !granted {
				t.Fatal("recovered placement not claimable")
			}
			simulator.Advance(delay)
			now = now.Add(delay)
			lost := loss(t, simulator, *recovered.Request)
			resolve(t, &ledger, config, lost, true)
			resolve(t, &ledger, config, loss(t, simulator, *recovered.Request), false)
			if ledger.Jobs[restricted.Key()].Status != Interrupted || ledger.occupancy("") != 0 {
				t.Fatal("authoritative loss not applied once")
			}
			if reserve(t, &ledger, config, restricted, now).Request != nil {
				t.Fatal("claimed interrupted job automatically ran twice")
			}
			// Recovery admits a new explicit attempt after C3's recovery policy.
			retry := restricted
			retry.Attempt = 2
			enqueue(t, &ledger, config, retry, now)
			newAttempt := reserve(t, &ledger, config, retry, now)
			if newAttempt.Request == nil || newAttempt.Request.Generation == recovered.Request.Generation {
				t.Fatal("explicit retry missing fresh generation")
			}
			resolve(t, &ledger, config, lost, false) // stale loss does not affect the new attempt
			cancel, err := ledger.Cancel(retry.Key(), now)
			if err != nil || cancel == nil {
				t.Fatal("cancellation failed")
			}
			resolve(t, &ledger, config, retire(t, simulator, *cancel), true) // operation never delivered
			if late := ensure(t, simulator, *cancel); late.Status != Gone {
				t.Fatal("late provisioning resurrected cancellation")
			}
			if simulator.Allocations() != 0 || ledger.occupancy("") != 0 {
				t.Fatal("capacity leaked")
			}
			encoded, err := json.Marshal(ledger)
			if err != nil {
				t.Fatal(err)
			}
			var restored Ledger
			if err = json.Unmarshal(encoded, &restored); err != nil {
				t.Fatal(err)
			}
			if reserve(t, &restored, config, flexible, now).Request != nil || reserve(t, &restored, config, retry, now).Request != nil {
				t.Fatal("terminal state not persisted")
			}
		})
	}
}

func TestAggregateCapAndCanceledProvisioning(t *testing.T) {
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	delay := time.Minute
	sim := NewSimulator(now, delay, true)
	c := configFor("alternate")
	l, _ := New(c)
	a := Job{ID: 1, Attempt: 1, Size: "general"}
	b := Job{ID: 2, Attempt: 1, Size: "large", AllowedLocations: []string{"east"}}
	third := Job{ID: 3, Attempt: 1, Size: "general"}
	for _, j := range []Job{a, b, third} {
		enqueue(t, &l, c, j, now)
	}
	ra := reserve(t, &l, c, a, now).Request
	rb := reserve(t, &l, c, b, now).Request
	if ra == nil || rb == nil || rb.Pool.Size != "large" {
		t.Fatal("size-specific allocation failed")
	}
	resolve(t, &l, c, ensure(t, sim, *ra), true)
	resolve(t, &l, c, ensure(t, sim, *rb), true)
	if reserve(t, &l, c, third, now).Rule != "aggregate_limit" {
		t.Fatal("pending capacity exceeded aggregate")
	}
	req, err := l.Cancel(a.Key(), now)
	if err != nil || req == nil {
		t.Fatal("cancel request missing")
	}
	retire(t, sim, *req)
	if reserve(t, &l, c, third, now).Rule != "aggregate_limit" {
		t.Fatal("cancel released capacity without disappearance")
	}
	sim.Advance(delay)
	now = now.Add(delay)
	resolve(t, &l, c, poll(t, sim, *req), true)
	if reserve(t, &l, c, third, now).Request == nil {
		t.Fatal("confirmed retirement did not release capacity")
	}
}

func TestLostBeforeClaimAllowsExactlyOneFreshLease(t *testing.T) {
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	config := configFor("alternate")
	ledger, _ := New(config)
	sim := NewSimulator(now, 0, true)
	job := Job{ID: 99, Attempt: 1, Size: "general"}
	enqueue(t, &ledger, config, job, now)
	first := reserve(t, &ledger, config, job, now).Request
	ready := ensure(t, sim, *first)
	resolve(t, &ledger, config, ready, true)
	lost := loss(t, sim, *first)
	resolve(t, &ledger, config, lost, true)
	fresh := reserve(t, &ledger, config, job, now).Request
	if fresh == nil || fresh.Generation == first.Generation {
		t.Fatal("lost unclaimed placement did not receive a fresh generation")
	}
	resolve(t, &ledger, config, lost, false)
	resolve(t, &ledger, config, ready, false)
	if claimed, _ := ledger.Claim(*first, ready.InstanceID, now); claimed {
		t.Fatal("old unclaimed worker received authorization")
	}
	freshReady := ensure(t, sim, *fresh)
	resolve(t, &ledger, config, freshReady, true)
	if claimed, _ := ledger.Claim(*fresh, freshReady.InstanceID, now.Add(time.Second)); !claimed {
		t.Fatal("fresh worker not claimable")
	}
	// The provider's authoritative loss can be observed before the scheduler's
	// local transition timestamp; exact identity and generation still fence it.
	resolve(t, &ledger, config, loss(t, sim, *fresh), true)
	if ledger.Jobs[job.Key()].Status != Interrupted {
		t.Fatal("authoritative loss after claim was ignored")
	}
	if reserve(t, &ledger, config, job, now).Request != nil {
		t.Fatal("claimed job automatically reran")
	}
}
