package platform

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/sizing"
)

const warmCandidateKind = "SpotCIWarmWorkload"

type warmAllocation struct {
	PoolName    string
	Reservation sizing.Reservation
	Remaining   int
}

func indexWarmCandidate(j jobs, state *workloadSizing) error {
	if state.WarmIndexKey != "" {
		if err := j.DeleteMeta(warmCandidateKind, state.WarmIndexKey); err != nil {
			return err
		}
		state.WarmIndexKey = ""
	}
	samples := state.Bursts.Samples
	if len(samples) < 3 {
		return nil
	}
	samples = samples[len(samples)-3:]
	for _, sample := range samples {
		if !sample.Complete {
			return nil
		}
	}
	a, b := samples[1].StartedAt.Sub(samples[0].StartedAt), samples[2].StartedAt.Sub(samples[1].StartedAt)
	if a < time.Hour || a > 7*24*time.Hour || b < time.Hour || b > 7*24*time.Hour {
		return nil
	}
	predicted := samples[2].StartedAt.Add(a/2 + b/2)
	state.WarmIndexKey = fmt.Sprintf("%020d/%s", predicted.UnixNano(), state.Policy.WorkloadKey)
	return j.PutMeta(warmCandidateKind, state.WarmIndexKey, state.Policy.WorkloadKey)
}
func (s *Server) prewarmEnabled() bool {
	return s.cfg.PrewarmBudgetMicros > 0 && s.cfg.PrewarmMinutes > 0
}
func (s *Server) dueWarmCandidates(ctx context.Context, now time.Time) ([]string, error) {
	if !s.prewarmEnabled() {
		return nil, nil
	}
	return s.store.WarmCandidates(ctx, now, now.Add(time.Duration(s.cfg.PrewarmMinutes)*time.Minute+time.Nanosecond), 100)
}
func pendingWarmCount(st *state) int {
	count := 0
	for _, w := range st.WarmPending {
		count += w.Remaining
	}
	return count
}
func prewarmChoice(d *contract.JobSizing, enabled bool, state workloadSizing) {
	if !enabled {
		d.PrewarmRule = "disabled"
		d.PrewarmReason = "Speculative spending is disabled."
		return
	}
	if d.Decision != nil && d.Decision.Size.HourlyMicros <= 0 {
		d.PrewarmRule = "unknown_rate"
		d.PrewarmReason = "Warm capacity requires a configured rate estimate."
		return
	}
	if len(state.Bursts.Samples) < 3 {
		d.PrewarmRule = "insufficient_bursts"
		d.PrewarmReason = "At least three observed recurring bursts are required."
		return
	}
	d.PrewarmRule = "awaiting_window"
	d.PrewarmReason = "Warm capacity is allocated only for a verified recurring burst within the budget and cap."
}

