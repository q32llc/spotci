package compute

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/q32llc/spotci/internal/fleet"
	"github.com/q32llc/spotci/internal/providertest"
)

type testTransport func(*http.Request) (*http.Response, error)

func (transport testTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}
func TestObservePreservesUint64InstanceIdentity(t *testing.T) {
	const id = "18446744073709551615"
	group := "https://compute.googleapis.com/compute/v1/projects/project/regions/region/instanceGroupManagers/pool"
	client := &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		var response string
		switch {
		case req.Method == http.MethodGet && req.URL.String() == group:
			response = `{"targetSize":1}`
		case req.Method == http.MethodPost && req.URL.String() == group+"/listManagedInstances":
			if req.Body != nil && req.Body != http.NoBody {
				t.Fatal("listManagedInstances request must have empty body")
			}
			response = `{"managedInstances":[{"name":"vm","id":"` + id + `","instance":"https://compute.googleapis.com/compute/v1/projects/project/zones/test-a/instances/vm","currentAction":"NONE"}]}`
		default:
			t.Fatalf("unexpected %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response)), Header: make(http.Header)}, nil
	})}
	gcp := New(client, "project", "region", "pool", 1)
	obs, err := gcp.Observe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if obs.Target != 1 || len(obs.Instances) != 1 || obs.Instances[0].ID != id || obs.Instances[0].Name != "vm" || obs.Instances[0].Action != fleet.ActionSettled || obs.Instances[0].EffectiveGeneration() != 1 {
		t.Fatalf("unexpected observation: %+v", obs)
	}
}

func TestC6GCPRecognizesCapacityErrorOnlyForUnprovisionedInstance(t *testing.T) {
	group := "https://compute.googleapis.com/compute/v1/projects/project/regions/us-central1/instanceGroupManagers/pool"
	client := &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.String() {
		case group:
			body = `{"targetSize":4}`
		case group + "/listManagedInstances":
			body = `{"managedInstances":[{"name":"delayed","currentAction":"CREATING"},{"name":"exhausted","currentAction":"CREATING","lastAttempt":{"errors":{"errors":[{"code":"ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"}]}}},{"name":"running","id":"123","currentAction":"NONE","lastAttempt":{"errors":{"errors":[{"code":"ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"}]}}},{"name":"quota","currentAction":"CREATING","lastAttempt":{"errors":{"errors":[{"code":"QUOTA_EXCEEDED"}]}}}]}`
		default:
			t.Fatalf("unexpected provider request %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	gcp := New(client, "project", "us-central1", "pool", 4)
	ob, err := gcp.Observe(context.Background())
	if err != nil || len(ob.Instances) != 4 || ob.Instances[0].CapacityExhausted || !ob.Instances[1].CapacityExhausted || ob.Instances[2].CapacityExhausted || ob.Instances[3].CapacityExhausted {
		t.Fatalf("capacity classification %+v %v", ob, err)
	}
	raw, _ := json.Marshal(ob)
	if !strings.Contains(string(raw), "us-central1") {
		t.Fatal("location missing from provider observations")
	}
}

func TestSharedPoolContract(t *testing.T) {
	target, next := 0, 0
	members := map[string]string{}
	const instancePrefix = "https://compute.googleapis.com/compute/v1/projects/project/zones/region-a/instances/worker-"
	group := "https://compute.googleapis.com/compute/v1/projects/project/regions/region/instanceGroupManagers/pool"
	client := &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.String() {
		case group:
			body = fmt.Sprintf(`{"targetSize":%d}`, target)
		case group + "/listManagedInstances":
			list := []map[string]string{}
			for id, action := range members {
				list = append(list, map[string]string{"id": id, "name": "worker-" + id, "instance": instancePrefix + id, "currentAction": action})
			}
			raw, err := json.Marshal(map[string]any{"managedInstances": list})
			if err != nil {
				t.Fatal(err)
			}
			body = string(raw)
		case group + "/deleteInstances?requestId=" + req.URL.Query().Get("requestId"):
			if req.URL.Query().Get("requestId") == "" {
				t.Fatal("missing request ID")
			}
			var deletion struct{ Instances []string }
			if err := json.NewDecoder(req.Body).Decode(&deletion); err != nil {
				t.Fatal(err)
			}
			for _, url := range deletion.Instances {
				id := strings.TrimPrefix(url, instancePrefix)
				if members[id] == "NONE" {
					members[id] = "DELETING"
					target--
				}
			}
			body = "{}"
		default:
			if req.Method == http.MethodGet && strings.HasPrefix(req.URL.String(), instancePrefix) {
				id := strings.TrimPrefix(req.URL.String(), instancePrefix)
				body = fmt.Sprintf(`{"id":%q,"name":%q}`, id, "worker-"+id)
			} else if strings.HasPrefix(req.URL.String(), group+"/resize?size=") {
				var err error
				target, err = strconv.Atoi(req.URL.Query().Get("size"))
				if err != nil {
					t.Fatal(err)
				}
				body = "{}"
			} else {
				t.Fatalf("unexpected request %s", req.URL)
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	p := New(client, "project", "region", "pool", 2)
	advance := func() {
		for id, action := range members {
			if action == "DELETING" {
				delete(members, id)
			}
		}
		for len(members) < target {
			next++
			members[strconv.Itoa(next)] = "NONE"
		}
	}
	providertest.RunPoolContract(t, providertest.PoolFixture{Provider: p, Advance: advance, Allocations: func() int { return len(members) }})
}
