package jobclient

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLookupChecksIdentityAndJob(t *testing.T) {
	client, err := New("https://spotci.example", func(context.Context) (string, error) { return "token", nil })
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer token" || r.URL.Path != "/v1/jobs/7" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":8}`))}, nil
	})
	if _, err = client.Get(context.Background(), 7); err == nil {
		t.Fatal("accepted mismatched job")
	}
}

func TestRejectsInsecureURLAndRedirects(t *testing.T) {
	token := func(context.Context) (string, error) { return "token", nil }
	if _, err := New("http://example.com", token); err == nil {
		t.Fatal("accepted insecure endpoint")
	}
	api, err := New("https://spotci.example", token)
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	api.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://other.example"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	_, err = api.Get(context.Background(), 1)
	if err == nil || requests != 1 {
		t.Fatal("followed redirect")
	}
}

func TestControllerActorIsRequestLocal(t *testing.T) {
	client, err := NewController("https://spotci.example", func(context.Context) (string, error) { return "token", nil })
	if err != nil {
		t.Fatal(err)
	}
	actors := []string{}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		actors = append(actors, r.Header.Get("X-SpotCI-Actor"))
		if r.Header.Get("X-SpotCI-Identity") != "token" {
			t.Fatal("missing service authentication")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"intent"}`))}, nil
	})
	for _, actor := range []string{"first@example.com", "second@example.com"} {
		if _, err := client.ForActor(actor, "spotci.read spotci.write").Write(context.Background(), "/v1/operations/preview", map[string]string{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.Read(context.Background(), "/v1/fleet", nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(actors, ",") != "first@example.com,second@example.com," {
		t.Fatalf("actor leaked between requests: %v", actors)
	}
}