func queuedInState(st *state, j jobs) ([]contract.Job, error) {
	current := viewState(*st)
	for id := range st.Active {
		job, err := j.Get(id)
		if err != nil {
			return nil, err
		}
		current.Active = append(current.Active, job)
	}
	sort.Slice(current.Active, func(i, k int) bool { return current.Active[i].ID < current.Active[k].ID })
	ids := current.pendingJobs()
	out := make([]contract.Job, 0, len(ids))
	for _, id := range ids {
		if _, reserved := st.Requests[id]; reserved {
			continue
		}
		job, err := j.Get(id)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, nil
}

func (s *Server) matchWarmJob(j jobs, jobsList []contract.Job, workloadKey, size, location string, now time.Time) (contract.Job, bool, error) {
	for _, job := range jobsList {
		if !acceptsLocation(job, location) {
			continue
		}
		workload, err := workloadFor(job)
		if err != nil {
			continue
		}
		key, err := workload.Key()
		if err != nil || key != workloadKey {
			continue
		}
		selected, err := s.chooseSizing(j, &job, now)
		if err != nil {
			return job, false, err
		}
		if selected != size {
			continue
		}
		job.Sizing.PrewarmRule = "recurring_burst"
		job.Sizing.PrewarmReason = "Promoted warm capacity reserved for this recurring workload."
		job.Events = addEvent(job.Events, "prewarm_promoted", now, "controller", "Promoted warm worker shape "+size+" for actual demand")
		return job, true, nil
	}
	return contract.Job{}, false, nil
}
func (s *Server) promoteWarmWorker(st *state, j jobs, w *worker, now time.Time) (bool, error) {
	if st.Policy.Paused || len(st.Workers)+len(st.ContainerRegistrations) > st.Policy.limit(now, s.hardLimit()) || w.DrainOperation != "" || now.After(w.WarmExpiresAt.Add(2*time.Minute)) {
		return false, nil
	}
	queued, err := queuedInState(st, j)
	if err != nil {
		return false, err
	}
	job, ok, err := s.matchWarmJob(j, queued, w.WarmWorkloadKey, w.Size, s.regionForPool(w.PoolName), now)
	if err != nil || !ok {
		return false, err
	}
	w.Candidate = job.ID
	w.Phase = "boot"
	if s.cfg.regionalEnabled() {
		st.NextPlacementGeneration++
		detail := placementDetail(&job, now)
		detail.RequestedLocation, detail.Pool, detail.Rule, detail.Reason, detail.Generation = s.regionForPool(w.PoolName), w.PoolName, "prewarm_promoted", "Promoted warm capacity in the permitted region", st.NextPlacementGeneration
		w.PlacementGeneration = detail.Generation
	}
	job.Events = addEvent(job.Events, "capacity_requested", now, "controller", "Reserved warm worker shape "+w.Size)
	return true, j.Put(job)
}
func (s *Server) warmClaim(ctx context.Context, wr *worker, now time.Time) (string, error) {
	action := "wait"
	err := s.store.Update(ctx, func(st *state, j jobs) error {
		w := st.Workers[wr.InstanceID]
		if w == nil || w.Generation != wr.Generation {
			action = "retire"
			return nil
		}
		if w.Phase == "boot" {
			action = "promoted"
			return nil
		}
		if w.Phase != "warm" {
			action = "retire"
			return nil
		}
		if promoted, err := s.promoteWarmWorker(st, j, w, now); err != nil {
			return err
		} else if promoted {
			action = "promoted"
			return nil
		}
		queued, err := queuedInState(st, j)
		if err != nil {
			return err
		}
		if !s.prewarmEnabled() || st.Policy.Paused || len(st.Workers)+len(st.ContainerRegistrations) > st.Policy.limit(now, s.hardLimit()) || w.DrainOperation != "" || !now.Before(w.WarmExpiresAt) || len(queued) > 0 {
			w.Phase = "retire"
			action = "retire"
		}
		return nil
	})
	return action, err
}

// Warm reservations are subordinate to real demand and the effective pool
// limit. Promotion consumes an existing slot, never an additional allocation.
func (s *Server) prepareWarmCapacity(st *state, j jobs, now time.Time) (bool, error) {
	if st.WarmBudget.Month != now.UTC().Format("2006-01") {
		st.WarmBudget.Month = now.UTC().Format("2006-01")
		st.WarmBudget.ReservedMicros = 0
	}
	active := st.WarmBudget.Reservations[:0]
	for _, reservation := range st.WarmBudget.Reservations {
		if reservation.ExpiresAt.After(now) {
			active = append(active, reservation)
		}
	}
	st.WarmBudget.Reservations = active
	retiring := false
	var workers []*worker
	for _, w := range st.Workers {
		if w.Phase == "warm" {
			workers = append(workers, w)
		}
	}
	sort.Slice(workers, func(i, k int) bool { return workers[i].InstanceID < workers[k].InstanceID })
	for _, w := range workers {
		if promoted, err := s.promoteWarmWorker(st, j, w, now); err != nil {
			return false, err
		} else if promoted {
			continue
		}
		queued, err := queuedInState(st, j)
		if err != nil {
			return false, err
		}
		if !s.prewarmEnabled() || st.Policy.Paused || w.DrainOperation != "" || !now.Before(w.WarmExpiresAt) || len(queued) > 0 || len(st.Workers)+len(st.ContainerRegistrations) > st.Policy.limit(now, s.hardLimit()) {
			w.Phase = "retire"
			retiring = true
		}
	}
	var ids []string
	for id := range st.WarmPending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		warm := st.WarmPending[id]
		if health, ok := st.RegionHealth[s.warmGroup(warm)]; ok && !health.Available {
			delete(st.WarmPending, id)
			continue
		}
		if !st.Policy.Paused && !now.After(warm.Reservation.ExpiresAt.Add(2*time.Minute)) {
			for warm.Remaining > 0 {
				queued, err := queuedInState(st, j)
				if err != nil {
					return false, err
				}
				job, ok, err := s.matchWarmJob(j, queued, warm.Reservation.WorkloadKey, warm.Reservation.Size, s.regionForPool(s.warmGroup(warm)), now)
				if err != nil {
					return false, err
				}
				if !ok {
					break
				}
				st.Requests[job.ID] = warm.Reservation.StartsAt
				st.RequestSizes[job.ID] = warm.Reservation.Size
				if s.cfg.regionalEnabled() {
					group := s.warmGroup(warm)
					st.RequestPools[job.ID] = group
					st.NextPlacementGeneration++
					detail := placementDetail(&job, now)
					detail.RequestedLocation, detail.Pool, detail.Rule, detail.Reason, detail.Generation = s.regionForPool(group), group, "prewarm_promoted", "Promoted pending warm capacity in the permitted region", st.NextPlacementGeneration
				}
				warm.Remaining--
				job.Events = addEvent(job.Events, "capacity_requested", now, "controller", "Promoted pending warm capacity")
				if err := j.Put(job); err != nil {
					return false, err
				}
			}
		}
		queued, err := queuedInState(st, j)
		if err != nil {
			return false, err
		}
		if warm.Remaining == 0 || !s.prewarmEnabled() || st.Policy.Paused || !now.Before(warm.Reservation.ExpiresAt) || len(queued) > 0 {
			delete(st.WarmPending, id)
		} else {
			st.WarmPending[id] = warm
		}
	}
	remaining := max(0, st.Policy.limit(now, s.hardLimit())-len(st.Workers)-len(st.Requests)-len(st.ContainerRegistrations))
	for _, id := range ids {
		warm, ok := st.WarmPending[id]
		if !ok {
			continue
		}
		warm.Remaining = min(warm.Remaining, remaining)
		remaining -= warm.Remaining
		if warm.Remaining == 0 {
			delete(st.WarmPending, id)
		} else {
			st.WarmPending[id] = warm
		}
	}
	return retiring, nil
}

