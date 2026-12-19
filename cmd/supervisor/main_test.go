package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	gcpboot "github.com/q32llc/spotci/internal/providers/gcp/boot"
	"github.com/q32llc/spotci/internal/worker"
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
		client:   client,
		boot:     gcpboot.New(client, "http://metadata.example/"),
		identity: worker.Identity{ControllerURL: "https://controller.example", InstanceID: "123", InstanceName: "vm-1", Generation: 1},
		journal:  filepath.Join(t.TempDir(), "claim"),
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

// An alternate provider changes both instance identity and request proof while
// exercising the same single-use supervisor entry points.
type alternateBoot struct{}

func (alternateBoot) Discover(context.Context) (worker.Identity, error) {
	return worker.Identity{InstanceID: "i-7f2a", InstanceName: "runner/i-7f2a", ControllerURL: "https://controller.example/prod", Generation: 7}, nil
}

func (alternateBoot) Authorize(_ context.Context, req *http.Request) error {
	req.Header.Set("X-Test-Provider-Proof", "signed-request")
	return nil
}

func (alternateBoot) WatchInterruption(ctx context.Context, _ func()) { <-ctx.Done() }

func TestAlternateProviderLifecycle(t *testing.T) {
	var events []string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/prod"+contract.WorkerPath || req.Header.Get("X-Test-Provider-Proof") != "signed-request" {
			t.Errorf("incorrect authenticated request: %s", req.URL.Path)
		}
		var event contract.WorkerEvent
		if err := json.NewDecoder(req.Body).Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event.InstanceID != "i-7f2a" || event.InstanceName != "runner/i-7f2a" || event.Generation != 7 {
			t.Errorf("incorrect alternate identity: %+v", event)
		}
		events = append(events, event.Kind)
		response := contract.WorkerResponse{Generation: 7, Action: "wait"}
		if event.Kind == "claim" {
			response.Action, response.JIT, response.RunnerName = "run", "jit-config", "runner-seven"
		}
		rec := httptest.NewRecorder()
		json.NewEncoder(rec).Encode(response)
		return rec.Result(), nil
	})}
	launches := 0
	s := supervisor{client: client, boot: alternateBoot{}, journal: filepath.Join(t.TempDir(), "claim"), launch: func(_ context.Context, jit string) error {
		if jit != "jit-config" {
			t.Error("invalid JIT config")
		}
		launches++
		return nil
	}}
	if err := s.identify(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if launches != 1 || !reflect.DeepEqual(events, []string{"boot", "claim", "exit"}) {
		t.Fatalf("unexpected lifecycle: launches=%d events=%v", launches, events)
	}
}

func TestJournalPersistenceFailureRetiresBeforeClaim(t *testing.T) {
	s, events, launches := fakeSupervisor(t, http.StatusOK, contract.WorkerResponse{Generation: 1, Action: "run", JIT: "jit-token", RunnerName: "runner-1"})
	parent := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parent, []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	s.journal = filepath.Join(parent, "claim")
	if err := s.run(context.Background()); err == nil {
		t.Fatal("failed journal allowed claim")
	}
	if *launches != 0 || !reflect.DeepEqual(*events, []string{"exit"}) {
		t.Fatalf("journal failure did not fence runner: %d %v", *launches, *events)
	}
}

func TestInterruptedRunnerRetiresWithFreshRequestContext(t *testing.T) {
	s, events, _ := fakeSupervisor(t, http.StatusOK, contract.WorkerResponse{Generation: 1, Action: "run", JIT: "jit-token", RunnerName: "runner-1"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.launch = func(runnerCtx context.Context, _ string) error {
		cancel()
		<-runnerCtx.Done()
		return runnerCtx.Err()
	}
	base := s.client.Transport
	s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Context().Err() != nil {
			t.Errorf("worker request used canceled context: %v", r.Context().Err())
		}
		return base.RoundTrip(r)
	})
	if err := s.run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if !reflect.DeepEqual(*events, []string{"boot", "claim", "interrupted"}) {
		t.Fatalf("unexpected interruption delivery: %v", *events)
	}
}

func TestDefiniteClaimRefusalAndRetirementDeliveryRetried(t *testing.T) {
	s, events, launches := fakeSupervisor(t, http.StatusOK, contract.WorkerResponse{Generation: 1, Action: "run", JIT: "jit-token", RunnerName: "runner-1"})
	base := s.client.Transport
	var claimRefusals, exitFailures int
	s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == contract.WorkerPath {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var event contract.WorkerEvent
			if err := json.Unmarshal(raw, &event); err != nil {
				return nil, err
			}
			status := 0
			if event.Kind == "claim" && claimRefusals == 0 {
				claimRefusals++
				status = http.StatusServiceUnavailable
			}
			if event.Kind == "exit" && exitFailures == 0 {
				exitFailures++
				status = http.StatusBadGateway
			}
			if status != 0 {
				*events = append(*events, event.Kind)
				rec := httptest.NewRecorder()
				rec.WriteHeader(status)
				return rec.Result(), nil
			}
		}
		return base.RoundTrip(r)
	})
	if err := s.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if *launches != 1 || claimRefusals != 1 || exitFailures != 1 ||
		!reflect.DeepEqual(*events, []string{"boot", "claim", "claim", "exit", "exit"}) {
		t.Fatalf("unexpected retry lifecycle: launches=%d events=%v", *launches, *events)
	}
}

