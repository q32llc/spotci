package platform

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type testTransport func(*http.Request) (*http.Response, error)

func (transport testTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestObservePreservesUint64InstanceIdentity(t *testing.T) {
	const id = "18446744073709551615"
	gcp := &GCP{project: "project", region: "region", pool: "pool"}
	gcp.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		var response string
		switch {
		case req.Method == http.MethodGet && req.URL.String() == gcp.group():
			response = `{"targetSize":1}`
		case req.Method == http.MethodPost && req.URL.String() == gcp.group()+"/listManagedInstances":
			if req.Body != nil && req.Body != http.NoBody {
				t.Fatal("listManagedInstances request must have empty body")
			}
			response = `{"managedInstances":[{"name":"vm","id":"` + id + `","instance":"https://compute.googleapis.com/compute/v1/projects/project/zones/test-a/instances/vm","currentAction":"NONE"}]}`
		default:
			t.Fatalf("unexpected %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response)), Header: make(http.Header)}, nil
	})}
	obs, err := gcp.Observe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if obs.Target != 1 || len(obs.Instances) != 1 || obs.Instances[0].ID != id || obs.Instances[0].Name != "vm" {
		t.Fatalf("unexpected observation: %+v", obs)
	}
}
