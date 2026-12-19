package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/q32llc/spotci/internal/fleet"
)

const groupReference = "https://compute.googleapis.com/compute/v1/projects/project/regions/us-central1/instanceGroupManagers/pool"
const workerReference = "https://compute.googleapis.com/compute/v1/projects/project/zones/us-central1-a/instances/worker"

type retirementFixture struct {
	memberID, nativeID, action string
	nativeStatus               int
	loseResponse               bool
	postIDs                    []string
	requests                   map[string]bool
	decrements                 int
}

func newRetirementFixture() (*retirementFixture, *Provider, fleet.Instance) {
	fixture := &retirementFixture{memberID: "18446744073709551615", nativeID: "18446744073709551615", action: "NONE", nativeStatus: http.StatusOK, requests: map[string]bool{}}
	client := &http.Client{Transport: testTransport(fixture.roundTrip)}
	provider := New(client, "project", "us-central1", "pool", 2)
	return fixture, provider, fleet.Instance{ID: fixture.memberID, Name: "worker", Generation: 1, URL: workerReference, Location: "us-central1", Action: fleet.ActionSettled}
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func (f *retirementFixture) roundTrip(req *http.Request) (*http.Response, error) {
	switch {
	case req.Method == http.MethodGet && req.URL.String() == groupReference:
		return response(http.StatusOK, `{"targetSize":1}`), nil
	case req.Method == http.MethodPost && req.URL.String() == groupReference+"/listManagedInstances":
		raw, err := json.Marshal(map[string]any{"managedInstances": []map[string]string{{"name": "worker", "instance": workerReference, "id": f.memberID, "currentAction": f.action}}})
		if err != nil {
			return nil, err
		}
		return response(http.StatusOK, string(raw)), nil
	case req.Method == http.MethodGet && req.URL.String() == workerReference:
		return response(f.nativeStatus, fmt.Sprintf(`{"id":%q,"name":"worker"}`, f.nativeID)), nil
	case req.Method == http.MethodPost && strings.HasPrefix(req.URL.String(), groupReference+"/deleteInstances?"):
		id := req.URL.Query().Get("requestId")
		var mutation struct{ Instances []string }
		if err := json.NewDecoder(req.Body).Decode(&mutation); err != nil {
			return nil, err
		}
		if id == "" || len(mutation.Instances) != 1 || mutation.Instances[0] != workerReference {
			return nil, errors.New("incorrect retirement request")
		}
		f.postIDs = append(f.postIDs, id)
		if !f.requests[id] {
			f.requests[id] = true
			f.decrements++
		}
		if f.loseResponse {
			f.loseResponse = false
			// Inventory temporarily still reports NONE after a committed mutation.
			return nil, errors.New("retirement response lost")
		}
		f.action = "DELETING"
		return response(http.StatusOK, `{}`), nil
	default:
		return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
	}
}

func TestRetirementLostResponseReusesScopedRequestID(t *testing.T) {
	ctx := context.Background()
	f, p, instance := newRetirementFixture()
	f.loseResponse = true
	if err := p.Delete(ctx, instance); err == nil {
		t.Fatal("ambiguous provider response ignored")
	}
	if err := p.Delete(ctx, instance); err != nil {
		t.Fatal(err)
	}
	if len(f.postIDs) != 2 || f.postIDs[0] != f.postIDs[1] || f.decrements != 1 {
		t.Fatalf("retirement retry changed identity or decremented twice: %+v", f)
	}
	valid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	if !valid.MatchString(f.postIDs[0]) {
		t.Fatalf("invalid request UUID %q", f.postIDs[0])
	}
	// An observed deletion in progress needs no additional mutation.
	if err := p.Delete(ctx, instance); err != nil || len(f.postIDs) != 2 {
		t.Fatalf("repeated request while retiring: %v %v", f.postIDs, err)
	}
	different := instance
	different.ID = "42"
	if p.retirementRequestID(different) == f.postIDs[0] {
		t.Fatal("request ID reused for another native instance")
	}
	different = instance
	different.Generation = 2
	if p.retirementRequestID(different) == f.postIDs[0] {
		t.Fatal("request ID reused for another generation")
	}
	for _, other := range []*Provider{
		New(p.http, "other-project", "us-central1", "pool", 2),
		New(p.http, "project", "us-east1", "pool", 2),
		New(p.http, "project", "us-central1", "other-pool", 2),
	} {
		if other.retirementRequestID(instance) == f.postIDs[0] {
			t.Fatal("request ID reused across installation scope")
		}
	}
}

func TestRetirementRejectsReusedVMNameBeforeMutation(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*retirementFixture)
	}{
		{"membership reports replacement", func(f *retirementFixture) { f.memberID = "42"; f.nativeID = "42" }},
		{"membership stale but native lookup reports replacement", func(f *retirementFixture) { f.nativeID = "42" }},
		{"instance vanished before native lookup", func(f *retirementFixture) { f.nativeStatus = http.StatusNotFound }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, p, instance := newRetirementFixture()
			test.mutate(f)
			if err := p.Delete(context.Background(), instance); err != nil {
				t.Fatal(err)
			}
			if len(f.postIDs) != 0 || f.decrements != 0 {
				t.Fatal("retirement mutated a replacement or absent instance")
			}
		})
	}
}

func TestRetirementRequiresAuthoritativeIdentity(t *testing.T) {
	ctx := context.Background()
	f, p, instance := newRetirementFixture()
	f.nativeStatus = http.StatusServiceUnavailable
	if err := p.Delete(ctx, instance); err == nil || len(f.postIDs) != 0 {
		t.Fatal("ambiguous native lookup permitted retirement")
	}
	f.nativeStatus = http.StatusOK
	f.nativeID = ""
	if err := p.Delete(ctx, instance); err == nil || len(f.postIDs) != 0 {
		t.Fatal("missing native identity permitted retirement")
	}
	f.memberID = ""
	f.action = "CREATING"
	if err := p.Delete(ctx, instance); err == nil || len(f.postIDs) != 0 {
		t.Fatal("unresolved managed member permitted retirement")
	}
	instance.ID = ""
	if err := p.Delete(ctx, instance); err == nil || len(f.postIDs) != 0 {
		t.Fatal("empty worker identity permitted retirement")
	}
	instance.ID = "42"
	instance.URL = "https://compute.googleapis.com/compute/v1/projects/other/zones/us-central1-a/instances/worker"
	if err := p.Delete(ctx, instance); err == nil || len(f.postIDs) != 0 {
		t.Fatal("foreign worker scope permitted retirement")
	}
}
