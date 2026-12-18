package platform

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

type shapedProvider interface {
	ResizePlan(context.Context, map[string]int) error
}

// Enrich job identity through GitHub's workflow-run ID, not an inferred job
// title. The source SHA and exact matrix job name keep changed workloads apart.
func (s *Server) enrichWorkloadIdentities(ctx context.Context, v poolView) error {
	if !s.cfg.sizingEnabled() {
		return nil
	}
	api, ok := s.github.(githubActions)
	if !ok {
		return nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cache := map[int64]runObservation{}
	blobs := map[string]string{}
	identityReader, _ := s.github.(workflowIdentityReader)
	remaining := s.hardLimit() * 2
	for _, known := range v.Active {
		if lookupCtx.Err() != nil {
			break
		}
		if known.WorkflowID > 0 && known.SHA != "" && (known.WorkflowBlobChecked || known.Sizing != nil && known.Sizing.WorkloadKey != "") {
			continue
		}
		run, ok := cache[known.RunID]
		if !ok {
			if remaining == 0 {
				continue
			}
			remaining--
			observation, err := api.Run(lookupCtx, known.RunID)
			if err != nil {
				continue
			}
			run = observation
			cache[known.RunID] = run
		}
		if run.ID != known.RunID || run.WorkflowID <= 0 || run.HeadSHA == "" || known.SHA != "" && known.SHA != run.HeadSHA {
			continue
		}
		cacheKey := fmt.Sprintf("%d/%s", run.WorkflowID, run.HeadSHA)
		blob, seen := blobs[cacheKey]
		if !seen && identityReader != nil {
			if err := s.store.GetMeta(ctx, "SpotCIWorkflowBlob", cacheKey, &blob); err != nil || !gitObjectID(blob) {
				blob, _ = identityReader.WorkflowBlob(lookupCtx, run.Path, run.HeadSHA)
			}
			if !gitObjectID(blob) {
				blob = ""
			}
			blobs[cacheKey] = blob
		}
		if err := s.store.Update(ctx, func(st *state, j jobs) error {
			job, err := j.Get(known.ID)
			if err != nil {
				return err
			}
			if job.SHA != "" && job.SHA != run.HeadSHA {
				return nil
			}
			job.WorkflowID = run.WorkflowID
			if job.SHA == "" {
				job.SHA = run.HeadSHA
			}
			if run.Path != "" {
				job.Workflow = run.Path
			}
			// A reservation already bound to a commit remains immutable.
			if job.Sizing == nil || job.Sizing.WorkloadKey == "" {
				job.WorkflowBlobChecked = true
				job.WorkflowBlobSHA = blob
				if blob != "" {
					if err := j.PutMeta("SpotCIWorkflowBlob", cacheKey, blob); err != nil {
						return err
					}
				}
			}
			return j.Put(job)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) updateLegacyWorkerSizes(ctx context.Context, v poolView, ob Observation) error {
	for _, w := range v.Workers {
		if w.Size != "" && (!s.cfg.regionalEnabled() || w.Location != "") {
			continue
		}
		m := member(ob, w.InstanceID, w.Name)
		if m == nil || m.ID != w.InstanceID || m.MachineType == "" || !s.validShapePool(m.MachineType, m.PoolName) {
			continue
		}
		if err := s.store.Update(ctx, func(st *state, j jobs) error {
			current := st.Workers[w.InstanceID]
			if current == nil || (current.Size != "" && (!s.cfg.regionalEnabled() || current.Location != "")) {
				return nil
			}
			current.Size = m.MachineType
			current.PoolName = m.PoolName
			current.Location = s.regionForPool(m.PoolName)
			// A C3 worker has no trustworthy shape-specific reservation time.
			// Preserve identity and expose measurements, but do not make a
			// complete cost observation for this legacy allocation.
			return s.updateAssignedSizing(j, current, s.now())
		}); err != nil {
			return err
		}
	}
	return nil
}
func (s *Server) reconcileSizedCapacity(ctx context.Context, v poolView, ob Observation, now time.Time) error {
	provider, ok := s.provider.(shapedProvider)
	if !ok {
		return errors.New("shape-specific capacity provider unavailable")
	}
	targets := s.providerTargets(ob)
	if targets == nil {
		return errors.New("shape-specific target observation unavailable")
	}
	if err := s.updateLegacyWorkerSizes(ctx, v, ob); err != nil {
		return err
	}
	for _, w := range v.Workers {
		if w.Size == "" || (s.cfg.regionalEnabled() && w.Location == "") {
			// Refresh after migrating a C3 worker; never change group capacity
			// while the size of a live worker is ambiguous.
			return nil
		}
		if w.Phase == "retire" || w.Phase == "lost" || !w.AbsentAt.IsZero() {
			return nil
		}
	}
	keys, err := s.dueWarmCandidates(ctx, now)
	if err != nil {
		return err
	}
	plan := map[string]int{}
	liveBySize := map[string]int{}
	retiring := false
	var requests map[int64]time.Time
	var requestGroups map[int64]string
	physical := map[string]int{}
	allPhysical := map[string]int{}
	for _, m := range ob.Instances {
		if m.MachineType == "" || !s.validShapePool(m.MachineType, m.PoolName) {
			return errors.New("unrecognized observed worker group")
		}
		group := s.placementGroup(m.MachineType, m.PoolName)
		allPhysical[group]++
		if !s.cfg.regionalEnabled() || !m.CapacityExhausted || m.ID != "" {
			physical[group]++
		}
	}
	if err := s.store.Update(ctx, func(st *state, j jobs) error {
		plan = map[string]int{}
		liveBySize = map[string]int{}
		var err error
		s.refreshRegionalHealth(st, ob, now)
		retiring, err = s.prepareWarmCapacity(st, j, now)
		if err != nil {
			return err
		}
		if retiring {
			return nil
		}
		current := viewState(*st)
		for id := range st.Active {
			job, err := j.Get(id)
			if err != nil {
				return err
			}
			current.Active = append(current.Active, job)
		}
		sort.Slice(current.Active, func(i, k int) bool { return current.Active[i].ID < current.Active[k].ID })
		ids := current.pendingJobs()
		for _, w := range st.Workers {
			if _, _, ok := s.cfg.shape(w.Size); !ok {
				return errors.New("worker has no configured machine shape")
			}
			liveBySize[s.workerGroup(w)]++
		}
		slots := max(0, st.Policy.limit(now, s.hardLimit())-len(st.Workers)-pendingWarmCount(st)-len(st.ContainerRegistrations))
		if st.Policy.Paused {
			slots = 0
		}
		// Retain valid existing reservations first. Their workers may already
		// be provisioning and a later policy change applies to future reserves.
		nextRequests := map[int64]time.Time{}
		nextSizes := map[int64]string{}
		nextPools := map[int64]string{}
		occupied := map[string]int{}
		for group, count := range liveBySize {
			occupied[group] = count
		}
		for _, warm := range st.WarmPending {
			occupied[s.warmGroup(warm)] += warm.Remaining
		}
		for _, id := range ids {
			if len(nextRequests) >= slots {
				break
			}
			at, ok := st.Requests[id]
			if !ok {
				continue
			}
			size := st.RequestSizes[id]
			if size == "" {
				size = s.cfg.DefaultSize
			}
			if _, _, ok := s.cfg.shape(size); !ok {
				continue
			}
			group := s.requestGroup(st, id)
			job, err := j.Get(id)
			if err != nil {
				return err
			}
			location := s.cfg.Region
			if s.cfg.regionalEnabled() {
				location = s.regionForPool(group)
			}
			if !acceptsLocation(job, location) {
				continue
			}
			if s.cfg.regionalEnabled() {
				if health, ok := st.RegionHealth[group]; ok && !health.Available && targets[group] == 0 && allPhysical[group] == 0 {
					job, err := j.Get(id)
					if err != nil {
						return err
					}
					job.Events = addEvent(job.Events, "capacity_exhausted", now, "provider", s.regionForPool(group)+": "+health.Reason)
					if err := j.Put(job); err != nil {
						return err
					}
					continue
				}
				nextPools[id] = group
			}
			nextRequests[id] = at
			nextSizes[id] = size
			occupied[group]++
		}
		for _, id := range ids {
			if len(nextRequests) >= slots {
				break
			}
			if _, ok := nextRequests[id]; ok {
				continue
			}
			job, err := j.Get(id)
			if err != nil {
				return err
			}
			size, err := s.chooseSizing(j, &job, now)
			if err != nil {
				return err
			}
			pool, ok, err := s.queuePlacement(st, &job, size, occupied, now)
			if err != nil {
				return err
			}
			if !ok {
				if err := j.Put(job); err != nil {
					return err
				}
				continue
			}
			if s.cfg.regionalEnabled() {
				nextPools[id] = pool
			}
			nextRequests[id] = now
			nextSizes[id] = size
			occupied[s.placementGroup(size, pool)]++
			job.Events = addEvent(job.Events, "capacity_requested", now, "controller", "Requested worker shape "+size)
			if err := j.Put(job); err != nil {
				return err
			}
		}
		st.Requests = nextRequests
		st.RequestSizes = nextSizes
		st.RequestPools = nextPools
		if len(ids) == 0 {
			if err := s.allocateWarm(st, j, keys, now); err != nil {
				return err
			}
		}
		requests = nextRequests
		requestGroups = map[int64]string{}
		for id, size := range nextSizes {
			requestGroups[id] = s.placementGroup(size, nextPools[id])
		}
		for size, n := range liveBySize {
			plan[size] = n
		}
		for _, group := range requestGroups {
			if s.cfg.regionalEnabled() {
				if health, ok := st.RegionHealth[group]; ok && !health.Available {
					continue
				}
			}
			plan[group]++
		}
		for _, warm := range st.WarmPending {
			plan[s.warmGroup(warm)] += warm.Remaining
		}
		return nil
	}); err != nil {
		return err
	}
	if retiring {
		return nil
	}
	expired := map[string]bool{}
	for id, at := range requests {
		if now.Sub(at) > 8*time.Minute {
			expired[requestGroups[id]] = true
		}
	}
	for _, m := range ob.Instances {
		if memberWorker(v.Workers, m) != nil {
			continue
		}
		size := s.placementGroup(m.MachineType, m.PoolName)
		if (targets[size] > plan[size] || expired[size]) && settled(m) && (!s.cfg.regionalEnabled() || m.ID != "") {
			if err := s.provider.Delete(ctx, m); err != nil {
				return err
			}
			if expired[size] {
				return s.clearExpiredShapeRequests(ctx, size, now)
			}
			return nil
		}
	}
	// Regional MIG resize-down may delete arbitrary workers. Only shrink an
	// empty group using ResizePlan, otherwise delete identified unclaimed VMs
	// above and await the next confirmed provider observation.
	reductions := map[string]int{}
	for size, n := range targets {
		reductions[size] = n
	}
	hasReduction := false
	for size, n := range targets {
		if n <= plan[size] && !expired[size] {
			continue
		}
		if physical[size] != 0 || liveBySize[size] != 0 {
			return nil
		}
		reductions[size] = 0
		hasReduction = true
	}
	if hasReduction {
		if err := provider.ResizePlan(ctx, reductions); err != nil {
			return err
		}
		for size := range expired {
			if err := s.clearExpiredShapeRequests(ctx, size, now); err != nil {
				return err
			}
		}
		return nil
	}
	for size, n := range physical {
		if n > plan[size] {
			return nil
		}
	}
	different := false
	for size, n := range plan {
		if targets[size] != n {
			different = true
			break
		}
	}
	if !different {
		return nil
	}
	return provider.ResizePlan(ctx, plan)
}
func (s *Server) clearExpiredShapeRequests(ctx context.Context, size string, now time.Time) error {
	return s.store.Update(ctx, func(st *state, _ jobs) error {
		for id, at := range st.Requests {
			if s.requestGroup(st, id) == size && now.Sub(at) > 8*time.Minute {
				delete(st.Requests, id)
				delete(st.RequestSizes, id)
				delete(st.RequestPools, id)
			}
		}
		return nil
	})
}
func (v poolView) candidateForSize(size string) int64 {
	ids := v.pendingJobs()
	for _, id := range ids {
		if v.RequestSizes[id] == size {
			return id
		}
	}
	return 0
}
