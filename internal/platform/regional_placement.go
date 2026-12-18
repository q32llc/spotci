package platform

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/placement"
)

const regionLabelPrefix = "spotci-region-"

func requestedLocations(labels []string) []string {
	var locations []string
	for _, label := range labels {
		if strings.HasPrefix(label, regionLabelPrefix) {
			location := strings.TrimPrefix(label, regionLabelPrefix)
			if location != "" {
				locations = append(locations, location)
			}
		}
	}
	sort.Strings(locations)
	return locations
}

func (c Config) normalizeJobLocations(job *contract.Job) {
	if job.Placement == nil {
		return
	}
	seen := map[string]bool{}
	locations := []string{}
	for _, location := range job.Placement.AllowedLocations {
		switch location {
		case "primary":
			location = c.Region
		case "secondary":
			if c.SecondaryRegion != "" {
				location = c.SecondaryRegion
			}
		}
		if !seen[location] {
			seen[location] = true
			locations = append(locations, location)
		}
	}
	sort.Strings(locations)
	job.Placement.AllowedLocations = locations
}

func allowedLocations(job contract.Job) []string {
	if job.Placement == nil {
		return nil
	}
	return job.Placement.AllowedLocations
}
func acceptsLocation(job contract.Job, location string) bool {
	allowed := allowedLocations(job)
	// GitHub combines runner labels with AND. A job with two distinct region
	// labels cannot run on a worker in either region.
	return len(allowed) == 0 || (len(allowed) == 1 && allowed[0] == location)
}
func placementDetail(job *contract.Job, now time.Time) *contract.JobPlacement {
	if job.Placement == nil {
		job.Placement = &contract.JobPlacement{}
	}
	job.Placement.ObservedAt = now.UTC()
	return job.Placement
}
func (s *Server) regionForPool(pool string) string {
	if physical, ok := s.cfg.regionalPool(pool); ok {
		return physical.Location
	}
	return s.cfg.Region
}
func (s *Server) validShapePool(size, pool string) bool {
	if s.cfg.regionalEnabled() {
		physical, ok := s.cfg.regionalPool(pool)
		return ok && physical.Size == size
	}
	return s.cfg.SizePools[size] == pool
}
func (s *Server) placementGroup(size, pool string) string {
	if s.cfg.regionalEnabled() {
		return pool
	}
	return size
}
func (s *Server) requestGroup(st *state, job int64) string {
	size := st.RequestSizes[job]
	if size == "" {
		size = s.cfg.DefaultSize
	}
	if s.cfg.regionalEnabled() {
		if group := st.RequestPools[job]; group != "" {
			return group
		}
		return s.cfg.SizePools[size]
	}
	return size
}
func (s *Server) workerGroup(w *worker) string { return s.placementGroup(w.Size, w.PoolName) }
func (s *Server) warmGroup(w warmAllocation) string {
	if s.cfg.regionalEnabled() {
		if w.PoolName != "" {
			return w.PoolName
		}
		return s.cfg.SizePools[w.Reservation.Size]
	}
	return w.Reservation.Size
}
func (s *Server) queuePlacement(st *state, job *contract.Job, size string, occupancy map[string]int, now time.Time) (string, bool, error) {
	detail := placementDetail(job, now)
	detail.PreferredLocations = []string{s.cfg.Region}
	if len(detail.AllowedLocations) == 1 {
		detail.PreferredLocations = append([]string{}, detail.AllowedLocations...)
	}
	if len(detail.AllowedLocations) > 1 {
		detail.Rule = "allowed_locations_unavailable"
		detail.Reason = "The job requests multiple region labels and cannot match a single worker."
		return "", false, nil
	}
	var choice placement.Choice
	if s.cfg.regionalEnabled() {
		var err error
		choice, err = placement.Select(s.cfg.placementConfig(), placement.Job{ID: job.ID, Attempt: job.Attempt, Size: size, AllowedLocations: detail.AllowedLocations, PreferredLocations: detail.PreferredLocations}, occupancy, st.RegionHealth)
		if err != nil {
			return "", false, err
		}
	} else if acceptsLocation(*job, s.cfg.Region) {
		pool := s.cfg.SizePools[size]
		if pool == "" {
			pool = s.cfg.Pool
		}
		choice = placement.Choice{Rule: "preferred_location", Reason: "Selected the installation's configured region", Pool: &placement.Pool{ID: pool, Location: s.cfg.Region, Size: size}}
	} else {
		choice = placement.Choice{Rule: "allowed_locations_unavailable", Reason: "Requested location is not configured for this installation"}
	}
	previousRule := detail.Rule
	detail.Rule, detail.Reason = choice.Rule, choice.Reason
	if choice.Pool == nil {
		if previousRule != detail.Rule {
			job.Events = addEvent(job.Events, detail.Rule, now, "controller", detail.Reason)
		}
		return "", false, nil
	}
	if st.NextPlacementGeneration == ^uint64(0) {
		return "", false, errors.New("placement generation exhausted")
	}
	st.NextPlacementGeneration++
	detail.Generation = st.NextPlacementGeneration
	detail.RequestedLocation = choice.Pool.Location
	detail.Pool = choice.Pool.ID
	job.Events = addEvent(job.Events, choice.Rule, now, "controller", fmt.Sprintf("%s: %s (reservation %d)", choice.Pool.Location, choice.Reason, detail.Generation))
	if health := st.RegionHealth[choice.Pool.ID]; health.Recovered && choice.Rule == "preferred_location_recovered" {
		health.Recovered = false
		st.RegionHealth[choice.Pool.ID] = health
	}
	return choice.Pool.ID, true, nil
}
func (s *Server) bindWorkerPlacement(job *contract.Job, w *worker, now time.Time) {
	location := w.Location
	if location == "" {
		location = s.cfg.Region
	}
	detail := placementDetail(job, now)
	detail.ActualLocation = location
	detail.ActualPool = w.PoolName
	detail.ActualGeneration = w.PlacementGeneration
	if detail.RequestedLocation == "" {
		detail.RequestedLocation = location
	}
	if detail.Pool == "" {
		detail.Pool = w.PoolName
	}
	if detail.Generation == 0 {
		detail.Generation = w.PlacementGeneration
	}
	if detail.RequestedLocation != location {
		job.Events = addEvent(job.Events, "placement_assignment_changed", now, "github", fmt.Sprintf("GitHub assigned an allowed worker in %s instead of %s", location, detail.RequestedLocation))
	}
}

