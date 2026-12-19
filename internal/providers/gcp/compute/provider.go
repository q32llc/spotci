package compute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/q32llc/spotci/internal/fleet"
	"github.com/q32llc/spotci/internal/providers/gcp/internal/jsonhttp"
)

type Provider struct {
	http                  *http.Client
	project, region, pool string
	maxCapacity           int
}

func New(client *http.Client, project, region, pool string, maxCapacity int) *Provider {
	return &Provider{http: client, project: project, region: region, pool: pool, maxCapacity: maxCapacity}
}

func (g *Provider) ForPool(location, pool string) (fleet.Provider, error) {
	if location == "" {
		location = g.region
	}
	return New(g.http, g.project, location, pool, g.maxCapacity), nil
}

func (g *Provider) group() string {
	return fmt.Sprintf("https://compute.googleapis.com/compute/v1/projects/%s/regions/%s/instanceGroupManagers/%s", g.project, g.region, g.pool)
}
func (g *Provider) Observe(ctx context.Context) (fleet.Observation, error) {
	var group struct {
		TargetSize int `json:"targetSize"`
	}
	if err := jsonhttp.Request(ctx, g.http, http.MethodGet, g.group(), nil, &group); err != nil {
		return fleet.Observation{}, err
	}
	var list struct {
		ManagedInstances []struct {
			Name          string `json:"name"`
			Instance      string `json:"instance"`
			ID            string `json:"id"`
			CurrentAction string `json:"currentAction"`
			LastAttempt   struct {
				Errors struct {
					Errors []struct {
						Code string `json:"code"`
					} `json:"errors"`
				} `json:"errors"`
			} `json:"lastAttempt"`
		} `json:"managedInstances"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := jsonhttp.Request(ctx, g.http, http.MethodPost, g.group()+"/listManagedInstances", nil, &list); err != nil {
		return fleet.Observation{}, err
	}
	if list.NextPageToken != "" {
		return fleet.Observation{}, fmt.Errorf("pool exceeds single-page pilot observation")
	}
	out := fleet.Observation{Target: group.TargetSize}
	for _, m := range list.ManagedInstances {
		name := m.Name
		if name == "" {
			name = m.Instance[strings.LastIndex(m.Instance, "/")+1:]
		}
		id := m.ID
		if id == "" && m.CurrentAction == "NONE" && m.Instance != "" {
			var instance struct {
				ID string `json:"id"`
			}
			if err := jsonhttp.Request(ctx, g.http, http.MethodGet, m.Instance, nil, &instance); err != nil {
				// The instance may have disappeared between the group and instance reads.
				var status *jsonhttp.Error
				if !errors.As(err, &status) || status.Status != http.StatusNotFound {
					return fleet.Observation{}, err
				}
			}
			id = instance.ID
		}
		capacityExhausted := false
		if id == "" {
			for _, failure := range m.LastAttempt.Errors.Errors {
				switch failure.Code {
				case "ZONE_RESOURCE_POOL_EXHAUSTED", "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS", "REGION_RESOURCE_POOL_EXHAUSTED", "REGION_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS":
					capacityExhausted = true
				}
			}
		}
		out.Instances = append(out.Instances, fleet.Instance{ID: id, Name: name, URL: m.Instance, Action: normalizeAction(m.CurrentAction), Generation: 1, Location: g.region, CapacityExhausted: capacityExhausted})
	}
	return out, nil
}
func (g *Provider) Resize(ctx context.Context, n int) error {
	limit := g.maxCapacity
	if limit == 0 {
		limit = 1
	}
	if n < 0 || n > limit {
		return fmt.Errorf("capacity outside pilot bounds: %d", n)
	}
	return jsonhttp.Request(ctx, g.http, http.MethodPost, g.group()+"/resize?size="+strconv.Itoa(n), nil, nil)
}
func (g *Provider) Delete(ctx context.Context, instance fleet.Instance) error {
	return jsonhttp.Request(ctx, g.http, http.MethodPost, g.group()+"/deleteInstances", map[string]any{"instances": []string{instance.URL}}, nil)
}

func normalizeAction(action string) string {
	switch action {
	case "", "NONE":
		return fleet.ActionSettled
	case "DELETING", "ABANDONING":
		return fleet.ActionRetiring
	default:
		return fleet.ActionPending
	}
}
