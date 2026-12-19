package platform

import (
	"context"
	"log/slog"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

const (
	parityInterval   = 3 * time.Minute
	parityStaleAfter = 2 * parityInterval
	parityReadBudget = 8 * time.Second
	parityIssueLimit = 50
)

func parityAt(p contract.RunnerParity, now time.Time) contract.RunnerParity {
	if p.Status == "" {
		p.Status = "unknown"
	}
	if p.AttemptedAt != nil && now.Sub(*p.AttemptedAt) > parityStaleAfter {
		p.Status = "stale"
	}
	if p.LastComplete != nil {
		age := max(int64(0), int64(now.Sub(p.LastComplete.ObservedAt)/time.Second))
		p.LastCompleteAgeSeconds = &age
	}
	return p
}

// Observation shares the reconciliation lease and never changes runner or
// provider resources. Persist the attempt before making remote calls.
func (s *Server) observeRunnerParity(ctx context.Context, v poolView, ob Observation, providerErr error) {
	reader, ok := s.github.(runnerGroupInventory)
	if !ok {
		return
	}
	now := s.now().UTC()
	if v.RunnerParity.AttemptedAt != nil && now.Sub(*v.RunnerParity.AttemptedAt) < parityInterval {
		return
	}
	var captured state
	if err := s.store.Update(ctx, func(st *state, _ jobs) error {
		st.RunnerParity.AttemptedAt = &now
		st.RunnerParity.Status = "unknown"
		st.RunnerParity.Current = nil
		captured = *st
		return nil
	}); err != nil {
		slog.Warn("Runner parity schedule unavailable", "error", err)
		return
	}

	readCtx, cancel := context.WithTimeout(ctx, parityReadBudget)
	defer cancel()
	groups := map[int64][]githubRunner{}
	var cooldown time.Time
	for _, group := range parityGroupIDs(s.cfg) {
		if captured.GitHubReads.CooldownUntil.After(now) {
			break
		}
		runners, err := reader.RunnerGroupRunners(readCtx, group)
		if err == nil {
			groups[group] = runners
		} else {
			slog.Warn("Runner parity inventory unavailable", "runner_group", group)
			if rateLimitedDiscovery(err) {
				cooldown = now.Add(discoveryCooldown)
			}
			break
		}
	}
	var containerObservation *Observation
	if s.containerProvider != nil && s.cfg.Containers.Enabled {
		if observed, err := s.containerProvider.Observe(readCtx); err == nil {
			containerObservation = &observed
		}
	}
	var vmObservation *Observation
	if providerErr == nil {
		vmObservation = &ob
	}
	snapshot, complete := compareRunnerParity(s.cfg, captured, vmObservation, containerObservation, groups, now)
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer persistCancel()
	if err := s.store.Update(persistCtx, func(st *state, _ jobs) error {
		p := &st.RunnerParity
		if cooldown.After(st.GitHubReads.CooldownUntil) {
			st.GitHubReads.CooldownUntil = cooldown
		}
		p.Current = &snapshot
		p.Status = "partial"
		if complete {
			p.LastComplete = &snapshot
			p.Status = "aligned"
			if snapshot.IssueCount > 0 {
				p.Status = "drift"
			}
		} else if vmObservation == nil && len(groups) == 0 && containerObservation == nil {
			p.Status = "unknown"
		}
		return nil
	}); err != nil {
		slog.Warn("Runner parity observation persistence unavailable", "error", err)
	}
}

func parityGroupIDs(cfg Config) []int64 {
	ids := []int64{cfg.RunnerGroupID}
	if cfg.Containers.Enabled && cfg.Containers.RunnerGroupID != cfg.RunnerGroupID {
		ids = append(ids, cfg.Containers.RunnerGroupID)
	}
	return ids
}
