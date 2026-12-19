package boot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMetadataIdentity(t *testing.T) {
	controllerURL := "https://controller.example"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			t.Error("missing metadata header")
		}
		switch r.URL.Path {
		case "/instance/id":
			w.Write([]byte("123"))
		case "/instance/name":
			w.Write([]byte("runner"))
		case "/instance/attributes/spotci-controller-url":
			w.Write([]byte(controllerURL))
		case "/instance/service-accounts/default/identity":
			if r.URL.Query().Get("audience") != controllerURL || r.URL.Query().Get("format") != "full" {
				t.Error("invalid controller proof audience")
			}
			w.Write([]byte("token"))
		default:
			http.NotFound(w, r)
		}
	})
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Result(), nil
	})}
	driver := New(client, "http://metadata.example")
	id, err := driver.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if id.InstanceID != "123" || id.InstanceName != "runner" || id.Generation != 1 || id.ControllerURL != controllerURL {
		t.Errorf("invalid identity: %+v", id)
	}
	req, err := http.NewRequest(http.MethodPost, controllerURL+"/worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.Authorize(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("Authorization") != "Bearer token" || req.Header.Get("X-SpotCI-Identity") != "token" {
		t.Error("invalid token headers")
	}
}
