package platform

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

const (
	discoverySource   = "github discovery"
	discoveryInterval = 3 * time.Minute
	discoveryCooldown = 15 * time.Minute
	discoveryPageSize = 5
	// GitHub's status-filtered workflow run search returns at most 1,000 runs.
	discoveryLastPage = 1000 / discoveryPageSize
)

// Each pool serves a single private repository. Persist the schedule and both
// pagination positions before making subsequent API requests, so restarts and
// webhook traffic cannot turn periodic discovery into an unbounded scan.
type demandDiscovery struct {
	Next         time.Time
	Queued       discoveryCursor
	Running      discoveryCursor
	RunningFirst bool
}

type discoveryCursor struct {
	Page   int
	Offset int
}

type discoveredRun struct {
	ID      int64 `json:"id"`
	Attempt int   `json:"run_attempt"`
}

type demandReader interface {
	PrivateRepository(context.Context) (bool, error)
	ActiveRuns(context.Context, string, int) ([]discoveredRun, bool, error)
	RunJobs(context.Context, int64, int) ([]contract.Job, error)
}

func (a *GitHubApp) PrivateRepository(ctx context.Context) (bool, error) {
	token, err := a.access(ctx)
	if err != nil {
		return false, err
	}
	var repo struct {
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
	}
	err = request(ctx, a.http, "GET", "https://api.github.com/repos/"+a.cfg.Repository, token, nil, &repo)
	return err == nil && repo.Private && strings.EqualFold(repo.FullName, a.cfg.Repository), err
}

func (a *GitHubApp) ActiveRuns(ctx context.Context, status string, page int) ([]discoveredRun, bool, error) {
	token, err := a.access(ctx)
	if err != nil {
		return nil, false, err
	}
	var out struct {
		Total int             `json:"total_count"`
		Runs  []discoveredRun `json:"workflow_runs"`
	}
	endpoint := a.actionURL(fmt.Sprintf("runs?status=%s&per_page=%d&page=%d", url.QueryEscape(status), discoveryPageSize, page))
	if err := request(ctx, a.http, "GET", endpoint, token, nil, &out); err != nil {
		return nil, false, err
	}
	if out.Total < 0 || len(out.Runs) > discoveryPageSize {
		return nil, false, errors.New("invalid active workflow run listing")
	}
	seen := map[int64]bool{}
	for _, run := range out.Runs {
		if run.ID <= 0 || run.Attempt <= 0 || seen[run.ID] {
			return nil, false, errors.New("invalid active workflow run identity")
		}
		seen[run.ID] = true
	}
	return out.Runs, page < discoveryLastPage && page*discoveryPageSize < out.Total && len(out.Runs) > 0, nil
}

func rateLimitedDiscovery(err error) bool {
	var remote *httpError
	return errors.As(err, &remote) && (remote.Status == 403 || remote.Status == 429)
}

func (s *Server) discoverDemand(ctx context.Context) error {
	reader, ok := s.github.(demandReader)
	if !ok {
		return nil
	}
	now := s.now()
	var scan demandDiscovery
	due := false
	if err := s.store.Update(ctx, func(st *state, _ jobs) error {
		due = !st.Discovery.Next.After(now) && !st.GitHubReads.CooldownUntil.After(now)
		if due {
			st.Discovery.Next = now.Add(discoveryInterval)
			scan = st.Discovery
			st.Discovery.RunningFirst = !scan.RunningFirst
		}
		return nil
	}); err != nil {
		return err
	}
	if !due {
		return nil
	}
	// Reconciliation must remain responsive even if GitHub is slow. Use the
	// parent context to persist observations and the cooldown after network I/O.
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	private, err := reader.PrivateRepository(readCtx)
	if err != nil || !private {
		if err == nil {
			err = errors.New("configured repository is not confirmed private")
		}
		return s.discoveryFailure(ctx, now, err)
	}
	seen := map[discoveredRun]bool{}
	batches := []struct {
		status string
		cursor *discoveryCursor
	}{{"queued", &scan.Queued}, {"in_progress", &scan.Running}}
	if scan.RunningFirst {
		batches[0], batches[1] = batches[1], batches[0]
	}
	for _, batch := range batches {
		page := max(1, batch.cursor.Page)
		runs, more, err := reader.ActiveRuns(readCtx, batch.status, page)
		if err != nil {
			return s.discoveryFailure(ctx, now, err)
		}
		// Keep the position within a page when the network deadline interrupts
		// an enumeration. Large or slow runs must not starve the rest of a page.
		for index := min(batch.cursor.Offset, len(runs)); index < len(runs); index++ {
			run := runs[index]
			batch.cursor.Page, batch.cursor.Offset = page, index+1
			if seen[run] {
				continue
			}
			seen[run] = true
			observed, err := reader.RunJobs(readCtx, run.ID, run.Attempt)
			if err != nil {
				if rateLimitedDiscovery(err) || readCtx.Err() != nil {
					if saveErr := s.saveDiscoveryPosition(ctx, scan); saveErr != nil {
						return saveErr
					}
					return s.discoveryFailure(ctx, now, err)
				}
				slog.Warn("Workflow jobs unavailable during discovery", "run", run.ID, "error", err)
				continue
			}
			for _, job := range observed {
				if job.ID <= 0 || job.RunID != run.ID || job.Attempt != run.Attempt || job.InstallationID != s.cfg.InstallationID || !strings.EqualFold(job.Repository, s.cfg.Repository) || rank(job.Status) == 0 || !admittedLabels(job.Labels) {
					continue
				}
				if err := s.observeJob(ctx, job, s.now(), discoverySource); err != nil {
					return err
				}
			}
		}
		*batch.cursor = discoveryCursor{Page: 1}
		if more {
			batch.cursor.Page = page + 1
		}
		if err := s.saveDiscoveryPosition(ctx, scan); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) saveDiscoveryPosition(ctx context.Context, scan demandDiscovery) error {
	return s.store.Update(ctx, func(st *state, _ jobs) error {
		st.Discovery.Queued = scan.Queued
		st.Discovery.Running = scan.Running
		return nil
	})
}

func (s *Server) discoveryFailure(ctx context.Context, now time.Time, err error) error {
	slog.Warn("GitHub demand discovery incomplete", "error", err)
	if !rateLimitedDiscovery(err) {
		return nil
	}
	return s.store.Update(ctx, func(st *state, _ jobs) error {
		st.Discovery.Next = now.Add(discoveryCooldown)
		st.GitHubReads.CooldownUntil = st.Discovery.Next
		return nil
	})
}

func admittedLabels(labels []string) bool {
	return hasLabel(labels, "self-hosted") && (hasLabel(labels, "spotci") || containerRouteLabel(labels) != "")
}