func (s *Server) refreshRegionalHealth(st *state, ob Observation, now time.Time) {
	if !s.cfg.regionalEnabled() {
		return
	}
	for _, pool := range s.cfg.placementConfig().Pools {
		previous, exists := st.RegionHealth[pool.ID]
		if ob.ExhaustedPools[pool.ID] {
			if !exists || previous.Available {
				st.RegionHealth[pool.ID] = placement.PoolHealth{Available: false, ObservedAt: now.UTC(), Reason: "Provider reported regional capacity exhaustion"}
			}
			continue
		}
		if exists && !previous.Available && ob.TargetByPool[pool.ID] == 0 && now.Sub(previous.ObservedAt) >= 2*time.Minute {
			st.RegionHealth[pool.ID] = placement.PoolHealth{Available: true, ObservedAt: now.UTC(), Reason: "Retrying preferred capacity after backoff"}
		}
	}
}
func (s *Server) recordRegionRecovery(st *state, j jobs, w *worker, now time.Time) error {
	health, ok := st.RegionHealth[w.PoolName]
	if !ok || !health.Available || health.Reason != "Retrying preferred capacity after backoff" {
		return nil
	}
	health.Recovered = true
	health.ObservedAt = now.UTC()
	health.Reason = "Worker boot confirmed recovered provider capacity"
	st.RegionHealth[w.PoolName] = health
	return recordWorkerEvent(w, j, "regional_capacity_recovered", now, "provider", w.Location+": "+health.Reason)
}
func (s *Server) providerTargets(ob Observation) map[string]int {
	if s.cfg.regionalEnabled() {
		return ob.TargetByPool
	}
	return ob.TargetBySize
}
func (s *Server) candidateForPool(v poolView, size, pool string) int64 {
	if !s.cfg.regionalEnabled() {
		return v.candidateForSize(size)
	}
	for _, id := range v.pendingJobs() {
		if v.RequestSizes[id] == size && v.RequestPools[id] == pool {
			return id
		}
	}
	return 0
}
func (s *Server) regionalWorkerSummaries(v poolView, now time.Time) []contract.RegionSummary {
	config := s.cfg.placementConfig()
	seen := map[string]bool{}
	var result []contract.RegionSummary
	for _, pool := range config.Pools {
		if seen[pool.Location] {
			continue
		}
		seen[pool.Location] = true
		summary := contract.RegionSummary{Location: pool.Location, Limit: config.LocationLimits[pool.Location], Available: true, ObservedAt: now.UTC()}
		for _, w := range v.Workers {
			if s.regionForPool(w.PoolName) == pool.Location {
				summary.WorkerCount++
			}
		}
		for id := range v.Requests {
			group := v.RequestPools[id]
			if group == "" {
				group = s.cfg.SizePools[v.RequestSizes[id]]
			}
			if s.regionForPool(group) == pool.Location {
				summary.Pending++
			}
		}
		for _, physical := range config.Pools {
			if physical.Location != pool.Location {
				continue
			}
			if health, ok := v.RegionHealth[physical.ID]; ok {
				if !health.Available {
					summary.Available = false
					summary.Reason = physical.Size + ": " + health.Reason
					break
				}
				if health.Reason == "Retrying preferred capacity after backoff" && summary.Reason == "" {
					summary.Reason = physical.Size + ": " + health.Reason
				}
			}
		}
		result = append(result, summary)
	}
	return result
}

func (v poolView) pendingJobsForLocation(location string) []int64 {
	var out []int64
	for _, id := range v.pendingJobs() {
		for _, job := range v.Active {
			if job.ID == id && acceptsLocation(job, location) {
				out = append(out, id)
				break
			}
		}
	}
	return out
}
func (v poolView) queuedForLocation(location string) int64 {
	ids := v.pendingJobsForLocation(location)
	if len(ids) > 0 {
		return ids[0]
	}
	return 0
}
