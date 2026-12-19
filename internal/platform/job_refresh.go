package platform

import (
	"context"
	"log/slog"
	"sort"
	"time"
)

const (
	knownJobRefreshLimit   = 20
	knownJobRefreshWindow  = 12 * time.Second
	knownJobRequestTimeout = 3 * time.Second
)

// Each priority class has its own durable cursor. Assigned and reserved work
// is polled promptly while unrelated demand always gets a share of the budget.
type githubReadProgress struct {
	PriorityCursor int64
	OtherCursor    int64
	CooldownUntil  time.Time
}

func refreshOrder(ids []int64, after int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	start := sort.Search(len(ids), func(i int) bool { return ids[i] > after })
	order := append([]int64(nil), ids[start:]...)
	return append(order, ids[:start]...)
}

func (s *Server) refreshKnownJobs(ctx context.Context, v poolView) error {
	if len(v.Active) == 0 {
		return nil
	}
	var progress githubReadProgress
	if err := s.store.Update(ctx, func(st *state, _ jobs) error {
		progress = st.GitHubReads
		return nil
	}); err != nil {
		return err
	}
	if progress.CooldownUntil.After(s.now()) {
		return nil
	}
	priority := map[int64]bool{}
	for _, w := range v.Workers {
		priority[w.Candidate] = true
		priority[w.Assigned] = true
	}
	for id := range v.Requests {
		priority[id] = true
	}
	var assigned, other []int64
	for _, job := range v.Active {
		if priority[job.ID] || job.InstanceID != "" || job.RunnerIdentityConflict || (job.RunnerName != "" && !job.RunnerIdentityObserved) {
			assigned = append(assigned, job.ID)
		} else {
			other = append(other, job.ID)
		}
	}
	assigned = refreshOrder(assigned, progress.PriorityCursor)
	other = refreshOrder(other, progress.OtherCursor)
	readCtx, cancel := context.WithTimeout(ctx, knownJobRefreshWindow)
	defer cancel()
	for i := 0; i < knownJobRefreshLimit && len(assigned)+len(other) > 0 && readCtx.Err() == nil; i++ {
		// Two priority observations for every ordinary observation when both
		// classes have work. Unused capacity is available to either class.
		var id int64
		if len(assigned) > 0 && (i%3 != 2 || len(other) == 0) {
			id, assigned = assigned[0], assigned[1:]
			progress.PriorityCursor = id
		} else {
			id, other = other[0], other[1:]
			progress.OtherCursor = id
		}
		callCtx, finish := context.WithTimeout(readCtx, knownJobRequestTimeout)
		job, err := s.github.Job(callCtx, id)
		finish()
		if err != nil {
			slog.Warn("GitHub job observation unavailable", "job", id, "error", err)
			if rateLimitedDiscovery(err) {
				progress.CooldownUntil = s.now().Add(discoveryCooldown)
				break
			}
			continue
		}
		if job.ID == id && rank(job.Status) > 0 {
			if err := s.observeJob(ctx, job, s.now(), "github API"); err != nil {
				return err
			}
		}
	}
	return s.store.Update(ctx, func(st *state, _ jobs) error {
		st.GitHubReads = progress
		return nil
	})
}
