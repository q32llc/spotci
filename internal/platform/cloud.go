package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/oauth2/google"
)

type Instance struct {
	ID                string
	Name              string
	URL               string
	Action            string
	PoolName          string
	MachineType       string
	Location          string
	CapacityExhausted bool
}
type Observation struct {
	Target         int
	Instances      []Instance
	TargetBySize   map[string]int
	TargetByPool   map[string]int
	ExhaustedPools map[string]bool
}
type Provider interface {
	Observe(context.Context) (Observation, error)
	Resize(context.Context, int) error
	Delete(context.Context, Instance) error
}
type Dispatcher interface{ Dispatch(context.Context) error }

type GCP struct {
	http                                             *http.Client
	project, region, pool, queue, controller, taskSA string
	maxCapacity                                      int
}

func NewGCP(ctx context.Context, cfg Config) (*GCP, error) {
	client, err := google.DefaultClient(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, err
	}
	return &GCP{http: client, project: cfg.Project, region: cfg.Region, pool: cfg.Pool, queue: cfg.Queue, controller: cfg.ControllerURL, taskSA: cfg.TaskSA, maxCapacity: cfg.MaxCapacity}, nil
}
func (g *GCP) group() string {
	return fmt.Sprintf("https://compute.googleapis.com/compute/v1/projects/%s/regions/%s/instanceGroupManagers/%s", g.project, g.region, g.pool)
}
func (g *GCP) Observe(ctx context.Context) (Observation, error) {
	var group struct {
		TargetSize int `json:"targetSize"`
	}
	if err := request(ctx, g.http, http.MethodGet, g.group(), "", nil, &group); err != nil {
		return Observation{}, err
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
	if err := request(ctx, g.http, http.MethodPost, g.group()+"/listManagedInstances", "", nil, &list); err != nil {
		return Observation{}, err
	}
	if list.NextPageToken != "" {
		return Observation{}, fmt.Errorf("pool exceeds single-page pilot observation")
	}
	out := Observation{Target: group.TargetSize}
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
			if err := request(ctx, g.http, http.MethodGet, m.Instance, "", nil, &instance); err != nil {
				// The instance may have disappeared between the group and instance reads.
				var status *httpError
				if !errors.As(err, &status) || status.Status != http.StatusNotFound {
					return Observation{}, err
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
		out.Instances = append(out.Instances, Instance{ID: id, Name: name, URL: m.Instance, Action: m.CurrentAction, Location: g.region, CapacityExhausted: capacityExhausted})
	}
	return out, nil
}
func (g *GCP) Resize(ctx context.Context, n int) error {
	limit := g.maxCapacity
	if limit == 0 {
		limit = 1
	}
	if n < 0 || n > limit {
		return fmt.Errorf("capacity outside pilot bounds: %d", n)
	}
	return request(ctx, g.http, http.MethodPost, g.group()+"/resize?size="+strconv.Itoa(n), "", nil, nil)
}
func (g *GCP) Delete(ctx context.Context, instance Instance) error {
	return request(ctx, g.http, http.MethodPost, g.group()+"/deleteInstances", "", map[string]any{"instances": []string{instance.URL}}, nil)
}
func (g *GCP) Dispatch(ctx context.Context) error {
	url := fmt.Sprintf("https://cloudtasks.googleapis.com/v2/projects/%s/locations/%s/queues/%s/tasks", g.project, g.region, g.queue)
	body := map[string]any{"task": map[string]any{"httpRequest": map[string]any{"httpMethod": "POST", "url": g.controller + "/reconcile", "oidcToken": map[string]string{"serviceAccountEmail": g.taskSA, "audience": g.controller}}}}
	return request(ctx, g.http, http.MethodPost, url, "", body, nil)
}

type httpError struct{ Status int }

func (e *httpError) Error() string { return fmt.Sprintf("remote HTTP %d", e.Status) }
func request(ctx context.Context, client *http.Client, method, url, token string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &httpError{res.StatusCode}
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
	}
	_, err = io.Copy(io.Discard, res.Body)
	return err
}