func (s *Server) allocateWarm(st *state, j jobs, keys []string, now time.Time) error {
	if !s.prewarmEnabled() || st.Policy.Paused {
		return nil
	}
	p := s.cfg.sizingPolicy()
	p.MaxConcurrency = max(1, st.Policy.limit(now, s.hardLimit())-len(st.ContainerRegistrations))
	if len(st.ContainerRegistrations) >= st.Policy.limit(now, s.hardLimit()) {
		return nil
	}
	for _, key := range keys {
		var state workloadSizing
		if err := j.GetMeta(sizingKind, key, &state); errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		if state.PolicySignature != policySignature(s.cfg.sizingPolicy()) {
			continue
		}
		occupied := len(st.Workers) + len(st.Requests) + pendingWarmCount(st)
		warmPolicy := p
		if s.cfg.regionalEnabled() {
			if len(state.AllowedLocations) > 0 && (len(state.AllowedLocations) != 1 || state.AllowedLocations[0] != s.cfg.Region) {
				continue
			}
			primaryOccupied := 0
			for _, w := range st.Workers {
				if s.regionForPool(w.PoolName) == s.cfg.Region {
					primaryOccupied++
				}
			}
			for id := range st.Requests {
				if s.regionForPool(s.requestGroup(st, id)) == s.cfg.Region {
					primaryOccupied++
				}
			}
			for _, w := range st.WarmPending {
				if s.regionForPool(s.warmGroup(w)) == s.cfg.Region {
					primaryOccupied += w.Remaining
				}
			}
			limit := s.cfg.placementConfig().LocationLimits[s.cfg.Region]
			warmPolicy.MaxConcurrency = min(p.MaxConcurrency, occupied+max(0, limit-primaryOccupied))
			if warmPolicy.MaxConcurrency <= occupied {
				continue
			}
		}
		if occupied >= p.MaxConcurrency {
			return nil
		}
		var matchingIdle int
		for _, w := range st.Workers {
			if w.Phase == "warm" && w.WarmWorkloadKey == key {
				matchingIdle++
			}
		}
		budget := st.WarmBudget
		budget.Reservations = append([]sizing.Reservation{}, budget.Reservations...)
		choice, err := sizing.PlanPrewarm(warmPolicy, state.Policy, state.Bursts, &budget, sizing.Demand{Occupied: occupied, MatchingIdle: matchingIdle}, now)
		if err != nil {
			return err
		}
		if choice.Rule != "recurring_burst" || choice.Reservation == nil {
			continue
		}
		reservation := *choice.Reservation
		group := s.cfg.SizePools[reservation.Size]
		if health, ok := st.RegionHealth[group]; ok && !health.Available {
			continue
		}
		shape, _, ok := s.cfg.shape(reservation.Size)
		if !ok || shape.HourlyMicros <= 0 {
			continue
		}
		// Reserve a further two minutes for observed provisioning/retirement
		// delay, in addition to the policy's time-window charge. No refunds
		// are credited for early promotion, interruption, or cancellation.
		grace := costForAllocation(shape.HourlyMicros, 2*time.Minute)
		if grace == nil || *grace > (p.SpeculativeBudgetMicros-budget.ReservedMicros)/int64(reservation.Count) {
			continue
		}
		extra := *grace * int64(reservation.Count)
		reservation.CostMicros += extra
		budget.ReservedMicros += extra
		for i, r := range budget.Reservations {
			if r.ID == reservation.ID {
				budget.Reservations[i] = reservation
			}
		}
		st.WarmBudget = budget
		st.WarmPending[reservation.ID] = warmAllocation{Reservation: reservation, Remaining: reservation.Count, PoolName: group}
	}
	return nil
}
func (v poolView) warmForSize(size string, now time.Time) string {
	var ids []string
	for id, w := range v.WarmPending {
		if w.Remaining > 0 && w.Reservation.Size == size && now.Before(w.Reservation.ExpiresAt) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		return ids[0]
	}
	return ""
}

func (s *Server) warmForPool(v poolView, size, pool string, now time.Time) string {
	if !s.cfg.regionalEnabled() {
		return v.warmForSize(size, now)
	}
	var ids []string
	for id, w := range v.WarmPending {
		if w.Remaining > 0 && w.Reservation.Size == size && s.warmGroup(w) == pool && now.Before(w.Reservation.ExpiresAt) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		return ids[0]
	}
	return ""
}