// Holding the active lock proves the original process may still be running.
// A concurrent process must never notify the controller of an exit on its behalf.
func TestConcurrentSupervisorDoesNotRetireActiveRunner(t *testing.T) {
	s, events, _ := fakeSupervisor(t, http.StatusOK, contract.WorkerResponse{Generation: 1, Action: "run", JIT: "jit-token", RunnerName: "runner-1"})
	s.launch = func(ctx context.Context, _ string) error {
		second := *s
		if err := second.run(ctx); !errors.Is(err, errSupervisorActive) {
			t.Errorf("concurrent supervisor was not rejected by lock: %v", err)
		}
		return nil
	}
	if err := s.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*events, []string{"boot", "claim", "exit"}) {
		t.Fatalf("second supervisor issued controller requests: %v", *events)
	}
	// The lock leaves behind the durable attempt journal. A later restart
	// still retires, without asking GitHub for a second registration.
	if err := s.run(context.Background()); err == nil {
		t.Fatal("restart accepted despite previous claim")
	}
	if !reflect.DeepEqual(*events, []string{"boot", "claim", "exit", "exit"}) {
		t.Fatalf("restart did not retire the spent VM: %v", *events)
	}
}

func TestIdleWorkerRetirementBeforeRegistration(t *testing.T) {
	for _, event := range []string{"boot", "claim"} {
		t.Run(event, func(t *testing.T) {
			s, events, launches := fakeSupervisor(t, http.StatusOK, contract.WorkerResponse{Generation: 1, Action: "retire"})
			if event == "boot" {
				base := s.client.Transport
				s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					response, err := base.RoundTrip(r)
					if err == nil && r.URL.Path == contract.WorkerPath && reflect.DeepEqual(*events, []string{"boot"}) {
						response.Body.Close()
						rec := httptest.NewRecorder()
						json.NewEncoder(rec).Encode(contract.WorkerResponse{Generation: 1, Action: "retire"})
						return rec.Result(), nil
					}
					return response, err
				})
			}
			if err := s.run(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := []string{"boot", "claim", "exit"}
			if event == "boot" {
				want = []string{"boot", "exit"}
			}
			if *launches != 0 || !reflect.DeepEqual(*events, want) {
				t.Fatalf("withdrawn offer launched a runner: launches=%d events=%v", *launches, *events)
			}
		})
	}
}

func TestIdleListenerRetiresOnlyOnMatchingGeneration(t *testing.T) {
	s, events, _ := fakeSupervisor(t, http.StatusOK, contract.WorkerResponse{})
	base := s.client.Transport
	var heartbeatCount int
	s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response, err := base.RoundTrip(r)
		if err != nil || r.URL.Path != contract.WorkerPath {
			return response, err
		}
		response.Body.Close()
		heartbeatCount++
		rec := httptest.NewRecorder()
		// A stale-generation retirement or temporary transport failure
		// must not stop the runner. The subsequent exact retirement must.
		switch heartbeatCount {
		case 1:
			json.NewEncoder(rec).Encode(contract.WorkerResponse{Generation: 2, Action: "retire"})
		case 2:
			rec.WriteHeader(http.StatusBadGateway)
		default:
			json.NewEncoder(rec).Encode(contract.WorkerResponse{Generation: 1, Action: "retire"})
		}
		return rec.Result(), nil
	})
	stopped := make(chan struct{})
	s.launch = func(ctx context.Context, _ string) error {
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.execute(ctx, "jit-token", time.Millisecond); err == nil || err.Error() != "controller retired worker" {
		t.Fatalf("idle runner did not retire: %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("retired runner still running")
	}
	if !reflect.DeepEqual(*events, []string{"heartbeat", "heartbeat", "heartbeat"}) {
		t.Fatalf("retired by stale or failed heartbeat: %v", *events)
	}
}

func TestMalformedBootCannotClaim(t *testing.T) {
	s, events, launches := fakeSupervisor(t, http.StatusOK, contract.WorkerResponse{Generation: 1, Action: "run", JIT: "jit-token", RunnerName: "runner-1"})
	base := s.client.Transport
	s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response, err := base.RoundTrip(r)
		if err == nil && r.URL.Path == contract.WorkerPath && reflect.DeepEqual(*events, []string{"boot"}) {
			response.Body.Close()
			rec := httptest.NewRecorder()
			json.NewEncoder(rec).Encode(contract.WorkerResponse{Generation: 1, Action: "run"})
			return rec.Result(), nil
		}
		return response, err
	})
	if err := s.run(context.Background()); err == nil {
		t.Fatal("unexpected boot action admitted claim")
	}
	if *launches != 0 || !reflect.DeepEqual(*events, []string{"boot", "exit"}) {
		t.Fatalf("malformed boot permitted execution: %d %v", *launches, *events)
	}
}
