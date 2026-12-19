package platform

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

type githubRunner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Busy   *bool  `json:"busy"`
}

type runnerGroupInventory interface {
	RunnerGroupRunners(context.Context, int64) ([]githubRunner, error)
}

// RunnerGroupRunners returns a complete scoped inventory or an error.
// Bound diagnostic reads independently of exact-name cleanup.
func (a *GitHubApp) RunnerGroupRunners(ctx context.Context, groupID int64) ([]githubRunner, error) {
	token, err := a.access(ctx)
	if err != nil {
		return nil, err
	}
	return a.runnerGroupRunners(ctx, token, groupID, 1000)
}

func (a *GitHubApp) runnerGroupRunners(ctx context.Context, token string, groupID int64, maxRunners int) ([]githubRunner, error) {
	if groupID <= 0 {
		return nil, errors.New("runner group must be specified")
	}
	endpoint := "https://api.github.com/orgs/" + url.PathEscape(a.cfg.Org) + "/actions/runner-groups/" +
		strconv.FormatInt(groupID, 10) + "/runners"
	const pageSize = 100
	seen := map[int64]bool{}
	total := -1
	var runners []githubRunner
	for page := 1; ; page++ {
		var out struct {
			Total   *int           `json:"total_count"`
			Runners []githubRunner `json:"runners"`
		}
		query := fmt.Sprintf("?per_page=%d&page=%d", pageSize, page)
		if err := request(ctx, a.http, http.MethodGet, endpoint+query, token, nil, &out); err != nil {
			return nil, err
		}
		if out.Total == nil || *out.Total < 0 || (total >= 0 && total != *out.Total) || len(out.Runners) > pageSize {
			return nil, errors.New("runner-group listing is incomplete or changed")
		}
		total = *out.Total
		if maxRunners > 0 && total > maxRunners {
			return nil, errors.New("runner-group listing exceeds diagnostic limit")
		}
		for _, item := range out.Runners {
			if item.ID <= 0 || item.Name == "" || seen[item.ID] {
				return nil, errors.New("runner-group listing has invalid or repeated identities")
			}
			seen[item.ID] = true
			runners = append(runners, item)
		}
		if len(seen) == total {
			return runners, nil
		}
		if len(seen) > total || len(out.Runners) != pageSize {
			return nil, errors.New("runner-group listing is incomplete or changed")
		}
	}
}
