package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/q32llc/spotci/internal/contract"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func fakeSupervisor(t *testing.T, claimStatus int, claimResponse contract.WorkerResponse) (*supervisor, *[]string, *int) {
	t.Helper()
	var events []string
	launches := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/instance/service-accounts/default/identity" {
			if r.Header.Get("Metadata-Flavor") != "Google" || r.URL.Query().Get("format") != "full" {
				t.Error("metadata identity request omitted full format")
			}
			w.Write([]byte("identity-token"))
			return
		}
		if r.URL.Path != contract.WorkerPath {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer identity-token" || r.Header.Get("X-SpotCI-Identity") != "identity-token" {
			t.Error("worker identity not forwarded in both headers")
		}
		var event contract.WorkerEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
		}
		if event.Generation != 1 || event.InstanceID != "123" || event.InstanceName != "vm-1" {
			t.Errorf("wrong worker identity: %+v", event)
		}
		events = append(events, event.Kind)
		if event.Kind == "claim" {
			w.WriteHeader(claimStatus)
			json.NewEncoder(w).Encode(claimResponse)
			return
		}
		json.NewEncoder(w).Encode(contract.WorkerResponse{Generation: 1, Action: "wait"})
	})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
	s := &supervisor{
		client: client, controllerURL: "https://controller.example",
		metadataBase: "http://metadata.example/", instanceID: "123", instanceName: "vm-1",
		journal: filepath.Join(t.TempDir(), "claim"),
		launch: func(ctx context.Context, jit string) error {
			if jit != "jit-token" {
				t.Error("incorrect JIT configuration")
			}
			launches++
			return nil
		},
	}
	return s, &events, &launches
}

func TestSingleUseAndRestart(t *testing.T) {
	s, events, launches := fakeSupervisor(t, http.StatusOK, contract.WorkerResponse{Generation: 1, Action: "run", JIT: "jit-token", RunnerName: "runner-1"})
	if err := s.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.run(context.Background()); err == nil {
		t.Fatal("restarted supervisor accepted second claim")
	}
	if *launches != 1 {
		t.Errorf("launched %d times", *launches)
	}
	if !reflect.DeepEqual(*events, []string{"boot", "claim", "exit", "exit"}) {
		t.Errorf("unexpected events %v", *events)
	}
}

func TestAmbiguousClaimRetires(t *testing.T) {
	s, events, launches := fakeSupervisor(t, http.StatusBadGateway, contract.WorkerResponse{})
	if err := s.run(context.Background()); err == nil {
		t.Fatal("claim failure was ignored")
	}
	if *launches != 0 {
		t.Fatal("runner started after failed claim")
	}
	if !reflect.DeepEqual(*events, []string{"boot", "claim", "exit"}) {
		t.Errorf("unexpected events %v", *events)
	}
}

func TestWrongGenerationNeverLaunches(t *testing.T) {
	s, _, launches := fakeSupervisor(t, http.StatusOK, contract.WorkerResponse{Generation: 2, Action: "run", JIT: "jit-token", RunnerName: "runner-2"})
	if err := s.run(context.Background()); err == nil {
		t.Fatal("wrong generation was accepted")
	}
	if *launches != 0 {
		t.Fatal("runner started for wrong generation")
	}
}
